package status

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestReadMissingIsEmpty(t *testing.T) {
	s, err := Read(filepath.Join(t.TempDir(), "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s, Status{}) {
		t.Fatalf("got %+v, want zero Status", s)
	}
}

func TestReadCorruptIsErrCorrupt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Read(path)
	if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), path) {
		t.Errorf("Read error = %v, want ErrCorrupt naming %s", err, path)
	}
}

func TestReadFailureIsNotErrCorrupt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := Read(path)
	if err == nil || errors.Is(err, ErrCorrupt) {
		t.Errorf("Read of a directory error = %v, want a read error that is not ErrCorrupt", err)
	}
}

func sampleStatus() Status {
	start := time.Date(2026, 12, 13, 4, 0, 12, 0, time.UTC)
	return Status{
		LastRun: &Run{
			Started:    start,
			Finished:   start.Add(42 * time.Second),
			OK:         true,
			SnapshotID: "a1b2c3d4e5f6",
			BytesAdded: 1258291,
		},
	}
}

func TestWriteReadRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	want := sampleStatus()
	want.LastCheck = &Check{Finished: want.LastRun.Finished, OK: false, Error: "boom"}
	if err := Write(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestWriteIsAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "status.json")
	for range 2 {
		if err := Write(path, sampleStatus()); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "status.json" {
		t.Fatalf("dir entries = %v, want only status.json", entries)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Fatalf("mode = %v, want 0644", info.Mode().Perm())
	}
}

func TestSummaryNoRuns(t *testing.T) {
	if got := (Status{}).Summary(0); got != "no runs yet" {
		t.Fatalf("got %q", got)
	}
}

func TestSummaryOK(t *testing.T) {
	got := sampleStatus().Summary(9)
	for _, want := range []string{
		"last run: ok",
		"2026-12-13T04:00:54Z",
		"took 42s",
		"snapshot a1b2c3d4",
		"added 1.2 MiB",
		"snapshots: 9",
		"last check: never",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "a1b2c3d4e") {
		t.Errorf("snapshot id not shortened:\n%s", got)
	}
}

func TestSummaryFailed(t *testing.T) {
	s := sampleStatus()
	s.LastRun.OK = false
	s.LastRun.Error = "rsync exploded"
	s.LastCheck = &Check{Finished: s.LastRun.Finished, OK: true}
	got := s.Summary(3)
	for _, want := range []string{"last run: FAILED", "rsync exploded", "last check: ok 2026-12-13T04:00:54Z"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary missing %q:\n%s", want, got)
		}
	}
}

func TestSummaryFailedCheck(t *testing.T) {
	s := sampleStatus()
	s.LastCheck = &Check{Finished: s.LastRun.Finished, OK: false, Error: "bad pack"}
	got := s.Summary(1)
	if !strings.Contains(got, "last check: FAILED 2026-12-13T04:00:54Z") || !strings.Contains(got, "bad pack") {
		t.Errorf("unexpected summary:\n%s", got)
	}
}
