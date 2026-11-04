//go:build darwin

package terminalprocess

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const rustWorkerTestPathEnv = "REASONIX_TERMINAL_TEST_RUST_WORKER_BIN"

func TestRustWorkerRejectsInvalidUTF8AndInexactHelper(t *testing.T) {
	spec := ownedShellSpec(t, "-i")
	if _, err := StartRustWorker(spec, "rust-terminal-helper"); !errors.Is(err, errRustWorkerUnavailable) {
		t.Fatal("relative helper was not rejected")
	}
	spec.Args = []string{"\xff"}
	if _, err := StartRustWorker(spec, "/unused/rust-terminal-helper"); !errors.Is(err, ErrInvalidSpec) {
		t.Fatal("the JSON transport must not change an invalid UTF-8 argument")
	}
	spec.Args = nil
	link := filepath.Join(t.TempDir(), "helper-link")
	if err := os.Symlink("/bin/sh", link); err != nil {
		t.Fatal("could not create a private link fixture")
	}
	if _, err := StartRustWorker(spec, link); !errors.Is(err, errRustWorkerUnavailable) {
		t.Fatal("symlinked helper was not rejected")
	}
}

func TestRustWorkerRejectsWrongResizeReplyIdentity(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "wrong-resize-reply")
	const script = `#!/bin/sh
IFS= read -r setup <&3 || exit 1
printf '%s\n' '{"kind":"ready","ok":true}' >&4
IFS= read -r resize <&3 || exit 1
printf '%s\n' '{"kind":"resize","id":2,"ok":true}' >&4
IFS= read -r extra <&3 && exit 1
exit 0
`
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal("could not write private protocol fixture")
	}
	proc, err := StartRustWorker(ownedShellSpec(t, "-i"), helper)
	if err != nil {
		t.Fatal("protocol fixture did not start:", err)
	}
	t.Cleanup(func() { _ = proc.Close() })
	if err := proc.Resize(100, 30); !errors.Is(err, errRustWorkerUnavailable) {
		t.Fatal("wrong resize identity did not fail closed")
	}
	if err := proc.Resize(90, 25); !errors.Is(err, errRustWorkerUnavailable) {
		t.Fatal("protocol failure left the worker eligible for another resize")
	}
	if code, err := waitForRustWorker(t, proc); code != -1 || !errors.Is(err, errRustWorkerUnavailable) {
		t.Fatal("protocol failure was mistaken for a shell exit")
	}
	if err := proc.Close(); !errors.Is(err, errRustWorkerUnavailable) {
		t.Fatal("protocol failure was mistaken for confirmed cleanup")
	}
}

func TestRustWorkerAbruptHelperLossReportsFailure(t *testing.T) {
	// This fixture never launches a shell or PTY. SIGKILL exercises the
	// parent's uncertain protocol outcome without orphaning a subprocess.
	helper := filepath.Join(t.TempDir(), "abortable-worker")
	const script = `#!/bin/sh
IFS= read -r setup <&3 || exit 1
printf '%s\n' '{"kind":"ready","ok":true}' >&4
IFS= read -r extra <&3
`
	if err := os.WriteFile(helper, []byte(script), 0700); err != nil {
		t.Fatal("could not write private worker-loss fixture")
	}
	proc, err := StartRustWorker(ownedShellSpec(t, "-i"), helper)
	if err != nil {
		t.Fatal("worker-loss fixture did not start:", err)
	}
	t.Cleanup(func() { _ = proc.Close() })
	if err := proc.(*rustWorkerProcess).cmd.Process.Kill(); err != nil {
		t.Fatal("could not stop the exact fixture worker:", err)
	}
	if code, err := waitForRustWorker(t, proc); code != -1 || !errors.Is(err, errRustWorkerUnavailable) {
		t.Fatal("abrupt worker loss was mistaken for a confirmed shell exit")
	}
	if _, err := proc.Write([]byte("must not execute")); !errors.Is(err, errRustWorkerUnavailable) {
		t.Fatal("an interrupted worker accepted another input")
	}
	if err := proc.Close(); !errors.Is(err, errRustWorkerUnavailable) {
		t.Fatal("abrupt worker loss was mistaken for confirmed cleanup")
	}
}

