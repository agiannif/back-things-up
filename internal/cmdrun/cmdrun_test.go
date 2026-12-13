package cmdrun

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestRunCapturesStderrTail(t *testing.T) {
	var buf bytes.Buffer
	err := Run(context.Background(), &buf, "sh", "-c", "for i in $(seq 1 30); do echo line$i >&2; done; exit 3")
	var cmdErr *Error
	if !errors.As(err, &cmdErr) {
		t.Fatalf("want *Error, got %T: %v", err, err)
	}
	if cmdErr.Code != 3 {
		t.Errorf("Code = %d, want 3", cmdErr.Code)
	}
	if !strings.HasPrefix(cmdErr.StderrTail, "line11\n") || !strings.HasSuffix(cmdErr.StderrTail, "line30") {
		t.Errorf("StderrTail = %q", cmdErr.StderrTail)
	}
	if want := "sh exited 3: " + cmdErr.StderrTail; cmdErr.Error() != want {
		t.Errorf("Error() = %q, want %q", cmdErr.Error(), want)
	}
	if !strings.Contains(buf.String(), "line1\n") {
		t.Errorf("log missing line1: %q", buf.String())
	}
}

func TestRunSuccess(t *testing.T) {
	var buf bytes.Buffer
	if err := Run(context.Background(), &buf, "sh", "-c", "echo hi"); err != nil {
		t.Fatal(err)
	}
	if buf.String() != "hi\n" {
		t.Errorf("log = %q", buf.String())
	}
}

func TestOutputReturnsStdout(t *testing.T) {
	var buf bytes.Buffer
	out, err := Output(context.Background(), &buf, "sh", "-c", "echo out; echo err >&2")
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "out\n" {
		t.Errorf("out = %q", out)
	}
	if buf.String() != "err\n" {
		t.Errorf("log = %q", buf.String())
	}
}

func TestOutputError(t *testing.T) {
	_, err := Output(context.Background(), &bytes.Buffer{}, "sh", "-c", "echo bad >&2; exit 2")
	var cmdErr *Error
	if !errors.As(err, &cmdErr) || cmdErr.Code != 2 || cmdErr.StderrTail != "bad" {
		t.Fatalf("err = %#v", err)
	}
}

func TestRunMissingBinary(t *testing.T) {
	err := Run(context.Background(), &bytes.Buffer{}, "no-such-binary-xyz")
	if err == nil {
		t.Fatal("want error")
	}
}

func TestRunInputFeedsStdin(t *testing.T) {
	var buf bytes.Buffer
	if err := RunInput(context.Background(), &buf, strings.NewReader("fed\n"), "sh", "-c", "cat; echo err >&2"); err != nil {
		t.Fatal(err)
	}
	// stdout and stderr reach the log through separate pipes, so their
	// relative order is not deterministic; only their presence is.
	if got := buf.String(); got != "fed\nerr\n" && got != "err\nfed\n" {
		t.Errorf("log = %q, want the echoed stdin and the stderr line", got)
	}
}
