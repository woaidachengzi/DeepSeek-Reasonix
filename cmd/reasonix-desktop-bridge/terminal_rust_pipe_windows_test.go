package main

import (
	"errors"
	"io"
	"os"
	"testing"
	"time"
)

func TestRustTerminalWindowsControlPipeHonorsWriteDeadline(t *testing.T) {
	reader, writer, err := rustManagerInputPipe()
	if err != nil {
		t.Fatal("unable to open the manager control pipe", err)
	}
	defer reader.Close()
	defer writer.Close()
	if _, err := io.WriteString(writer, "control"); err != nil {
		t.Fatal("control write failed", err)
	}
	var probe [7]byte
	if _, err := io.ReadFull(reader, probe[:]); err != nil || string(probe[:]) != "control" {
		t.Fatal("control pipe did not connect its peer", err)
	}
	if err := writer.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal("control pipe does not support write deadlines", err)
	}
	block := make([]byte, 1<<20)
	for err == nil {
		_, err = writer.Write(block)
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("blocked control write did not time out", err)
	}
}
