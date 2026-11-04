//go:build darwin || linux

package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

func watchNativeHost(ctx context.Context, expected int) (context.Context, context.CancelFunc, error) {
	// A new parent after reparenting is observable even if the old PID is
	// subsequently reused by an unrelated process.
	return pollNativeHost(ctx, expected, os.Getppid, func() {})
}

// Tauri owns the output pipe readers. After its death, shutdown logging must
// return EPIPE so defers can run. Notify handles SIGPIPE in this Go process
// without making an ignored disposition survive exec into shell subprocesses.
func nativeOutputPipeGuard(expected int) func() {
	if expected <= 1 || os.Getppid() != expected {
		return func() {}
	}
	notifications := make(chan os.Signal, 1)
	signal.Notify(notifications, syscall.SIGPIPE)
	return func() { signal.Stop(notifications) }
}