func rustWorkerFixture(t *testing.T) string {
	t.Helper()
	helper := os.Getenv(rustWorkerTestPathEnv)
	if helper == "" {
		t.Skip("requires an exact Rust PTY worker path in " + rustWorkerTestPathEnv)
	}
	if !filepath.IsAbs(helper) {
		t.Fatal("Rust PTY fixture path must be absolute")
	}
	return helper
}

func waitForRustWorker(t *testing.T, proc Process) (int, error) {
	t.Helper()
	type result struct {
		code int
		err  error
	}
	waited := make(chan result, 1)
	go func() {
		code, err := proc.Wait()
		waited <- result{code, err}
	}()
	select {
	case result := <-waited:
		return result.code, result.err
	case <-time.After(5 * time.Second):
		t.Fatal("Rust PTY did not finish in the fixture deadline")
		return -1, errRustWorkerUnavailable
	}
}

func TestRustWorkerActualPTYInputResizeAndTailAfterWait(t *testing.T) {
	helper := rustWorkerFixture(t)
	t.Setenv("REASONIX_TERMINAL_TEST_LEAK", "owned-sentinel")
	spec := ownedShellSpec(t, "-i")
	spec.Env = append(spec.Env, "REASONIX_TERMINAL_TEST_DUP=first", "REASONIX_TERMINAL_TEST_DUP=last")
	proc, err := StartRustWorker(spec, helper)
	if err != nil {
		t.Fatal("Rust PTY start failed:", err)
	}
	t.Cleanup(func() { _ = proc.Close() })
	if err := proc.Resize(100, 30); err != nil {
		t.Fatal("valid resize failed:", err)
	}
	if !errors.Is(proc.Resize(0, 30), ErrInvalidSpec) {
		t.Fatal("invalid resize was accepted")
	}
	command := "stty -echo\n" +
		"if test -t 0 && test -t 1; then printf '%s\\n' 'owned-''pty'; fi\n" +
		"printf 'workdir:%s\\n' \"$PWD\"\n" +
		"printf 'inherited:%s\\n' \"${REASONIX_TERMINAL_TEST_LEAK-absent}\"\n" +
		"printf 'explicit:%s\\n' \"$REASONIX_TERMINAL_TEST_DUP\"\n" +
		// Use ASCII shell source so the byte fixture does not depend on the
		// interactive shell's locale or editing mode.
		"stty size\nprintf '\\033[31m\\344\\270\\255\\346\\226\\207-tail\\033[0m\\n'\nexit 7\n"
	if n, err := proc.Write([]byte(command)); err != nil || n != len(command) {
		t.Fatal("Rust PTY input failed")
	}
	code, err := waitForRustWorker(t, proc)
	if code != 7 || !errors.Is(err, errRustWorkerShellExit) {
		t.Fatal("nonzero shell exit was not preserved")
	}
	// Read after Wait to catch any exec.Cmd stdout-pipe closure that loses
	// bytes already emitted by the worker.
	data, err := io.ReadAll(io.LimitReader(proc, 64<<10))
	if err != nil {
		t.Fatal("Rust PTY output was unavailable after Wait")
	}
	for _, expected := range []string{"owned-pty", "workdir:" + spec.Dir, "inherited:absent", "explicit:last", "30 100", "\x1b[31m中文-tail\x1b[0m"} {
		if !bytes.Contains(data, []byte(expected)) {
			t.Fatalf("Rust PTY output omitted synthetic marker %q: %q", expected, data)
		}
	}
	if codeAgain, errAgain := proc.Wait(); codeAgain != code || errAgain != errRustWorkerShellExit {
		t.Fatal("repeated Wait changed the shell result")
	}
	if proc.Close() != nil || proc.Close() != nil {
		t.Fatal("Rust PTY did not close idempotently after natural exit")
	}
}

