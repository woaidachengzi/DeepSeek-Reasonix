package terminalprocess

import (
	"bytes"
	"io"
	"os"
	"testing"
)

// Run both real backends in the same test binary with an explicit worker.
// The round trip includes the private worker transport when selected.
func BenchmarkTerminalProcess(b *testing.B) {
	backends := []struct {
		name  string
		start func(Spec) (Process, error)
	}{{"go", Start}}
	if worker := os.Getenv("REASONIX_TERMINAL_TEST_RUST_WORKER_BIN"); worker != "" {
		backends = append(backends, struct {
			name  string
			start func(Spec) (Process, error)
		}{"rust", func(spec Spec) (Process, error) { return StartRustWorker(spec, worker) }})
	}
	for _, backend := range backends {
		b.Run("startup_and_close/"+backend.name, func(b *testing.B) {
			spec := terminalBenchmarkSpec(b.TempDir())
			for b.Loop() {
				process := startTerminalBenchmark(b, spec, backend.start)
				closeTerminalBenchmark(b, process)
			}
		})
		b.Run("byte_round_trip/"+backend.name, func(b *testing.B) {
			process := startTerminalBenchmark(b, terminalBenchmarkSpec(b.TempDir()), backend.start)
			b.Cleanup(func() { closeTerminalBenchmark(b, process) })
			payload, reply := []byte{'x'}, make([]byte, 1)
			for b.Loop() {
				if n, err := process.Write(payload); n != len(payload) || err != nil {
					b.Fatalf("write PTY byte: n=%d err=%v", n, err)
				}
				if _, err := io.ReadFull(process, reply); err != nil || reply[0] != payload[0] {
					b.Fatalf("read PTY byte: byte=%x err=%v", reply, err)
				}
			}
		})
	}
}

func terminalBenchmarkSpec(dir string) Spec {
	return Spec{
		Path: "/bin/sh", Args: []string{"-c", "/bin/stty -echo -icanon min 1 time 0 && printf ready && exec /bin/cat"},
		Dir: dir, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + dir}, Columns: 80, Rows: 24,
	}
}

func startTerminalBenchmark(b *testing.B, spec Spec, start func(Spec) (Process, error)) Process {
	b.Helper()
	process, err := start(spec)
	if err != nil {
		b.Fatal(err)
	}
	var ready [5]byte
	if _, err := io.ReadFull(process, ready[:]); err != nil || !bytes.Equal(ready[:], []byte("ready")) {
		_ = process.Close()
		_, _ = process.Wait()
		b.Fatalf("fixture did not enter byte mode: data=%q err=%v", ready, err)
	}
	return process
}

func closeTerminalBenchmark(b *testing.B, process Process) {
	b.Helper()
	if err := process.Close(); err != nil {
		b.Fatal(err)
	}
	// An owned group is stopped by Close, so a signal exit is expected.
	_, _ = process.Wait()
}
