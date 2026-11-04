package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"reasonix/internal/desktopbridge"
	"reasonix/internal/desktopterminal"
	"reasonix/internal/terminalprocess"
)

const (
	rustManagerLineLimit = 1 << 20
	rustManagerTimeout   = 2 * time.Second
	// The manager may spend two seconds closing its PTYs before replying.
	rustManagerCloseTimeout = 3 * time.Second
	// A create can spend three seconds waiting for worker startup and then
	// must leave time for that worker's close-and-reap path.
	rustManagerCreateTimeout = 5 * time.Second
	rustManagerStopGrace     = rustManagerCreateTimeout
	terminalMaxJSInteger     = 1<<53 - 1
)

type rustManagerSpec struct {
	Path    string   `json:"path"`
	Args    []string `json:"args"`
	Dir     string   `json:"dir"`
	Env     []string `json:"env"`
	Columns int      `json:"columns"`
	Rows    int      `json:"rows"`
}

type rustManagerCommand struct {
	ID         uint64           `json:"id"`
	Op         string           `json:"op"`
	TerminalID string           `json:"terminalId,omitempty"`
	Spec       *rustManagerSpec `json:"spec,omitempty"`
	Data       string           `json:"data,omitempty"`
	Columns    int              `json:"columns,omitempty"`
	Rows       int              `json:"rows,omitempty"`
	Title      string           `json:"title,omitempty"`
	Shell      string           `json:"shell,omitempty"`
	Epoch      uint64           `json:"epoch,omitempty"`
	Token      string           `json:"token,omitempty"`
}

type rustManagerFrame struct {
	Type  string          `json:"type"`
	ID    uint64          `json:"id"`
	OK    *bool           `json:"ok"`
	Value json.RawMessage `json:"value"`
	Error string          `json:"error"`
}

// One worker belongs to one session and remains the same object across an
// authorized controller replacement. A lost reply is never replayed.
type rustTerminalManager struct {
	policy    desktopterminal.LaunchPolicy
	sessionID string
	events    *desktopbridge.EventStream
	cmd       *exec.Cmd
	input     *os.File

	direct        bool
	directSocket  string
	directAddress string
	directMu      sync.Mutex
	directEpoch   uint64
	directToken   string

	gate     chan struct{}
	nextID   uint64 // protected by gate
	pending  atomic.Uint64
	response chan rustManagerFrame

	closing  atomic.Bool
	stopOnce sync.Once
	stopping chan struct{}
	done     chan struct{}
	exitErr  error // published by closing done
	close    func() error
}

var _ terminalManager = (*rustTerminalManager)(nil)

func newRustTerminalManager(root, sessionID string, events *desktopbridge.EventStream, worker string) (terminalManager, error) {
	manager, err := startRustTerminalManager(root, sessionID, events, worker, false)
	if err != nil {
		return nil, err
	}
	return manager, nil
}

func startRustTerminalManager(root, sessionID string, events *desktopbridge.EventStream, worker string, direct bool) (*rustTerminalManager, error) {
	if !supportedRustTerminalManager(direct) || strings.TrimSpace(sessionID) == "" || !filepath.IsAbs(worker) {
		return nil, desktopbridge.ErrTerminalUnavailable
	}
	policy, err := desktopterminal.NewLaunchPolicy(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(worker)
	if err != nil || !validRustTerminalExecutable(worker, info.Mode()) {
		return nil, desktopbridge.ErrTerminalUnavailable
	}
	childInput, input, err := rustManagerInputPipe()
	if err != nil {
		return nil, desktopbridge.ErrTerminalUnavailable
	}
	defer childInput.Close()
	output, childOutput, err := os.Pipe()
	if err != nil {
		_ = input.Close()
		return nil, desktopbridge.ErrTerminalUnavailable
	}
	defer childOutput.Close()
	args := []string{"--manager"}
	var directSocket string
	if direct && runtime.GOOS == "windows" {
		args = []string{"--manager-direct-tcp"}
	} else if direct {
		dir, err := os.MkdirTemp("/tmp", "reasonix-terminal-")
		if err != nil {
			_ = input.Close()
			_ = output.Close()
			return nil, desktopbridge.ErrTerminalUnavailable
		}
		directSocket = filepath.Join(dir, "socket")
		args = []string{"--manager-direct", directSocket}
	}
	cmd := exec.Command(worker, args...)
	cmd.Env = []string{}
	cmd.Stdin, cmd.Stdout = childInput, childOutput
	if err := cmd.Start(); err != nil {
		_ = input.Close()
		_ = output.Close()
		removeRustTerminalSocket(directSocket)
		return nil, desktopbridge.ErrTerminalUnavailable
	}
	// Keep only the parent ends while probing readiness. An early child exit
	// must reach the monitor without waiting for this constructor to return.
	_ = childInput.Close()
	_ = childOutput.Close()
	m := &rustTerminalManager{
		policy: policy, sessionID: sessionID, events: events, cmd: cmd, input: input,
		direct:       direct,
		directSocket: directSocket,
		gate:         make(chan struct{}, 1), response: make(chan rustManagerFrame, 1),
		stopping: make(chan struct{}), done: make(chan struct{}),
	}
	m.close = sync.OnceValue(m.shutdown)
	go m.monitor(output)
	if direct && runtime.GOOS == "windows" {
		var endpoint struct {
			Address string `json:"address"`
		}
		if err := m.call(rustManagerCommand{Op: "endpoint"}, &endpoint); err != nil || !validRustTerminalAddress(endpoint.Address) {
			m.stop()
			return nil, desktopbridge.ErrTerminalUnavailable
		}
		m.directAddress = endpoint.Address
	}
	return m, nil
}

func supportedRustTerminalManager(direct bool) bool {
	return runtime.GOOS == "darwin" || direct && (runtime.GOOS == "linux" || runtime.GOOS == "windows")
}

func validRustTerminalExecutable(path string, mode os.FileMode) bool {
	if !mode.IsRegular() {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Base(path), rustTerminalWorkerName+".exe")
	}
	return mode.Perm()&0111 != 0
}

