package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"

	"reasonix/internal/desktopbridge"
	"reasonix/internal/desktopterminal"
	"reasonix/internal/terminalprocess"
)

var _ desktopbridge.RuntimeTerminalProvider = (*controllerRuntime)(nil)

type terminalManager interface {
	Workspace() (desktopbridge.TerminalWorkspaceView, error)
	Create(context.Context, string, string) (desktopbridge.TerminalSessionView, error)
	Write(string, []byte) error
	Resize(string, int, int) error
	Rename(string, string) error
	CloseTerminal(string) error
	Output(string) (desktopbridge.TerminalOutputView, error)
	Close() error
	MatchesOwner(string, string, *desktopbridge.EventStream) bool
}

type terminalManagerFactory func(string, string, *desktopbridge.EventStream) (terminalManager, error)

const rustDirectTerminalBackend = "rust-direct"

const rustTerminalWorkerName = "reasonix-terminal-runtime"

// The ordinary Go backend remains the default. An explicit Rust pilot can
// only execute the worker shipped alongside this bridge, never a renderer-
// supplied executable or a program resolved through PATH.
func configuredTerminalStarter() desktopterminal.ProcessStarter {
	if os.Getenv("REASONIX_DESKTOP_TERMINAL_BACKEND") != "rust" {
		return nil
	}
	worker := bundledTerminalWorker()
	return func(spec terminalprocess.Spec) (terminalprocess.Process, error) {
		if worker == "" {
			return nil, desktopbridge.ErrTerminalUnavailable
		}
		return terminalprocess.StartRustWorker(spec, worker)
	}
}

func configuredRustTerminalManager(backend string) terminalManagerFactory {
	if backend != "rust-manager" && backend != rustDirectTerminalBackend {
		return nil
	}
	worker := bundledTerminalWorker()
	return func(root, sessionID string, events *desktopbridge.EventStream) (terminalManager, error) {
		if backend == "rust-manager" {
			return newRustTerminalManager(root, sessionID, events, worker)
		}
		manager, err := startRustTerminalManager(root, sessionID, events, worker, true)
		if err != nil {
			return nil, err
		}
		return manager, nil
	}
}

func bundledTerminalWorker() string {
	bridge, err := os.Executable()
	if err != nil || !filepath.IsAbs(bridge) {
		return ""
	}
	name := rustTerminalWorkerName
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(filepath.Dir(bridge), name)
}

// Caller holds terminalMu through each bounded operation. A retained manager
// can never be reached by a delayed old-controller action after transfer.
func (r *controllerRuntime) terminalOwnerLocked() (terminalManager, error) {
	if r.terminalsClosed || r.deleted.Load() || r.deleting.Load() || r.controller == nil {
		return nil, desktopbridge.ErrTerminalUnavailable
	}
	if r.terminals == nil {
		root := r.controller.WorkspaceRoot()
		var manager terminalManager
		var err error
		if r.newTerminalManager != nil {
			manager, err = r.newTerminalManager(root, r.sessionID, r.terminalEvents)
		} else {
			manager, err = desktopterminal.NewWithProcessStarter(root, r.sessionID, r.terminalEvents, r.startTerminal)
		}
		if err != nil {
			return nil, err
		}
		r.terminals = manager
	}
	return r.terminals, nil
}

func (r *controllerRuntime) closeTerminals() error {
	r.terminalMu.Lock()
	r.terminalsClosed = true
	manager := r.terminals
	r.terminalMu.Unlock()
	if manager != nil {
		return manager.Close()
	}
	return nil
}

func (r *controllerRuntime) TerminalWorkspace() (desktopbridge.TerminalWorkspaceView, error) {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	manager, err := r.terminalOwnerLocked()
	if err != nil {
		return desktopbridge.TerminalWorkspaceView{}, err
	}
	if direct, ok := manager.(*rustTerminalManager); ok && direct.direct {
		if !direct.directAvailable() {
			return desktopbridge.TerminalWorkspaceView{}, desktopbridge.ErrTerminalUnavailable
		}
		// The native host reads sessions over the worker socket. Go owns
		// shell policy and still uses the full manager list for eviction.
		return desktopbridge.TerminalWorkspaceView{
			Available: true, Sessions: []desktopbridge.TerminalSessionView{}, Shells: direct.policy.ShellOptions(),
		}, nil
	}
	return manager.Workspace()
}

func (r *controllerRuntime) BindTerminal() (desktopbridge.TerminalEndpoint, error) {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	manager, err := r.terminalOwnerLocked()
	if err != nil {
		return desktopbridge.TerminalEndpoint{}, err
	}
	direct, ok := manager.(*rustTerminalManager)
	if !ok || !direct.direct {
		return desktopbridge.TerminalEndpoint{}, desktopbridge.ErrTerminalUnavailable
	}
	return direct.bind()
}

func (r *controllerRuntime) CreateTerminal(ctx context.Context, path, shellID string) (desktopbridge.TerminalSessionView, error) {
	r.terminalMu.Lock()
	manager, err := r.terminalOwnerLocked()
	if err != nil {
		r.terminalMu.Unlock()
		return desktopbridge.TerminalSessionView{}, err
	}
	r.terminalCreating++
	r.terminalMu.Unlock()
	defer func() { r.terminalMu.Lock(); r.terminalCreating--; r.terminalMu.Unlock() }()
	return manager.Create(ctx, path, shellID)
}

func (r *controllerRuntime) WriteTerminal(id string, data []byte) error {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	manager, err := r.terminalOwnerLocked()
	if err != nil {
		return err
	}
	return manager.Write(id, data)
}

func (r *controllerRuntime) ResizeTerminal(id string, columns, rows int) error {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	manager, err := r.terminalOwnerLocked()
	if err != nil {
		return err
	}
	return manager.Resize(id, columns, rows)
}

func (r *controllerRuntime) RenameTerminal(id, title string) error {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	manager, err := r.terminalOwnerLocked()
	if err != nil {
		return err
	}
	return manager.Rename(id, title)
}

func (r *controllerRuntime) CloseTerminal(id string) error {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	manager, err := r.terminalOwnerLocked()
	if err != nil {
		return err
	}
	return manager.CloseTerminal(id)
}

func (r *controllerRuntime) TerminalOutput(id string) (desktopbridge.TerminalOutputView, error) {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	manager, err := r.terminalOwnerLocked()
	if err != nil {
		return desktopbridge.TerminalOutputView{}, err
	}
	return manager.Output(id)
}
