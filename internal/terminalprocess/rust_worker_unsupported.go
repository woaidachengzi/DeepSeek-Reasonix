//go:build !darwin

package terminalprocess

import "errors"

func StartRustWorker(spec Spec, executable string) (Process, error) {
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	return nil, errors.New("Rust terminal worker is unavailable")
}
