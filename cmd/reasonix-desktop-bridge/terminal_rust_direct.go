package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"reasonix/internal/desktopbridge"
)

// The worker may spend up to four seconds fencing an in-flight direct
// request before acknowledging revocation on its bounded control pipe.
const rustDirectControlTimeout = 6 * time.Second

func validRustTerminalAddress(address string) bool {
	port, found := strings.CutPrefix(address, "127.0.0.1:")
	if !found {
		return false
	}
	number, err := strconv.ParseUint(port, 10, 16)
	return err == nil && number != 0 && port == strconv.FormatUint(number, 10)
}

func removeRustTerminalSocket(path string) {
	if path != "" {
		_ = os.Remove(path)
		_ = os.Remove(filepath.Dir(path))
	}
}

func (m *rustTerminalManager) directAvailable() bool {
	select {
	case <-m.stopping:
		return false
	default:
		return !m.closing.Load()
	}
}

// The controller calls bind only after it owns the active runtime. Reusing a
// current grant makes native reconnects harmless; a detached controller never
// gets an opportunity to renew its old grant.
func (m *rustTerminalManager) bind() (desktopbridge.TerminalEndpoint, error) {
	m.directMu.Lock()
	defer m.directMu.Unlock()
	if !m.directAvailable() {
		return desktopbridge.TerminalEndpoint{}, desktopbridge.ErrTerminalUnavailable
	}
	if m.directToken == "" {
		if m.directEpoch == ^uint64(0) {
			m.stop()
			return desktopbridge.TerminalEndpoint{}, desktopbridge.ErrTerminalUnavailable
		}
		var secret [32]byte
		if _, err := rand.Read(secret[:]); err != nil {
			return desktopbridge.TerminalEndpoint{}, desktopbridge.ErrTerminalUnavailable
		}
		epoch, token := m.directEpoch+1, hex.EncodeToString(secret[:])
		if err := m.directControl(rustManagerCommand{Op: "grant", Epoch: epoch, Token: token}); err != nil {
			m.stop()
			return desktopbridge.TerminalEndpoint{}, desktopbridge.ErrTerminalUnavailable
		}
		m.directEpoch, m.directToken = epoch, token
	}
	return desktopbridge.TerminalEndpoint{
		Path: m.directSocket, Address: m.directAddress, Epoch: m.directEpoch, Token: m.directToken,
	}, nil
}

// Worker acknowledgement fences both existing sockets and future handshakes
// for this epoch before Go can detach or publish a replacement controller.
func (m *rustTerminalManager) revoke() error {
	m.directMu.Lock()
	defer m.directMu.Unlock()
	if m.directToken == "" {
		return nil
	}
	if err := m.directControl(rustManagerCommand{Op: "revoke", Epoch: m.directEpoch}); err != nil {
		m.stop()
		return desktopbridge.ErrTerminalUnavailable
	}
	m.directToken = ""
	return nil
}

func (m *rustTerminalManager) directControl(command rustManagerCommand) error {
	return m.request(context.Background(), command, nil, time.Now().Add(rustDirectControlTimeout))
}
