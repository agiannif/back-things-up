package runlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenPrunesOldLogs(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 32; i++ {
		name := fmt.Sprintf("run-202611%02dT040000Z.log", i)
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 13, 4, 0, 12, 0, time.UTC)
	f, err := Open(dir, "run", now, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	if filepath.Base(f.Name()) != "run-20261213T040012Z.log" {
		t.Fatalf("name = %s", f.Name())
	}
	logs, err := filepath.Glob(filepath.Join(dir, "run-*.log"))
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 30 {
		t.Fatalf("%d logs remain, want 30", len(logs))
	}
	for _, gone := range []string{"run-20261101T040000Z.log", "run-20261102T040000Z.log", "run-20261103T040000Z.log"} {
		if _, err := os.Stat(filepath.Join(dir, gone)); err == nil {
			t.Errorf("%s should be pruned", gone)
		}
	}
}

func TestOpenSeparatesPrefixes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "check-20261101T040000Z.log"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 4, 0, 12, 0, time.UTC)
	run, err := Open(dir, "run", now, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	check, err := Open(dir, "check", now, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()

	if run.Name() == check.Name() || filepath.Base(check.Name()) != "check-20261213T040012Z.log" {
		t.Errorf("run log %s, check log %s, want separate files", run.Name(), check.Name())
	}
	logs, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 2 {
		t.Errorf("logs = %q, want the newest run and check log kept", logs)
	}
}

func TestOpenCreatesDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	f, err := Open(dir, "run", time.Now(), 5)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v, want 0700", info.Mode().Perm())
	}
}

func TestLockExcludes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.lock")
	release, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second Lock err = %v, want ErrLocked", err)
	}
	release()
	release2, err := Lock(path)
	if err != nil {
		t.Fatalf("Lock after release: %v", err)
	}
	release2()
}
