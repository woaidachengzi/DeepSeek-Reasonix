//go:build !darwin && !linux && !windows

package main

import "context"

func watchNativeHost(context.Context, int) (context.Context, context.CancelFunc, error) {
	return nil, nil, errInvalidHostPID
}

func nativeOutputPipeGuard(int) func() { return func() {} }
