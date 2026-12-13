// Package status persists the outcome of the last backup run and integrity check.
package status

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Run struct {
	Started    time.Time `json:"started"`
	Finished   time.Time `json:"finished"`
	OK         bool      `json:"ok"`
	Error      string    `json:"error"`
	SnapshotID string    `json:"snapshot_id"`
	BytesAdded int64     `json:"bytes_added"`
}

type Check struct {
	Finished time.Time `json:"finished"`
	OK       bool      `json:"ok"`
	Error    string    `json:"error"`
}

type Status struct {
	LastRun   *Run   `json:"last_run,omitempty"`
	LastCheck *Check `json:"last_check,omitempty"`
}

// ErrCorrupt is wrapped by Read's error when the status file holds invalid JSON.
var ErrCorrupt = errors.New("corrupt status file")

// Read loads the status file; a missing file yields an empty Status.
func Read(path string) (Status, error) {
	var s Status
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return Status{}, fmt.Errorf("%w %s: %w", ErrCorrupt, path, err)
	}
	return s, nil
}

// Write replaces the status file atomically so readers never see a partial file.
func Write(path string, s Status) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".status-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Summary renders a short human-readable report.
func (s Status) Summary(snapshotCount int) string {
	if s.LastRun == nil {
		return "no runs yet"
	}
	r := s.LastRun
	var b strings.Builder
	result := "ok"
	if !r.OK {
		result = "FAILED"
	}
	fmt.Fprintf(&b, "last run: %s %s (took %s)\n", result, r.Finished.UTC().Format(time.RFC3339), r.Finished.Sub(r.Started).Round(time.Second))
	if r.SnapshotID != "" {
		fmt.Fprintf(&b, "snapshot %s\n", shortID(r.SnapshotID))
	}
	fmt.Fprintf(&b, "added %s\n", humanSize(r.BytesAdded))
	if r.Error != "" {
		fmt.Fprintf(&b, "error: %s\n", r.Error)
	}
	fmt.Fprintf(&b, "snapshots: %d\n", snapshotCount)
	b.WriteString("last check: ")
	if c := s.LastCheck; c == nil {
		b.WriteString("never")
	} else {
		result := "ok"
		if !c.OK {
			result = "FAILED"
		}
		fmt.Fprintf(&b, "%s %s", result, c.Finished.UTC().Format(time.RFC3339))
		if c.Error != "" {
			fmt.Fprintf(&b, " (%s)", c.Error)
		}
	}
	return b.String()
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func humanSize(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB"}
	size := float64(n)
	i := 0
	for size >= 1024 && i < len(units)-1 {
		size /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", size, units[i])
}
