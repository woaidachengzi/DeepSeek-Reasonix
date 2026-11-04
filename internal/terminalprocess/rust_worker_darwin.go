//go:build darwin

package terminalprocess

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	rustWorkerCommandLimit  = 1 << 20
	rustWorkerReplyLimit    = 4 << 10
	rustWorkerStartTimeout  = 3 * time.Second
	rustWorkerResizeTimeout = time.Second
	// The terminal manager gives its Process two seconds to close and reap.
	rustWorkerGracefulClose = 1500 * time.Millisecond
	rustWorkerCloseTimeout  = 1800 * time.Millisecond
)

var (
	errRustWorkerUnavailable = errors.New("Rust terminal worker is unavailable")
	errRustWorkerShellExit   = errors.New("terminal process exited unsuccessfully")
)

type rustWorkerStart struct {
	Op      string   `json:"op"`
	Path    string   `json:"path"`
	Args    []string `json:"args"`
	Dir     string   `json:"dir"`
	Env     []string `json:"env"`
	Columns int      `json:"columns"`
	Rows    int      `json:"rows"`
}

type rustWorkerResize struct {
	Op      string `json:"op"`
	ID      uint64 `json:"id"`
	Columns int    `json:"columns"`
	Rows    int    `json:"rows"`
}

type rustWorkerReply struct {
	Kind string  `json:"kind"`
	OK   *bool   `json:"ok"`
	PID  *int    `json:"pid"`
	ID   *uint64 `json:"id"`
	Code *int    `json:"code"`
}

type rustWorkerProcess struct {
	cmd     *exec.Cmd
	input   *os.File
	output  *os.File
	control *os.File
	reply   *os.File

	ready       chan bool
	resizeGate  chan struct{}
	resizeReply chan bool
	resizeID    uint64 // protected by resizeGate
	pending     atomic.Uint64

	stopping  chan struct{}
	stopOnce  sync.Once
	stopTimer *time.Timer // initialized by stopOnce
	closeOnce sync.Once
	closeErr  error

	done        chan struct{}
	waitCode    int
	waitErr     error
	shutdownErr error
}

// StartRustWorker launches the exact helper selected by the trusted desktop
// host. The Go terminal manager still owns admission, lifetime and output
// publication. Only the native PTY process operations go to this worker.
func StartRustWorker(spec Spec, executable string) (Process, error) {
	if err := validateSpec(spec); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(executable) || strings.ContainsRune(executable, 0) {
		return nil, errRustWorkerUnavailable
	}
	// JSON strings must preserve the exact shell, directory and environment.
	// encoding/json would silently replace invalid Unix path/argument bytes.
	if !utf8.ValidString(spec.Path) || !utf8.ValidString(spec.Dir) {
		return nil, ErrInvalidSpec
	}
	for _, fields := range [][]string{spec.Args, spec.Env} {
		for _, field := range fields {
			if !utf8.ValidString(field) {
				return nil, ErrInvalidSpec
			}
		}
	}
	info, err := os.Lstat(executable)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return nil, errRustWorkerUnavailable
	}
	// The Go PTY uses os/exec, which gives the last duplicate key priority.
	// Normalize identically before the worker passes its explicit env to execve.
	childEnv := (&exec.Cmd{Env: append([]string{}, spec.Env...)}).Environ()
	start, err := encodeRustWorkerLine(rustWorkerStart{
		Op: "start", Path: spec.Path, Args: append([]string{}, spec.Args...), Dir: spec.Dir,
		Env: childEnv, Columns: spec.Columns, Rows: spec.Rows,
	})
	if err != nil {
		return nil, err
	}

	// Explicit pipes keep the parent's stdout read end independent of
	// exec.Cmd.Wait, which would close a Cmd.StdoutPipe and lose unread bytes.
	var opened []*os.File
	defer func() { closeRustWorkerFiles(opened...) }()
	pipe := func() (read, write *os.File, err error) {
		read, write, err = os.Pipe()
		if err == nil {
			opened = append(opened, read, write)
		}
		return
	}
	inputRead, inputWrite, err := pipe()
	if err != nil {
		return nil, errRustWorkerUnavailable
	}
	outputRead, outputWrite, err := pipe()
	if err != nil {
		return nil, errRustWorkerUnavailable
	}
	controlRead, controlWrite, err := pipe()
	if err != nil {
		return nil, errRustWorkerUnavailable
	}
	replyRead, replyWrite, err := pipe()
	if err != nil {
		return nil, errRustWorkerUnavailable
	}

	cmd := exec.Command(executable)
	cmd.Env = []string{}
	cmd.Stdin, cmd.Stdout = inputRead, outputWrite
	cmd.ExtraFiles = []*os.File{controlRead, replyWrite}
	if err := cmd.Start(); err != nil {
		return nil, errRustWorkerUnavailable
	}
	closeRustWorkerFiles(inputRead, outputWrite, controlRead, replyWrite)
	opened = nil
	p := &rustWorkerProcess{
		cmd: cmd, input: inputWrite, output: outputRead, control: controlWrite, reply: replyRead,
		ready: make(chan bool, 1), resizeGate: make(chan struct{}, 1), resizeReply: make(chan bool, 1),
		stopping: make(chan struct{}), done: make(chan struct{}),
	}
	go p.monitor()

	deadline := time.Now().Add(rustWorkerStartTimeout)
	if err := p.writeControl(start, deadline); err == nil {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		select {
		case ready := <-p.ready:
			if ready {
				return p, nil
			}
		case <-timer.C:
		}
	}
	_ = p.Close()
	return nil, errRustWorkerUnavailable
}

