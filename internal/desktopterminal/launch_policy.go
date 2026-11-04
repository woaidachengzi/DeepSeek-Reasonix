package desktopterminal

import (
	"reasonix/internal/desktopbridge"
	"reasonix/internal/secrets"
	"reasonix/internal/terminalprocess"
)

// LaunchPolicy admits shells for one backend-owned workspace.
type LaunchPolicy struct {
	root string
}

func NewLaunchPolicy(root string) (LaunchPolicy, error) {
	actual, err := canonicalDir(root)
	if err != nil {
		return LaunchPolicy{}, desktopbridge.ErrTerminalUnavailable
	}
	return LaunchPolicy{root: actual}, nil
}

func (p LaunchPolicy) MatchesRoot(root string) bool {
	actual, err := canonicalDir(root)
	return err == nil && actual == p.root
}

func (p LaunchPolicy) ShellOptions() []desktopbridge.TerminalShellView {
	return shellOptions()
}

// Prepare resolves the shell, working directory, and sanitized environment
// before a worker sees any part of the request.
func (p LaunchPolicy) Prepare(path, shellID string) (terminalprocess.Spec, string, error) {
	dir, err := p.directory(path)
	if err != nil {
		return terminalprocess.Spec{}, "", err
	}
	command, err := resolveShell(shellID)
	if err != nil {
		return terminalprocess.Spec{}, "", err
	}
	return terminalprocess.Spec{
		Path: command.path, Args: command.args, Dir: dir,
		Env: terminalEnvironment(secrets.ProcessEnv()), Columns: 80, Rows: 24,
	}, command.label, nil
}
