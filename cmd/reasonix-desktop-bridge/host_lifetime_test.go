package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

type observedTokenInput struct {
	io.ReadCloser
	reads chan struct{}
}

func (input observedTokenInput) Read(data []byte) (int, error) {
	input.reads <- struct{}{}
	return input.ReadCloser.Read(data)
}

func TestTokenHandshakeCancellationClosesOnlyItsOwnInput(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	if _, err := writer.Write([]byte("unfinished-token")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	reads := make(chan struct{}, 2)
	go func() { _, err := readBridgeTokenLine(ctx, observedTokenInput{reader, reads}); finished <- err }()
	// The first read consumes the partial line; the second is now blocked on
	// the still-open pipe. Cancellation must actually interrupt that read.
	for range 2 {
		select {
		case <-reads:
		case <-time.After(time.Second):
			t.Fatal("partial token input did not reach its blocked read")
		}
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("partial token handshake did not cancel: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("partial token handshake stayed blocked")
	}
	if _, err := reader.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatal("cancelled token pipe remained open")
	}
}

func TestHostLifetimeCancelsOnReparentingAndStopsAfterNormalExit(t *testing.T) {
	for _, reparent := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "parent-gone"}[reparent], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			parents := make(chan int, 2)
			parents <- 1234
			observed := make(chan struct{}, 2)
			ticks := make(chan time.Time, 1)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				watchHostLifetime(ctx, cancel, 1234, func() int {
					value := <-parents
					observed <- struct{}{}
					return value
				}, ticks)
			}()
			select {
			case <-observed:
			case <-time.After(time.Second):
				t.Fatal("parent was not checked")
			}
			select {
			case <-ctx.Done():
				t.Fatal("live parent was cancelled")
			default:
			}
			if reparent {
				parents <- 1
				ticks <- time.Time{}
			} else {
				cancel()
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
				t.Fatal("host lifetime was not cancelled")
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("host watcher did not stop")
			}
		})
	}
}

func TestRunRejectsForeignHostBeforeProfileOrReadinessWrites(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "missing-profile")
	t.Setenv("REASONIX_HOME", home)
	t.Setenv("REASONIX_STATE_HOME", home)
	ready := filepath.Join(root, "ready.json")
	for _, pid := range []int{-1, 1, os.Getpid()} {
		if err := run(context.Background(), config{listen: "127.0.0.1:0", readyFile: ready, launchID: "foreign-host", hostPID: pid}, testToken); err == nil {
			t.Fatal("invalid parent identity was accepted")
		}
		for _, path := range []string{home, ready} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("foreign parent startup wrote profile/readiness")
			}
		}
	}
}

func TestHostLifetimeDetectsRealParentExit(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("native host lifetime is unavailable")
	}
	const stage = "REASONIX_TEST_HOST_LIFETIME_STAGE"
	const parentPID = "REASONIX_TEST_HOST_LIFETIME_PARENT_PID"
	const armed = "host-lifetime-armed"
	const cancelled = "host-lifetime-cancelled"
	const run = "-test.run=^TestHostLifetimeDetectsRealParentExit$"
	switch os.Getenv(stage) {
	case "parent":
		// Windows parent identity uses process creation times. Make the fixture's
		// parent visibly older even on a system with coarse clock resolution.
		if runtime.GOOS == "windows" {
			time.Sleep(25 * time.Millisecond)
		}
		child := exec.Command(os.Args[0], run)
		child.Env = append(os.Environ(), stage+"=child", parentPID+"="+strconv.Itoa(os.Getpid()))
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Run(); err != nil {
			t.Fatal(err)
		}
		return
	case "child":
		expected, err := strconv.Atoi(os.Getenv(parentPID))
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop, err := hostLifetimeContext(context.Background(), expected)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		fmt.Println(armed)
		select {
		case <-ctx.Done():
			fmt.Println(cancelled)
		case <-time.After(5 * time.Second):
			t.Fatal("native parent exit did not cancel the bridge")
		}
		return
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	fixture := exec.Command(os.Args[0], run)
	fixture.Env = append(os.Environ(), stage+"=parent")
	fixture.Stdout, fixture.Stderr = writer, writer
	if err := fixture.Start(); err != nil {
		t.Fatal(err)
	}
	defer fixture.Wait()
	defer fixture.Process.Kill()
	_ = writer.Close()
	output := make(chan string, 8)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(output)
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			select {
			case output <- scanner.Text():
			case <-done:
				return
			}
		}
	}()
	expect := func(line string) {
		t.Helper()
		select {
		case actual := <-output:
			if actual != line {
				t.Fatalf("unexpected native fixture output %q, want %q", actual, line)
			}
		case <-time.After(4 * time.Second):
			t.Fatalf("native fixture did not emit %q", line)
		}
	}
	expect(armed)
	if err := fixture.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	expect(cancelled)
}
