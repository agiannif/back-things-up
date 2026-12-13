package backup

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agiannif/bunhost-backup/internal/config"
)

func TestRunStepsStopsAtFailure(t *testing.T) {
	var ran []string
	step := func(name string, err error) Step {
		return Step{Name: name, Do: func(context.Context) error {
			ran = append(ran, name)
			return err
		}}
	}
	err := RunSteps(context.Background(), []Step{step("a", nil), step("b", errors.New("boom")), step("c", nil)})
	if err == nil || err.Error() != "b: boom" {
		t.Fatalf("RunSteps error = %v, want b: boom", err)
	}
	if got := strings.Join(ran, ","); got != "a,b" {
		t.Errorf("ran %s, want a,b and c skipped", got)
	}
}

func TestRunStepsAllOK(t *testing.T) {
	var ran []string
	var steps []Step
	for _, name := range []string{"a", "b", "c"} {
		steps = append(steps, Step{Name: name, Do: func(context.Context) error {
			ran = append(ran, name)
			return nil
		}})
	}
	if err := RunSteps(context.Background(), steps); err != nil {
		t.Fatalf("RunSteps = %v, want nil", err)
	}
	if got := strings.Join(ran, ","); got != "a,b,c" {
		t.Errorf("ran %s, want a,b,c", got)
	}
}

// testConfig returns a config with a temp state dir, a password file, the workstation's
// restic, and a source host whose key and known_hosts do not exist, so ssh fails fast.
func testConfig(t *testing.T) config.Config {
	t.Helper()
	bin, err := exec.LookPath("restic")
	if err != nil {
		t.Fatal("restic not on PATH: brew install restic")
	}
	state := t.TempDir()
	password := filepath.Join(t.TempDir(), "restic-password")
	if err := os.WriteFile(password, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := t.TempDir()
	return config.Config{
		Source: config.Source{
			Host:           "127.0.0.1",
			User:           "bunhost-backup",
			KeyFile:        filepath.Join(keys, "missing_key"),
			KnownHostsFile: filepath.Join(keys, "known_hosts"),
		},
		Repository: config.Repository{Location: filepath.Join(state, "repo"), PasswordFile: password},
		Retention:  config.Retention{Daily: 7},
		StateDir:   state,
		ResticPath: bin,
	}
}

func TestRunFailsWithoutForgetOnPrepareError(t *testing.T) {
	cfg := testConfig(t)
	if err := MakeStateDirs(cfg.StateDir); err != nil {
		t.Fatal(err)
	}
	started := time.Date(2026, 12, 13, 4, 0, 0, 0, time.UTC)
	clock := started
	now := func() time.Time {
		clock = clock.Add(time.Second)
		return clock
	}
	var log strings.Builder

	r := Run(context.Background(), cfg, &log, now)
	if r.OK {
		t.Fatal("run OK against an unreachable bunhost")
	}
	if !strings.HasPrefix(r.Error, "prepare: ") {
		t.Errorf("Error = %q, want it to start with prepare:", r.Error)
	}
	if !r.Finished.After(r.Started) || !r.Started.After(started) {
		t.Errorf("started %s finished %s, want both from now in order", r.Started, r.Finished)
	}
	for _, want := range []string{"== init repo\n", "== prepare\n", "run FAILED: prepare: "} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, log.String())
		}
	}
	for _, skipped := range []string{"== pull", "== forget"} {
		if strings.Contains(log.String(), skipped) {
			t.Errorf("log has %q after prepare failed:\n%s", skipped, log.String())
		}
	}
	snaps, err := Snapshots(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Snapshots: %v (want the repo initialized)", err)
	}
	if len(snaps) != 0 {
		t.Errorf("repo has %d snapshots, want 0", len(snaps))
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "repo", "config")); err != nil {
		t.Errorf("repo not initialized: %v", err)
	}
}

func TestRunFailsInitWithoutPassword(t *testing.T) {
	cfg := testConfig(t)
	cfg.Repository.PasswordFile = filepath.Join(t.TempDir(), "absent")

	r := Run(context.Background(), cfg, io.Discard, time.Now)
	want := "init repo: password file " + cfg.Repository.PasswordFile + " is missing"
	if r.OK || !strings.HasPrefix(r.Error, want) {
		t.Errorf("run = ok %v error %q, want it to start with %q", r.OK, r.Error, want)
	}
}

func TestSnapshotsOfAbsentRepoIsEmpty(t *testing.T) {
	cfg := testConfig(t)
	snaps, err := Snapshots(context.Background(), cfg)
	if err != nil || len(snaps) != 0 {
		t.Errorf("Snapshots = %v, %v; want none and no error", snaps, err)
	}
}

func TestCheckRecordsResult(t *testing.T) {
	cfg := testConfig(t)
	var log strings.Builder

	c := Check(context.Background(), cfg, &log)
	if c.OK || c.Error == "" || c.Finished.IsZero() {
		t.Errorf("check of an absent repo = %+v, want a failure with an error and a time", c)
	}

	if err := MakeStateDirs(cfg.StateDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Repo(cfg, io.Discard).InitIfAbsent(context.Background()); err != nil {
		t.Fatal(err)
	}
	c = Check(context.Background(), cfg, &log)
	if !c.OK || c.Error != "" {
		t.Errorf("check of a fresh repo = %+v, want ok\nlog:\n%s", c, log.String())
	}
}

func TestMakeStateDirs(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := MakeStateDirs(state); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"", "mirror", "pull", "cache", "logs", "restore"} {
		info, err := os.Stat(filepath.Join(state, dir))
		if err != nil {
			t.Errorf("%s/%s: %v", state, dir, err)
			continue
		}
		if mode := info.Mode(); !mode.IsDir() || mode.Perm() != 0o700 {
			t.Errorf("%s/%s mode %s, want a 0700 dir", state, dir, mode)
		}
	}
}
