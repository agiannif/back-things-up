// Package cmdrun runs external commands, logging their output and reporting
// failures with the tail of stderr.
package cmdrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
)

const stderrTailLines = 20

// Error is returned when a command exits non-zero.
type Error struct {
	Cmd        string
	Code       int
	StderrTail string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s exited %d: %s", e.Cmd, e.Code, e.StderrTail)
}

// Run runs name with args, writing stdout and stderr to log.
func Run(ctx context.Context, log io.Writer, name string, args ...string) error {
	return RunInput(ctx, log, nil, name, args...)
}

// RunInput is Run with the command reading its stdin from stdin.
func RunInput(ctx context.Context, log io.Writer, stdin io.Reader, name string, args ...string) error {
	locked := &lockedWriter{w: log}
	return run(ctx, stdin, locked, locked, name, args)
}

// Output runs name with args, returning stdout and writing stderr to log.
func Output(ctx context.Context, log io.Writer, name string, args ...string) ([]byte, error) {
	var stdout bytes.Buffer
	err := run(ctx, nil, &stdout, log, name, args)
	return stdout.Bytes(), err
}

func run(ctx context.Context, stdin io.Reader, stdout, log io.Writer, name string, args []string) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = io.MultiWriter(log, &stderr)
	err := cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return &Error{Cmd: name, Code: exitErr.ExitCode(), StderrTail: Tail(stderr.String())}
	}
	return err
}

// Tail returns the last 20 lines of s, without a trailing newline.
func Tail(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > stderrTailLines {
		lines = lines[len(lines)-stderrTailLines:]
	}
	return strings.Join(lines, "\n")
}

// lockedWriter serializes writes because exec copies stdout and stderr from
// separate goroutines.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