func (m *rustTerminalManager) MatchesOwner(root, sessionID string, events *desktopbridge.EventStream) bool {
	return sessionID == m.sessionID && events == m.events && m.policy.MatchesRoot(root)
}

func (m *rustTerminalManager) stop() {
	m.stopOnce.Do(func() {
		close(m.stopping)
		_ = m.input.Close()
		time.AfterFunc(rustManagerStopGrace, func() {
			select {
			case <-m.done:
				return
			default:
			}
			// EOF is the worker's cleanup path. This last resort can target
			// only the exact exec child and does not prove its PTYs closed.
			_ = m.cmd.Process.Kill()
		})
	})
}

func (m *rustTerminalManager) monitor(output *os.File) {
	clean := m.readFrames(output)
	_ = output.Close()
	m.stop()
	if err := m.cmd.Wait(); err != nil || !clean || !m.closing.Load() {
		m.exitErr = desktopbridge.ErrTerminalUnavailable
	}
	removeRustTerminalSocket(m.directSocket)
	close(m.done)
}

func (m *rustTerminalManager) readFrames(output *os.File) bool {
	scanner := bufio.NewScanner(output)
	scanner.Buffer(make([]byte, 32<<10), rustManagerLineLimit)
	for scanner.Scan() {
		var frame rustManagerFrame
		if !decodeRustManager(scanner.Bytes(), &frame) {
			return false
		}
		switch frame.Type {
		case "response":
			if frame.ID == 0 || frame.OK == nil || !m.pending.CompareAndSwap(frame.ID, 0) {
				return false
			}
			select {
			case m.response <- frame:
			default:
				return false
			}
		case "output":
			var output desktopbridge.TerminalOutputView
			if m.direct || !frame.isEvent() || !decodeRustManager(frame.Value, &output) ||
				!validRustManagerOutput(output, 8<<10) || output.Start == output.End {
				return false
			}
			if !m.closing.Load() && m.events != nil {
				m.events.TerminalOutput(m.sessionID, output)
			}
		case "exit":
			var exit desktopbridge.TerminalExitView
			if m.direct || !frame.isEvent() || !decodeRustManager(frame.Value, &exit) ||
				!validRustManagerID(exit.ID) || !validRustManagerExit(exit.ExitCode) {
				return false
			}
			if !m.closing.Load() && m.events != nil {
				m.events.TerminalExit(m.sessionID, exit)
			}
		default:
			return false
		}
	}
	return scanner.Err() == nil
}

func (f rustManagerFrame) isEvent() bool {
	return f.ID == 0 && f.OK == nil && f.Error == "" && len(f.Value) != 0
}

func decodeRustManager(raw []byte, target any) bool {
	if !utf8.Valid(raw) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target) == nil && decoder.Decode(new(json.RawMessage)) == io.EOF
}

