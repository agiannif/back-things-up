package safefile

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// secret writes a file that a planted symlink points at, and returns its path.
func secret(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func symlinkTo(t *testing.T, target string) string {
	t.Helper()
	link := filepath.Join(t.TempDir(), "planted")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}

func assertUnchanged(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "hunter2\n" {
		t.Errorf("%s = %q, want it untouched", path, data)
	}
}

func TestReadAllRegular(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadAll(path, 4)
	if err != nil || string(got) != "data" {
		t.Errorf("ReadAll = %q, %v, want data", got, err)
	}
}

func TestReadAllRefusesSymlink(t *testing.T) {
	link := symlinkTo(t, secret(t))
	got, err := ReadAll(link, 1<<20)
	if err == nil || err.Error() != link+" is a symlink; refusing to follow it" {
		t.Errorf("ReadAll = %q, %v, want the symlink refused", got, err)
	}
}

func TestReadAllRefusesTooLarge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ReadAll(path, 4)
	if err == nil || err.Error() != path+" is larger than 4 bytes" {
		t.Errorf("ReadAll err = %v, want too large", err)
	}
}

func TestReadAllRefusesNonRegular(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	// A FIFO with no writer would block a plain open forever.
	for _, path := range []string{dir, fifo} {
		_, err := ReadAll(path, 1<<20)
		if err == nil || err.Error() != path+" is not a regular file" {
			t.Errorf("ReadAll(%s) err = %v, want not a regular file", path, err)
		}
	}
}

func TestReadTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	for max, want := range map[int64]string{4: "6789", 10: "0123456789", 20: "0123456789"} {
		got, err := ReadTail(path, max)
		if err != nil || string(got) != want {
			t.Errorf("ReadTail(%d) = %q, %v, want %q", max, got, err, want)
		}
	}
}

func TestReadTailRefusesSymlink(t *testing.T) {
	link := symlinkTo(t, secret(t))
	got, err := ReadTail(link, 1<<20)
	if err == nil || !strings.Contains(err.Error(), "is a symlink") {
		t.Errorf("ReadTail = %q, %v, want the symlink refused", got, err)
	}
}

func TestReplaceSymlinkLeavesTarget(t *testing.T) {
	target := secret(t)
	link := symlinkTo(t, target)
	if err := Replace(link, []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertUnchanged(t, target)
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Errorf("%s mode %s, want a regular file", link, info.Mode())
	}
	if data, _ := os.ReadFile(link); string(data) != "new\n" {
		t.Errorf("%s = %q, want the new content", link, data)
	}
}

func TestReplaceFileAndDir(t *testing.T) {
	dir := t.TempDir()
	file, sub := filepath.Join(dir, "file"), filepath.Join(dir, "sub")
	if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sub, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, sub, filepath.Join(dir, "absent")} {
		if err := Replace(path, []byte("new"), 0o644); err != nil {
			t.Fatalf("Replace(%s): %v", path, err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "new" {
			t.Errorf("%s = %q, %v, want new", path, data, err)
		}
	}
}
