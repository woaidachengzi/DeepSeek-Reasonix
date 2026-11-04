package main

import (
	"context"
	"errors"
	"os"
	"time"
)

type startupLease struct {
	directory string
	remove    func()
	lost      func(int) bool
}

func (lease *startupLease) cleanup() {
	if lease != nil {
		lease.remove()
	}
}

func (lease *startupLease) hostGone(pid int) bool {
	return lease != nil && lease.lost(pid)
}

var errInvalidHostPID = errors.New("--host-pid must identify the actual native parent process")

// Only the actual native launcher can own this bridge's lifetime. Losing
// that parent cancels the local runtime and closes its terminal workers.
func hostLifetimeContext(ctx context.Context, expected int) (context.Context, context.CancelFunc, error) {
	if expected == 0 {
		return ctx, func() {}, nil // Existing standalone bridge clients.
	}
	if expected <= 1 || os.Getppid() != expected {
		return nil, nil, errInvalidHostPID
	}
	return watchNativeHost(ctx, expected)
}

func pollNativeHost(ctx context.Context, expected int, parent func() int, release func()) (context.Context, context.CancelFunc, error) {
	owned, cancel := context.WithCancel(ctx)
	finished := make(chan struct{})
	ticker := time.NewTicker(100 * time.Millisecond)
	go func() {
		defer close(finished)
		defer release()
		defer ticker.Stop()
		watchHostLifetime(owned, cancel, expected, parent, ticker.C)
	}()
	return owned, func() {
		cancel()
		<-finished
	}, nil
}

func watchHostLifetime(ctx context.Context, cancel context.CancelFunc, expected int, parent func() int, ticks <-chan time.Time) {
	for {
		if parent() != expected {
			cancel()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}