func closeRustWorkerFiles(files ...*os.File) {
	for _, file := range files {
		_ = file.Close()
	}
}

func encodeRustWorkerLine(value any) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil || len(data) >= rustWorkerCommandLimit {
		return nil, ErrInvalidSpec
	}
	return append(data, '\n'), nil
}

func readRustWorkerReply(reader *bufio.Reader) (rustWorkerReply, error) {
	line, err := reader.ReadSlice('\n')
	if err != nil {
		return rustWorkerReply{}, errRustWorkerUnavailable
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	var reply rustWorkerReply
	if decoder.Decode(&reply) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return rustWorkerReply{}, errRustWorkerUnavailable
	}
	return reply, nil
}

func (p *rustWorkerProcess) writeControl(command []byte, deadline time.Time) error {
	if err := p.control.SetWriteDeadline(deadline); err != nil {
		return errRustWorkerUnavailable
	}
	if n, err := p.control.Write(command); err != nil || n != len(command) {
		return errRustWorkerUnavailable
	}
	return nil
}

func (p *rustWorkerProcess) readReplies() (int, error) {
	reader := bufio.NewReaderSize(p.reply, rustWorkerReplyLimit)
	reply, err := readRustWorkerReply(reader)
	ready := err == nil && reply.Kind == "ready" && reply.OK != nil && *reply.OK &&
		reply.ID == nil && reply.Code == nil && (reply.PID == nil || *reply.PID > 1)
	p.ready <- ready
	if !ready {
		return -1, errRustWorkerUnavailable
	}
	for {
		reply, err = readRustWorkerReply(reader)
		if err != nil {
			return -1, err
		}
		switch reply.Kind {
		case "resize":
			if reply.ID == nil || *reply.ID == 0 || reply.OK == nil || reply.Code != nil ||
				reply.PID != nil || !p.pending.CompareAndSwap(*reply.ID, 0) {
				return -1, errRustWorkerUnavailable
			}
			select {
			case p.resizeReply <- *reply.OK:
			default:
				return -1, errRustWorkerUnavailable
			}
		case "exit":
			if reply.Code == nil || *reply.Code < -1 || *reply.Code > 255 ||
				reply.OK != nil || reply.PID != nil || reply.ID != nil {
				return -1, errRustWorkerUnavailable
			}
			return *reply.Code, nil
		default:
			return -1, errRustWorkerUnavailable
		}
	}
}

