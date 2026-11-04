package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CreatePipe produces a synchronous Windows writer and cannot enforce Go's
// write deadlines. Only the parent end of this private pipe uses overlapped
// I/O; the child sees a regular blocking standard input pipe.
func rustManagerInputPipe() (*os.File, *os.File, error) {
	var secret [16]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return nil, nil, err
	}
	name, err := windows.UTF16PtrFromString(`\\.\pipe\reasonix-terminal-control-` + hex.EncodeToString(secret[:]))
	if err != nil {
		return nil, nil, err
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, nil, err
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return nil, nil, err
	}
	attributes := windows.SecurityAttributes{SecurityDescriptor: descriptor}
	attributes.Length = uint32(unsafe.Sizeof(attributes))
	readHandle, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_INBOUND|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 64<<10, 0, &attributes)
	if err != nil {
		return nil, nil, err
	}
	writeHandle, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		_ = windows.CloseHandle(readHandle)
		return nil, nil, err
	}
	// CreateFile above connects the client end before we call ConnectNamedPipe.
	if err := windows.ConnectNamedPipe(readHandle, nil); err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		_ = windows.CloseHandle(writeHandle)
		_ = windows.CloseHandle(readHandle)
		return nil, nil, err
	}
	return os.NewFile(uintptr(readHandle), "terminal-manager-input"), os.NewFile(uintptr(writeHandle), "terminal-manager-control"), nil
}