func TestRustWorkerActualCloseReapsGroupDuringBlockedOutput(t *testing.T) {
	helper := rustWorkerFixture(t)
	spec := ownedShellSpec(t, "-c", `sleep 10 & printf '%s' "$!" > "$1"; while printf '%s' 'owned fixture output'; do :; done; wait`, "owned-rust-terminal", "child.pid")
	proc, err := StartRustWorker(spec, helper)
	if err != nil {
		t.Fatal("Rust PTY start failed:", err)
	}
	t.Cleanup(func() { _ = proc.Close() })
	var pid int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join(spec.Dir, "child.pid"))
		if err == nil {
			pid, _ = strconv.Atoi(string(data))
			if pid > 1 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pid <= 1 {
		t.Fatal("owned child did not start")
	}
	wrote := make(chan error, 1)
	go func() {
		_, err := proc.Write(bytes.Repeat([]byte{'x'}, 1<<20))
		wrote <- err
	}()
	// No consumer drains stdout. Control EOF must still stop the worker and
	// release any concurrent parent write.
	if err := proc.Close(); err != nil {
		t.Fatal("Rust PTY could not close a backpressured worker:", err)
	}
	select {
	case <-wrote:
	case <-time.After(time.Second):
		t.Fatal("Close left a write blocked")
	}
	if code, err := waitForRustWorker(t, proc); code != -1 || !errors.Is(err, errRustWorkerShellExit) {
		t.Fatal("killed shell group did not report its signaled exit")
	}
	waitOwnedRustWorkerPIDsGone(t, pid)
}

func TestRustWorkerActualHostLossReapsOwnGroup(t *testing.T) {
	const fixtureDirectory = "REASONIX_TEST_RUST_PTY_HOST_LOSS_DIR"
	helper := rustWorkerFixture(t)
	if directory := os.Getenv(fixtureDirectory); directory != "" {
		spec := Spec{
			Path: "/bin/sh", Dir: directory, Env: []string{"PATH=/usr/bin:/bin"},
			Args:    []string{"-c", `sleep 12 & printf '%s %s\n' "$$" "$!" > terminal.pids; wait`},
			Columns: 80, Rows: 24,
		}
		proc, err := StartRustWorker(spec, helper)
		if err != nil {
			t.Fatal("isolated Go owner could not start the Rust PTY:", err)
		}
		t.Cleanup(func() { _ = proc.Close() })
		workerPID := proc.(*rustWorkerProcess).cmd.Process.Pid
		if err := os.WriteFile(filepath.Join(directory, "worker.pid"), []byte(strconv.Itoa(workerPID)), 0600); err != nil {
			t.Fatal("could not publish the private fixture worker PID")
		}
		// The outer test owns and terminates this exact Go process.
		time.Sleep(10 * time.Second)
		t.Fatal("isolated Go owner was not terminated")
	}

	directory := t.TempDir()
	owner := exec.Command(os.Args[0], "-test.run=^TestRustWorkerActualHostLossReapsOwnGroup$", "-test.timeout=15s")
	owner.Env = []string{fixtureDirectory + "=" + directory, rustWorkerTestPathEnv + "=" + helper}
	if err := owner.Start(); err != nil {
		t.Fatal("could not start an isolated Go owner:", err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = owner.Process.Kill()
			_ = owner.Wait()
		}
	})
	var ownedPIDs []int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		terminals, _ := os.ReadFile(filepath.Join(directory, "terminal.pids"))
		worker, _ := os.ReadFile(filepath.Join(directory, "worker.pid"))
		terminalIDs := strings.Fields(string(terminals))
		workerID := strings.TrimSpace(string(worker))
		if len(terminalIDs) == 2 && workerID != "" {
			var pids []int
			for _, id := range append(terminalIDs, workerID) {
				pid, err := strconv.Atoi(id)
				if err != nil || pid <= 1 {
					break
				}
				pids = append(pids, pid)
			}
			if len(pids) == 3 {
				ownedPIDs = pids
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(ownedPIDs) != 3 {
		t.Fatal("isolated Go owner did not start its fixture process group")
	}
	if err := owner.Process.Kill(); err != nil {
		t.Fatal("could not terminate the exact fixture owner:", err)
	}
	_ = owner.Wait()
	waited = true
	waitOwnedRustWorkerPIDsGone(t, ownedPIDs...)
}

func waitOwnedRustWorkerPIDsGone(t *testing.T, pids ...int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		allGone := true
		for _, pid := range pids {
			allGone = allGone && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
		}
		if allGone {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("owned fixture process survived PTY cleanup")
}
