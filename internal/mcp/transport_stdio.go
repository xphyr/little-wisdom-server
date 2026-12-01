package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// MaxLineSize bounds one newline-delimited message on a stdio transport.
const MaxLineSize = 4 << 20

// passthroughEnv lists the only parent environment variables a stdio MCP
// server inherits. Everything else (notably provider API keys) is withheld.
var passthroughEnv = []string{"PATH", "HOME", "LANG", "TZ"}

// StdioConfig describes a local MCP server process.
type StdioConfig struct {
	Command string
	Args    []string
	Env     map[string]string // added to the minimal environment
	Dir     string
}

// MinimalEnv builds the child environment: PATH, HOME, LANG and TZ from the
// parent (if set) plus extra, which overrides them.
func MinimalEnv(extra map[string]string) []string {
	vals := map[string]string{}
	var order []string
	for _, k := range passthroughEnv {
		if v, ok := os.LookupEnv(k); ok {
			vals[k] = v
			order = append(order, k)
		}
	}
	for k, v := range extra {
		if _, ok := vals[k]; !ok {
			order = append(order, k)
		}
		vals[k] = v
	}
	env := make([]string, 0, len(order))
	for _, k := range order {
		env = append(env, k+"="+vals[k])
	}
	return env
}

// streamTransport sends and receives newline-delimited JSON over a pair of
// byte streams. It is the core of the stdio transport and is also usable
// over in-memory pipes.
type streamTransport struct {
	w       io.WriteCloser
	wmu     sync.Mutex
	recv    chan []byte
	onClose func() error

	closeOnce sync.Once
	closeErr  error
	stopped   chan struct{}
}

func newStreamTransport(r io.Reader, w io.WriteCloser, onClose func() error, logger *slog.Logger) *streamTransport {
	t := &streamTransport{
		w:       w,
		recv:    make(chan []byte, 16),
		onClose: onClose,
		stopped: make(chan struct{}),
	}
	go t.readLoop(r, logger)
	return t
}

func (t *streamTransport) readLoop(r io.Reader, logger *slog.Logger) {
	defer close(t.recv)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), MaxLineSize)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		msg := append([]byte(nil), line...)
		select {
		case t.recv <- msg:
		case <-t.stopped:
			return
		}
	}
	if err := sc.Err(); err != nil && logger != nil {
		logger.Warn("mcp stdio: read failed", "err", err)
	}
}

func (t *streamTransport) Send(ctx context.Context, msg []byte) error {
	select {
	case <-t.stopped:
		return ErrClosed
	default:
	}
	if bytes.ContainsAny(msg, "\r\n") {
		var buf bytes.Buffer
		if err := json.Compact(&buf, msg); err != nil {
			return err
		}
		msg = buf.Bytes()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	if _, err := t.w.Write(append(msg[:len(msg):len(msg)], '\n')); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

func (t *streamTransport) Recv() <-chan []byte { return t.recv }

func (t *streamTransport) Close() error {
	t.closeOnce.Do(func() {
		close(t.stopped)
		_ = t.w.Close()
		if t.onClose != nil {
			t.closeErr = t.onClose()
		}
	})
	return t.closeErr
}

// StdioTransport runs an MCP server as a child process.
type StdioTransport struct {
	*streamTransport
	cmd *exec.Cmd
}

// NewStdioTransport starts the process. The command is executed directly
// (no shell) with a minimal environment; see MinimalEnv.
func NewStdioTransport(cfg StdioConfig, logger *slog.Logger) (*StdioTransport, error) {
	if cfg.Command == "" {
		return nil, errors.New("mcp stdio: empty command")
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Env = MinimalEnv(cfg.Env)
	cmd.Dir = cfg.Dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("mcp stdio: start %s: %w", cfg.Command, err)
	}
	exited := make(chan struct{})
	go forwardStderr(stderr, logger)
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	kill := func() error {
		select {
		case <-exited:
			return nil
		case <-time.After(500 * time.Millisecond):
		}
		// Kill the whole process group so helpers spawned by the server
		// (e.g. npx -> node) do not linger.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			return errors.New("mcp stdio: process did not exit")
		}
		return nil
	}
	st := newStreamTransport(stdout, stdin, kill, logger)
	return &StdioTransport{streamTransport: st, cmd: cmd}, nil
}

// Pid returns the child process id.
func (t *StdioTransport) Pid() int { return t.cmd.Process.Pid }

func forwardStderr(r io.Reader, logger *slog.Logger) {
	br := bufio.NewReaderSize(r, 4096)
	for {
		line, isPrefix, err := br.ReadLine()
		if len(line) > 0 {
			s := string(line)
			if len(s) > 512 {
				s = s[:512] + "…"
			}
			logger.Debug("mcp server stderr", "line", s)
		}
		// Discard the rest of an overlong line.
		for isPrefix && err == nil {
			_, isPrefix, err = br.ReadLine()
		}
		if err != nil {
			return
		}
	}
}
