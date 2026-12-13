package restic

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/agiannif/bunhost-backup/internal/config"
)

func writePassword(t *testing.T, password string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(path, []byte(password), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func newRepo(t *testing.T) Repo {
	t.Helper()
	bin, err := exec.LookPath("restic")
	if err != nil {
		t.Fatal("restic not on PATH: brew install restic")
	}
	dir := t.TempDir()
	return Repo{
		Bin:          bin,
		Location:     filepath.Join(dir, "repo"),
		PasswordFile: writePassword(t, "secret"),
		CacheDir:     filepath.Join(dir, "cache"),
		Log:          io.Discard,
	}
}

func initRepo(t *testing.T) Repo {
	t.Helper()
	r := newRepo(t)
	if _, err := r.InitIfAbsent(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

// sourceDir returns a directory holding one file with the given content.
func sourceDir(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "data.txt"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestInitIfAbsent(t *testing.T) {
	r := newRepo(t)
	for i, want := range []bool{true, false} {
		created, err := r.InitIfAbsent(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if created != want {
			t.Errorf("call %d: created = %v, want %v", i+1, created, want)
		}
	}
}

func TestInitIfAbsentLogsNoMissingRepoError(t *testing.T) {
	r := newRepo(t)
	var log strings.Builder
	r.Log = &log
	if _, err := r.InitIfAbsent(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "Fatal") || !strings.Contains(log.String(), "created restic repository") {
		t.Errorf("log = %q, want only init's output", log.String())
	}
}

func TestInitIfAbsentWrongPassword(t *testing.T) {
	r := initRepo(t)
	r.PasswordFile = writePassword(t, "other")
	var log strings.Builder
	r.Log = &log
	created, err := r.InitIfAbsent(context.Background())
	if err == nil {
		t.Fatal("want error for wrong password")
	}
	if created {
		t.Error("created = true, want false")
	}
	if !strings.Contains(log.String(), "wrong password") {
		t.Errorf("log = %q, want restic's wrong password error", log.String())
	}
}

func TestBackupSummary(t *testing.T) {
	r := initRepo(t)
	dir := sourceDir(t, string(make([]byte, 1024)))
	first, err := r.Backup(context.Background(), dir, "bunhost")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(first.SnapshotID) {
		t.Errorf("SnapshotID = %q", first.SnapshotID)
	}
	if first.DataAdded <= 0 {
		t.Errorf("DataAdded = %d, want > 0", first.DataAdded)
	}
	second, err := r.Backup(context.Background(), dir, "bunhost")
	if err != nil {
		t.Fatal(err)
	}
	// restic still writes a small tree blob for an unchanged source, so the
	// second backup adds far less than the first rather than exactly zero.
	if second.DataAdded >= first.DataAdded {
		t.Errorf("unchanged DataAdded = %d, want less than first backup's %d", second.DataAdded, first.DataAdded)
	}
}

func TestBackupLogsSummaryNotProgress(t *testing.T) {
	r := initRepo(t)
	var log safeBuffer
	r.Log = &log
	if _, err := r.Backup(context.Background(), sourceDir(t, "x"), "bunhost"); err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`message_type`).MatchString(log.String()) {
		t.Errorf("log contains restic JSON: %q", log.String())
	}
	if !regexp.MustCompile(`snapshot [0-9a-f]{8} saved`).MatchString(log.String()) {
		t.Errorf("log missing summary line: %q", log.String())
	}
}

func TestSnapshotsListsHost(t *testing.T) {
	r := initRepo(t)
	dir := sourceDir(t, "a")
	for range 2 {
		if _, err := r.Backup(context.Background(), dir, "bunhost"); err != nil {
			t.Fatal(err)
		}
	}
	snaps, err := r.Snapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 {
		t.Fatalf("got %d snapshots, want 2", len(snaps))
	}
	for _, s := range snaps {
		if s.Hostname != "bunhost" {
			t.Errorf("Hostname = %q", s.Hostname)
		}
		if len(s.ID) != 64 || s.ShortID == "" || s.Time.IsZero() {
			t.Errorf("incomplete snapshot: %+v", s)
		}
	}
}

func TestForgetArgs(t *testing.T) {
	tests := []struct {
		name string
		ret  config.Retention
		want []string
	}{
		{"defaults", config.Retention{Daily: 7, Weekly: 4, Monthly: 12, Yearly: 5},
			[]string{"--keep-daily", "7", "--keep-weekly", "4", "--keep-monthly", "12", "--keep-yearly", "5"}},
		{"daily only", config.Retention{Daily: 3}, []string{"--keep-daily", "3"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ForgetArgs(tt.ret); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestForgetKeepsPolicy(t *testing.T) {
	r := initRepo(t)
	dir := t.TempDir()
	for _, content := range []string{"one", "two", "three"} {
		if err := os.WriteFile(filepath.Join(dir, "data.txt"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Backup(context.Background(), dir, "bunhost"); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Forget(context.Background(), config.Retention{Daily: 1}); err != nil {
		t.Fatal(err)
	}
	snaps, err := r.Snapshots(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 {
		t.Errorf("got %d snapshots, want 1", len(snaps))
	}
}

func TestRestoreRoundTrip(t *testing.T) {
	r := initRepo(t)
	dir := sourceDir(t, "round trip")
	sum, err := r.Backup(context.Background(), dir, "bunhost")
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := r.Restore(context.Background(), sum.SnapshotID, target); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(target, dir, "data.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "round trip" {
		t.Errorf("restored %q", got)
	}
}

func TestCheck(t *testing.T) {
	r := initRepo(t)
	if _, err := r.Backup(context.Background(), sourceDir(t, "a"), "bunhost"); err != nil {
		t.Fatal(err)
	}
	if err := r.Check(context.Background(), "10%"); err != nil {
		t.Fatal(err)
	}
}
