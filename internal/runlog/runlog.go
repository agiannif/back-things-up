// Package runlog manages per-run log files and the lock that prevents overlapping runs.
package runlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

var ErrLocked = errors.New("another run holds the lock")

// Open creates a timestamped log named for prefix (e.g. run or check) in dir and prunes
// all but the newest keep logs with that prefix.
func Open(dir, prefix string, now time.Time, keep int) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	name := prefix + "-" + now.UTC().Format("20060102T150405Z") + ".log"
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := prune(dir, prefix, keep); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// prune relies on the timestamp filenames sorting chronologically.
func prune(dir, prefix string, keep int) error {
	logs, err := filepath.Glob(filepath.Join(dir, prefix+"-*.log"))
	if err != nil {
		return err
	}
	sort.Strings(logs)
	for len(logs) > keep {
		if err := os.Remove(logs[0]); err != nil {
			return err
		}
		logs = logs[1:]
	}
	return nil
}

// Lock takes an exclusive non-blocking flock on path and returns ErrLocked if
// another holder has it. The lock lasts until release is called or the process exits.
func Lock(path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() { f.Close() }, nil
}