func (p *rustWorkerProcess) monitor() {
	code, protocolErr := p.readReplies()
	p.requestStop()
	// There is exactly one waiter on the worker. Read retains the independent
	// stdout descriptor so the final PTY bytes stay available after Wait.
	workerErr := p.cmd.Wait()
	_ = p.reply.Close()
	p.stopTimer.Stop()
	if protocolErr != nil || workerErr != nil {
		p.waitCode, p.waitErr, p.shutdownErr = -1, errRustWorkerUnavailable, errRustWorkerUnavailable
	} else {
		p.waitCode = code
		if code != 0 {
			p.waitErr = errRustWorkerShellExit
		}
	}
	close(p.done)
}

func (p *rustWorkerProcess) requestStop() {
	p.stopOnce.Do(func() {
		close(p.stopping)
		// FD 3 EOF is the worker's kill-and-reap request. Raw input must
		// never supply lifecycle commands or be replayed after this point.
		closeRustWorkerFiles(p.control, p.input)
		p.stopTimer = time.AfterFunc(rustWorkerGracefulClose, func() {
			select {
			case <-p.done:
				return
			default:
			}
			// The only safe emergency signal targets our exact exec child.
			// A SIGKILLed worker cannot run its own shell cleanup. Go must
			// report the failure without signaling a stale shell PID/PGID.
			_ = p.cmd.Process.Kill()
			_ = p.reply.Close()
		})
	})
}

func (p *rustWorkerProcess) Read(data []byte) (int, error) {
	n, err := p.output.Read(data)
	if err != nil && err != io.EOF {
		err = errRustWorkerUnavailable
	}
	return n, err
}

func (p *rustWorkerProcess) Write(data []byte) (int, error) {
	select {
	case <-p.stopping:
		return 0, errRustWorkerUnavailable
	default:
	}
	n, err := p.input.Write(data)
	if err != nil {
		p.requestStop()
		err = errRustWorkerUnavailable
	}
	return n, err
}

func (p *rustWorkerProcess) Resize(columns, rows int) error {
	if !validSize(columns, rows) {
		return ErrInvalidSpec
	}
	deadline := time.Now().Add(rustWorkerResizeTimeout)
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case p.resizeGate <- struct{}{}:
	case <-p.stopping:
		return errRustWorkerUnavailable
	case <-timer.C:
		return errRustWorkerUnavailable
	}
	defer func() { <-p.resizeGate }()
	select {
	case <-p.stopping:
		return errRustWorkerUnavailable
	default:
	}
	p.resizeID++
	if p.resizeID == 0 {
		p.requestStop()
		return errRustWorkerUnavailable
	}
	command, err := encodeRustWorkerLine(rustWorkerResize{"resize", p.resizeID, columns, rows})
	if err != nil {
		return err
	}
	p.pending.Store(p.resizeID)
	if err := p.writeControl(command, deadline); err != nil {
		p.requestStop()
		return err
	}
	select {
	case ok := <-p.resizeReply:
		if ok {
			return nil
		}
		return errRustWorkerUnavailable
	case <-p.stopping:
		return errRustWorkerUnavailable
	case <-timer.C:
		// The outcome of the sent mutation is unknown. Stop the worker,
		// so a late reply can never be reused by another resize request.
		p.requestStop()
		return errRustWorkerUnavailable
	}
}

func (p *rustWorkerProcess) Wait() (int, error) {
	<-p.done
	return p.waitCode, p.waitErr
}

func (p *rustWorkerProcess) Close() error {
	p.closeOnce.Do(func() {
		p.requestStop()
		timer := time.NewTimer(rustWorkerCloseTimeout)
		defer timer.Stop()
		select {
		case <-p.done:
			p.closeErr = p.shutdownErr
		case <-timer.C:
			p.closeErr = errRustWorkerUnavailable
		}
		_ = p.output.Close()
	})
	return p.closeErr
}