func (m *rustTerminalManager) request(ctx context.Context, command rustManagerCommand, result any, deadline time.Time) error {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case m.gate <- struct{}{}:
	case <-m.stopping:
		return desktopbridge.ErrTerminalUnavailable
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return desktopbridge.ErrTerminalBusy
	}
	defer func() { <-m.gate }()
	select {
	case <-m.stopping:
		return desktopbridge.ErrTerminalUnavailable
	default:
	}
	if m.closing.Load() && command.Op != "shutdown" && command.Op != "revoke" {
		return desktopbridge.ErrTerminalUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(deadline) {
		return desktopbridge.ErrTerminalBusy
	}
	m.nextID++
	if m.nextID == 0 {
		m.stop()
		return desktopbridge.ErrTerminalUnavailable
	}
	command.ID = m.nextID
	line, err := json.Marshal(command)
	if err != nil || len(line) >= rustManagerLineLimit {
		return desktopbridge.ErrTerminalInput
	}
	m.pending.Store(command.ID)
	line = append(line, '\n')
	if err := m.input.SetWriteDeadline(deadline); err != nil {
		m.stop()
		return desktopbridge.ErrTerminalUnavailable
	}
	if n, err := m.input.Write(line); err != nil || n != len(line) {
		m.stop()
		return desktopbridge.ErrTerminalUnavailable
	}
	var reply rustManagerFrame
	select {
	case reply = <-m.response:
	case <-m.stopping:
		// The worker can close stdout immediately after its last reply.
		select {
		case reply = <-m.response:
		default:
			return desktopbridge.ErrTerminalUnavailable
		}
	case <-timer.C:
		m.stop()
		return desktopbridge.ErrTerminalUnavailable
	}
	if !*reply.OK {
		if len(reply.Value) == 0 || bytes.Equal(reply.Value, []byte("null")) {
			switch reply.Error {
			case "unavailable":
				return desktopbridge.ErrTerminalUnavailable
			case "not_found":
				return desktopbridge.ErrTerminalNotFound
			case "invalid":
				return desktopbridge.ErrTerminalInput
			case "busy":
				return desktopbridge.ErrTerminalBusy
			}
		}
	} else if reply.Error == "" {
		if result == nil && (len(reply.Value) == 0 || bytes.Equal(reply.Value, []byte("null"))) {
			return nil
		}
		if result != nil && !bytes.Equal(reply.Value, []byte("null")) && decodeRustManager(reply.Value, result) {
			return nil
		}
	}
	m.stop()
	return desktopbridge.ErrTerminalUnavailable
}

func (m *rustTerminalManager) call(command rustManagerCommand, result any) error {
	timeout := rustManagerTimeout
	if command.Op == "close" {
		timeout = rustManagerCloseTimeout
	}
	return m.request(context.Background(), command, result, time.Now().Add(timeout))
}

func validRustManagerID(id string) bool {
	return len(id) == 32 && strings.IndexFunc(id, func(r rune) bool {
		return (r < '0' || r > '9') && (r < 'a' || r > 'f')
	}) < 0
}

func validRustManagerExit(code int) bool {
	return int64(code) >= -2147483648 && int64(code) <= 4294967295
}

func validRustManagerSession(session desktopbridge.TerminalSessionView) bool {
	return validRustManagerID(session.ID) && session.CreatedAt >= 0 && session.CreatedAt <= terminalMaxJSInteger &&
		utf8.RuneCountInString(session.Title) <= 80 && strings.IndexFunc(session.Title, unicode.IsControl) < 0 &&
		len(session.Cwd) <= 32768 && len(session.Shell) <= 1024 &&
		(session.ExitCode == nil || validRustManagerExit(*session.ExitCode))
}

func validRustManagerOutput(output desktopbridge.TerminalOutputView, limit int) bool {
	if !validRustManagerID(output.ID) || output.End > terminalMaxJSInteger || output.End < output.Start ||
		len(output.Data) > base64.StdEncoding.EncodedLen(limit) || strings.ContainsAny(output.Data, "\r\n") {
		return false
	}
	data, err := base64.StdEncoding.Strict().DecodeString(output.Data)
	return err == nil && len(data) <= limit && output.End-output.Start == uint64(len(data))
}

func (m *rustTerminalManager) Workspace() (desktopbridge.TerminalWorkspaceView, error) {
	var sessions []desktopbridge.TerminalSessionView
	if err := m.call(rustManagerCommand{Op: "list"}, &sessions); err != nil {
		return desktopbridge.TerminalWorkspaceView{}, err
	}
	if len(sessions) > desktopterminal.SessionLimit {
		m.stop()
		return desktopbridge.TerminalWorkspaceView{}, desktopbridge.ErrTerminalUnavailable
	}
	seen := make(map[string]bool, len(sessions))
	for _, session := range sessions {
		if !validRustManagerSession(session) || seen[session.ID] {
			m.stop()
			return desktopbridge.TerminalWorkspaceView{}, desktopbridge.ErrTerminalUnavailable
		}
		seen[session.ID] = true
	}
	return desktopbridge.TerminalWorkspaceView{Available: true, Sessions: sessions, Shells: m.policy.ShellOptions()}, nil
}

