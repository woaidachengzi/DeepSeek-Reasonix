//go:build !windows

package main

import "os"

func rustManagerInputPipe() (*os.File, *os.File, error) { return os.Pipe() }
