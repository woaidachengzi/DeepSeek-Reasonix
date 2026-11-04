package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"reasonix/internal/desktopbridge"
)

func TestRustTerminalManagerRejectsAnUnmatchedReply(t *testing.T) {
	worker := filepath.Join(t.TempDir(), "worker")
	if err := os.WriteFile(worker, []byte("#!/bin/sh\nread -r line\nprintf '%s\\n' '{\"type\":\"response\",\"id\":2,\"ok\":true,\"value\":[]}'\nwhile read -r line; do :; done\n"), 0700); err != nil {
		t.Fatal(err)
	}
	manager, err := newRustTerminalManager(t.TempDir(), "invalid-reply", nil, worker)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	for range 2 {
		if _, err := manager.Workspace(); !errors.Is(err, desktopbridge.ErrTerminalUnavailable) {
			t.Fatalf("unmatched worker reply did not stop the session: %v", err)
		}
	}
}

func TestRustTerminalManagerRetainsShellAcrossControllerTransfer(t *testing.T) {
	worker := os.Getenv("REASONIX_TERMINAL_TEST_RUST_WORKER_BIN")
	if worker == "" {
		t.Skip("set REASONIX_TERMINAL_TEST_RUST_WORKER_BIN to the Rust worker")
	}
	terminalLeaseTestProfile(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	events := desktopbridge.NewEventStream(128)
	root := t.TempDir()
	factory := newControllerFactory(events)
	factory.newTerminalManager = func(root, sessionID string, events *desktopbridge.EventStream) (terminalManager, error) {
		return newRustTerminalManager(root, sessionID, events, worker)
	}
	open := func() *controllerRuntime {
		t.Helper()
		result, err := factory.Open(context.Background(), desktopbridge.OpenRequest{SessionID: "rust-manager-test", WorkspaceRoot: root})
		if err != nil {
			t.Fatal(err)
		}
		controller := result.(*controllerRuntime)
		t.Cleanup(func() { _ = controller.ReleaseForReplacement() })
		return controller
	}
	source := open()
	view, err := source.CreateTerminal(context.Background(), ".", "sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := source.ResizeTerminal(view.ID, 97, 31); err != nil {
		t.Fatal(err)
	}
	owner := source.terminals
	lease, err := source.RetainTerminals()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	candidate := open()
	if err := lease.Attach(candidate); err != nil || candidate.terminals != owner {
		t.Fatalf("worker was not handed to the replacement: %v", err)
	}
	if err := source.WriteTerminal(view.ID, []byte("old-owner")); !errors.Is(err, desktopbridge.ErrTerminalUnavailable) {
		t.Fatal("old controller retained terminal input authority")
	}
	if err := candidate.RenameTerminal(view.ID, "已接管"); err != nil {
		t.Fatal(err)
	}
	workspace, err := candidate.TerminalWorkspace()
	if err != nil || len(workspace.Sessions) != 1 || workspace.Sessions[0].Title != "已接管" {
		t.Fatalf("replacement cannot read its terminal list: %v", err)
	}
	_, resync, live, cancel := events.Subscribe(events.LatestSequence())
	defer cancel()
	if resync {
		t.Fatal("fixture lost its event cursor")
	}
	if err := candidate.WriteTerminal(view.ID, []byte("printf '%s%s\\n' 'rust-pty-' 'owner'; stty size\n")); err != nil {
		t.Fatal(err)
	}
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	var received []byte
	for !bytes.Contains(received, []byte("rust-pty-owner")) || !bytes.Contains(received, []byte("31 97")) {
		select {
		case event := <-live:
			if event.EventKind != "terminal_output" {
				continue
			}
			var frame desktopbridge.TerminalOutputView
			if event.SessionID != "rust-manager-test" || json.Unmarshal(event.Payload, &frame) != nil || frame.ID != view.ID {
				t.Fatal("terminal output escaped its session")
			}
			data, err := base64.StdEncoding.DecodeString(frame.Data)
			if err != nil || len(received)+len(data) > 64<<10 {
				t.Fatal("invalid fixture output")
			}
			received = append(received, data...)
		case <-timeout.C:
			t.Fatal("replacement shell output timed out")
		}
	}
	snapshot, err := candidate.TerminalOutput(view.ID)
	if err != nil || snapshot.End <= snapshot.Start {
		t.Fatalf("replacement cannot read its output snapshot: %v", err)
	}
	if err := candidate.CloseTerminal(view.ID); err != nil {
		t.Fatal(err)
	}
	if err := candidate.closeTerminals(); err != nil {
		t.Fatal(err)
	}
}
