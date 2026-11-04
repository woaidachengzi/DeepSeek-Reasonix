package main

import (
	"context"
	"os"

	"golang.org/x/sys/windows"
)

func watchNativeHost(ctx context.Context, expected int) (context.Context, context.CancelFunc, error) {
	host, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(expected))
	if err != nil {
		return nil, nil, errInvalidHostPID
	}
	release := func() { _ = windows.CloseHandle(host) }
	parent := func() int {
		status, err := windows.WaitForSingleObject(host, 0)
		if err == nil && status == uint32(windows.WAIT_TIMEOUT) {
			return expected
		}
		return 0
	}
	// Windows records the original numeric parent PID even after its exit.
	// The acquired process must have existed before this bridge was created.
	hostCreated, hostErr := windowsProcessCreationTime(host)
	bridgeCreated, bridgeErr := windowsProcessCreationTime(windows.CurrentProcess())
	if hostErr != nil || bridgeErr != nil || hostCreated >= bridgeCreated || os.Getppid() != expected || parent() != expected {
		release()
		return nil, nil, errInvalidHostPID
	}
	return pollNativeHost(ctx, expected, parent, release)
}

func windowsProcessCreationTime(process windows.Handle) (uint64, error) {
	var created, exited, kernel, user windows.Filetime
	err := windows.GetProcessTimes(process, &created, &exited, &kernel, &user)
	return uint64(created.HighDateTime)<<32 | uint64(created.LowDateTime), err
}

func nativeOutputPipeGuard(int) func() { return func() {} }
