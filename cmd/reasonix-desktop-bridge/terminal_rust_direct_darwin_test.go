package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"reasonix/internal/desktopbridge"
)

func TestRustDirectTerminalBindFencesOwnershipAndLegacyDataRoutes(t *testing.T) {
	terminalLeaseTestProfile(t)
	// The fixture acknowledges each expected control operation in order and
	// exits on any legacy data request or lost grant/revoke ordering.
	worker := filepath.Join(t.TempDir(), "worker")
	const script = `#!/bin/sh
[ "$1" = --manager-direct ] || exit 1
while IFS= read -r line; do
  id=${line#*:}; id=${id%%,*}
  case "$id:$line" in
    1:*'"op":"grant"'*'"epoch":1,"token":"'*) ;;
    2:*'"op":"revoke"'*'"epoch":1}'*) ;;
    3:*'"op":"grant"'*'"epoch":2,"token":"'*) ;;
    4:*'"op":"revoke"'*'"epoch":2}'*) ;;
    5:*'"op":"shutdown"'*) ;;
    *) exit 2 ;;
  esac
  printf '{"type":"response","id":%s,"ok":true,"value":null}\n' "$id"
  [ "$id" != 5 ] || exit 0
done
exit 3
`
	if err := os.WriteFile(worker, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	events := desktopbridge.NewEventStream(32)
	factory := newControllerFactory(events)
	factory.newTerminalManager = func(root, sessionID string, events *desktopbridge.EventStream) (terminalManager, error) {
		return startRustTerminalManager(root, sessionID, events, worker, true)
	}
	manager := desktopbridge.NewRuntimeManager(factory)
	t.Cleanup(func() { _ = manager.Shutdown() })
	bridge := newBridgeServerWithEvents(testToken, "rust-direct-fixture", manager, events)
	bridge.terminalDirect = true
	const root = "/v1/sessions/direct-owner/terminal"
	const bind = root + ":bind"
	handler := bridge.handler()
	request := func(method, route, body string, authorize bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, route, strings.NewReader(body))
		if authorize {
			r.Header.Set("Authorization", "Bearer "+testToken)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		return response
	}
	if request("POST", bind, `{}`, false).Code != http.StatusUnauthorized {
		t.Fatal("bind bypassed bridge authentication")
	}
	if request("POST", bind, `{}`, true).Code != http.StatusNotFound {
		t.Fatal("bind granted access before session was admitted")
	}
	ctx := context.Background()
	if _, err := manager.Open(ctx, desktopbridge.OpenRequest{SessionID: "direct-owner", WorkspaceRoot: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if request("POST", "/v1/sessions/foreign/terminal:bind", `{}`, true).Code != http.StatusNotFound {
		t.Fatal("bind accepted a foreign session")
	}
	if request("POST", bind, `{"epoch":2}`, true).Code != http.StatusBadRequest {
		t.Fatal("bind accepted caller-controlled ownership")
	}
	metadata := request("GET", root, "", true)
	var workspace terminalWorkspaceResponse
	if metadata.Code != http.StatusOK || json.Unmarshal(metadata.Body.Bytes(), &workspace) != nil ||
		!workspace.Workspace.Available || workspace.Workspace.Sessions == nil || len(workspace.Workspace.Sessions) != 0 || len(workspace.Workspace.Shells) == 0 {
		t.Fatal("direct workspace response did not return metadata only", metadata.Code)
	}
	for _, route := range []struct{ method, path string }{
		{"GET", "/terminal-id/output"}, {"POST", "/terminal-id/input"}, {"POST", "/terminal-id/resize"},
		{"PATCH", "/terminal-id/title"}, {"DELETE", "/terminal-id"},
	} {
		status := request(route.method, root+route.path, `{}`, true).Code
		if status != http.StatusNotFound && status != http.StatusMethodNotAllowed {
			t.Fatal("direct backend exposed a legacy terminal data route", route, status)
		}
	}
	readEndpoint := func(body string) desktopbridge.TerminalEndpoint {
		t.Helper()
		response := request("POST", bind, body, true)
		var view terminalBindResponse
		if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" ||
			json.Unmarshal(response.Body.Bytes(), &view) != nil || view.ProtocolVersion != desktopbridge.ProtocolVersion {
			t.Fatal("native capability response invalid", response.Code)
		}
		return view.Endpoint
	}
	first := readEndpoint("")
	if first.Epoch != 1 || len(first.Token) != 64 || !filepath.IsAbs(first.Path) || len(first.Path) >= 104 {
		t.Fatal("invalid first endpoint")
	}
	if info, err := os.Stat(filepath.Dir(first.Path)); err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("terminal socket directory is not owner-only")
	}
	if readEndpoint("{}") != first {
		t.Fatal("same controller lost its current endpoint")
	}
	if _, err := manager.SetSessionModel(ctx, "direct-owner", "fixture/ordinary"); err != nil {
		t.Fatal(err)
	}
	second := readEndpoint("{}")
	if second.Epoch != 2 || second.Path != first.Path || second.Token == first.Token {
		t.Fatal("controller replacement did not rotate the retained worker grant")
	}
	if err := manager.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(first.Path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("worker socket directory was not reclaimed")
	}
	if request("POST", bind, `{}`, true).Code == http.StatusOK {
		t.Fatal("closed terminal owner retained access")
	}
}

func TestRustDirectTerminalWorkerRejectsRevokedSocketAndKeepsPTY(t *testing.T) {
	worker := os.Getenv("REASONIX_TERMINAL_TEST_RUST_DIRECT_WORKER_BIN")
	if worker == "" {
		t.Skip("set REASONIX_TERMINAL_TEST_RUST_DIRECT_WORKER_BIN to the Rust worker")
	}
	terminalLeaseTestProfile(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	ctx := context.Background()
	events := desktopbridge.NewEventStream(128)
	factory := newControllerFactory(events)
	factory.newTerminalManager = func(root, sessionID string, events *desktopbridge.EventStream) (terminalManager, error) {
		return startRustTerminalManager(root, sessionID, events, worker, true)
	}
	manager := desktopbridge.NewRuntimeManager(factory)
	t.Cleanup(func() { _ = manager.Shutdown() })
	const session = "rust-direct-real-owner"
	if _, err := manager.Open(ctx, desktopbridge.OpenRequest{SessionID: session, WorkspaceRoot: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	terminal, err := manager.CreateTerminal(ctx, session, ".", "sh")
	if err != nil {
		t.Fatal(err)
	}
	bind := func() desktopbridge.TerminalEndpoint {
		t.Helper()
		endpoint, err := manager.BindTerminal(session)
		if err != nil {
			t.Fatal(err)
		}
		return endpoint
	}
	first := bind()
	call := func(endpoint desktopbridge.TerminalEndpoint, command rustManagerCommand) (*bufio.Reader, net.Conn, rustManagerFrame, error) {
		connection, err := net.DialTimeout("unix", endpoint.Path, time.Second)
		if err != nil {
			return nil, nil, rustManagerFrame{}, err
		}
		t.Cleanup(func() { _ = connection.Close() })
		if err := connection.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
			t.Fatal(err)
		}
		command.ID, command.Epoch, command.Token = 1, endpoint.Epoch, endpoint.Token
		request := struct {
			rustManagerCommand
			RequestID string `json:"requestId,omitempty"`
		}{rustManagerCommand: command}
		if command.Op == "input" {
			request.RequestID = "direct-input-fixture"
		}
		if err := json.NewEncoder(connection).Encode(request); err != nil {
			return nil, connection, rustManagerFrame{}, err
		}
		reader := bufio.NewReader(connection)
		line, err := reader.ReadBytes('\n')
		var response rustManagerFrame
		if err == nil && (!decodeRustManager(line, &response) || response.Type != "response" || response.ID != 1 || response.OK == nil) {
			t.Fatal("worker returned invalid data response")
		}
		return reader, connection, response, err
	}
	reader, subscription, response, err := call(first, rustManagerCommand{Op: "subscribe"})
	if err != nil || !*response.OK {
		t.Fatal("authorized old-owner socket failed to subscribe", err)
	}
	if _, err := manager.SetSessionModel(ctx, session, "fixture/ordinary"); err != nil {
		t.Fatal(err)
	}
	second := bind()
	if first.Path != second.Path || first.Epoch+1 != second.Epoch || first.Token == second.Token {
		t.Fatal("model rebuild did not transfer and rotate the existing worker")
	}
	defer subscription.Close()
	for {
		if _, err := reader.ReadBytes('\n'); err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				t.Fatal("old subscription remained open after owner revocation", err)
			}
			break
		}
	}
	_, old, stale, err := call(first, rustManagerCommand{Op: "input", TerminalID: terminal.ID, Data: "YQ=="})
	if old != nil {
		_ = old.Close()
	}
	if err == nil && *stale.OK {
		t.Fatal("revoked capability reopened terminal input")
	}
	_, current, response, err := call(second, rustManagerCommand{Op: "list"})
	if current != nil {
		_ = current.Close()
	}
	var sessions []desktopbridge.TerminalSessionView
	if err != nil || !*response.OK || json.Unmarshal(response.Value, &sessions) != nil ||
		len(sessions) != 1 || sessions[0].ID != terminal.ID || !sessions[0].Running {
		t.Fatal("new capability lost the retained PTY", err)
	}
	command := "printf '%s%s\\n' 'rust-direct-' 'shell-proof'\n"
	_, current, response, err = call(second, rustManagerCommand{Op: "input", TerminalID: terminal.ID, Data: base64.StdEncoding.EncodeToString([]byte(command))})
	if current != nil {
		_ = current.Close()
	}
	if err != nil || !*response.OK {
		t.Fatal("current owner could not send direct input", err)
	}
	var output desktopbridge.TerminalOutputView
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, current, response, err = call(second, rustManagerCommand{Op: "output", TerminalID: terminal.ID})
		if current != nil {
			_ = current.Close()
		}
		if err != nil || !*response.OK || json.Unmarshal(response.Value, &output) != nil {
			t.Fatal("direct output snapshot failed", err)
		}
		data, err := base64.StdEncoding.DecodeString(output.Data)
		if err == nil && strings.Contains(string(data), "rust-direct-shell-proof") {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("new capability input did not reach the retained shell")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := manager.Shutdown(); err != nil {
		t.Fatal(err)
	}
	replay, resync, _, cancel := events.Subscribe(0)
	defer cancel()
	if resync {
		t.Fatal("fixture overflowed the Go event stream")
	}
	for _, event := range replay {
		if event.EventKind == "terminal_output" || event.EventKind == "terminal_exit" {
			t.Fatal("terminal data leaked through Go events")
		}
	}
}