func (m *rustTerminalManager) Create(ctx context.Context, path, shellID string) (desktopbridge.TerminalSessionView, error) {
	if err := ctx.Err(); err != nil {
		return desktopbridge.TerminalSessionView{}, err
	}
	spec, label, err := m.policy.Prepare(path, shellID)
	if err != nil {
		return desktopbridge.TerminalSessionView{}, err
	}
	// encoding/json replaces invalid UTF-8. Refuse it instead of executing a
	// shell with changed argv, cwd, or environment bytes.
	for _, fields := range [][]string{{spec.Path, spec.Dir, label}, spec.Args, spec.Env} {
		for _, field := range fields {
			if !utf8.ValidString(field) {
				return desktopbridge.TerminalSessionView{}, desktopbridge.ErrTerminalInput
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return desktopbridge.TerminalSessionView{}, err
	}
	command := rustManagerCommand{Op: "create", Title: label, Shell: label, Spec: &rustManagerSpec{
		Path: spec.Path, Args: append([]string{}, spec.Args...), Dir: spec.Dir,
		Env: (&exec.Cmd{Env: append([]string{}, spec.Env...)}).Environ(), Columns: spec.Columns, Rows: spec.Rows,
	}}
	var session desktopbridge.TerminalSessionView
	if err := m.request(ctx, command, &session, time.Now().Add(rustManagerCreateTimeout)); err != nil {
		return desktopbridge.TerminalSessionView{}, err
	}
	if !validRustManagerSession(session) || session.Cwd != spec.Dir || session.Shell != label || session.Title != label {
		m.stop()
		return desktopbridge.TerminalSessionView{}, desktopbridge.ErrTerminalUnavailable
	}
	if err := ctx.Err(); err != nil {
		// Once a create is sent, obtain its receipt so only that terminal is
		// closed on cancellation. An uncertain close shuts down the worker.
		if closeErr := m.CloseTerminal(session.ID); closeErr != nil {
			m.stop()
		}
		return desktopbridge.TerminalSessionView{}, err
	}
	return session, nil
}

func (m *rustTerminalManager) terminalCall(command rustManagerCommand, result any) error {
	command.TerminalID = strings.TrimSpace(command.TerminalID)
	if !validRustManagerID(command.TerminalID) {
		return desktopbridge.ErrTerminalNotFound
	}
	return m.call(command, result)
}

func (m *rustTerminalManager) Write(id string, data []byte) error {
	if len(data) == 0 || len(data) > desktopbridge.TerminalInputLimit {
		return desktopbridge.ErrTerminalInput
	}
	return m.terminalCall(rustManagerCommand{Op: "input", TerminalID: id, Data: base64.StdEncoding.EncodeToString(data)}, nil)
}

func (m *rustTerminalManager) Resize(id string, columns, rows int) error {
	if columns <= 0 || columns > terminalprocess.MaxColumns || rows <= 0 || rows > terminalprocess.MaxRows {
		return desktopbridge.ErrTerminalInput
	}
	return m.terminalCall(rustManagerCommand{Op: "resize", TerminalID: id, Columns: columns, Rows: rows}, nil)
}

func (m *rustTerminalManager) Rename(id, title string) error {
	title, err := desktopterminal.NormalizeTitle(title)
	if err != nil {
		return err
	}
	return m.terminalCall(rustManagerCommand{Op: "rename", TerminalID: id, Title: title}, nil)
}

func (m *rustTerminalManager) CloseTerminal(id string) error {
	return m.terminalCall(rustManagerCommand{Op: "close", TerminalID: id}, nil)
}

func (m *rustTerminalManager) Output(id string) (desktopbridge.TerminalOutputView, error) {
	var output desktopbridge.TerminalOutputView
	if err := m.terminalCall(rustManagerCommand{Op: "output", TerminalID: id}, &output); err != nil {
		return desktopbridge.TerminalOutputView{}, err
	}
	if output.ID != strings.TrimSpace(id) || !validRustManagerOutput(output, desktopterminal.OutputLimit) {
		m.stop()
		return desktopbridge.TerminalOutputView{}, desktopbridge.ErrTerminalUnavailable
	}
	return output, nil
}

func (m *rustTerminalManager) Close() error { return m.close() }

func (m *rustTerminalManager) shutdown() error {
	m.closing.Store(true)
	var err error
	if m.direct {
		err = m.revoke()
	}
	deadline := time.Now().Add(rustManagerCloseTimeout)
	if err == nil {
		err = m.request(context.Background(), rustManagerCommand{Op: "shutdown"}, nil, deadline)
	}
	m.stop()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-m.done:
		if err == nil && m.exitErr == nil {
			return nil
		}
	case <-timer.C:
	}
	return desktopbridge.ErrTerminalUnavailable
}
