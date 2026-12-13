package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agiannif/bunhost-backup/internal/runlog"
	"github.com/agiannif/bunhost-backup/internal/status"
)

func runCapture(args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestHelpListsSubcommands(t *testing.T) {
	code, stdout, _ := runCapture("--help")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	for _, name := range []string{"run", "check", "status", "snapshots", "restore"} {
		if !strings.Contains(stdout, name) {
			t.Errorf("help output missing %q:\n%s", name, stdout)
		}
	}
}

func TestUnknownSubcommand(t *testing.T) {
	code, _, stderr := runCapture("bogus")
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, `unknown command "bogus"`) {
		t.Errorf("stderr missing unknown command message:\n%s", stderr)
	}
}

func TestNoArgs(t *testing.T) {
	code, _, stderr := runCapture()
	if code != 2 {
		t.Fatalf("exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr, "usage:") {
		t.Errorf("stderr missing usage:\n%s", stderr)
	}
}

func TestHelpMarksPullAsUnitOnly(t *testing.T) {
	_, stdout, _ := runCapture("--help")
	if !strings.Contains(stdout, "pull") || !strings.Contains(stdout, "used by bunhost-backup-pull.service") {
		t.Errorf("help output lacks pull marked as used by the unit:\n%s", stdout)
	}
}

func TestPullFailsWithoutConfig(t *testing.T) {
	missing := t.TempDir() + "/config.toml"
	t.Setenv("BUNHOST_BACKUP_CONFIG", missing)
	code, _, stderr := runCapture("pull")
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if !strings.Contains(stderr, missing) {
		t.Errorf("stderr = %q, want it to name %s", stderr, missing)
	}
}

// writeConfig writes a config whose state dir and repository are fresh temp dirs and
// whose bunhost cannot be reached, and points BUNHOST_BACKUP_CONFIG at it.
func writeConfig(t *testing.T) (stateDir string) {
	t.Helper()
	bin, err := exec.LookPath("restic")
	if err != nil {
		t.Fatal("restic not on PATH: brew install restic")
	}
	return writeConfigWithRestic(t, bin)
}

// writeConfigWithRestic is writeConfig with restic_path set to bin.
func writeConfigWithRestic(t *testing.T, bin string) (stateDir string) {
	t.Helper()
	dir := t.TempDir()
	stateDir = filepath.Join(dir, "state")
	password := filepath.Join(dir, "restic-password")
	if err := os.WriteFile(password, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`state_dir = %q
restic_path = %q

[source]
host = "127.0.0.1"
key_file = %q
known_hosts_file = %q

[repository]
password_file = %q
`, stateDir, bin, filepath.Join(dir, "missing_key"), filepath.Join(dir, "known_hosts"), password)
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BUNHOST_BACKUP_CONFIG", path)
	return stateDir
}

func TestStatusBeforeAnyRun(t *testing.T) {
	writeConfig(t)
	code, stdout, stderr := runCapture("status")
	if code != 0 || stdout != "no runs yet\n" || stderr != "" {
		t.Errorf("status = exit %d stdout %q stderr %q, want exit 0 and no runs yet", code, stdout, stderr)
	}
}

func TestSnapshotsOfAbsentRepo(t *testing.T) {
	writeConfig(t)
	code, stdout, stderr := runCapture("snapshots")
	if code != 0 || stdout != "" || stderr != "" {
		t.Errorf("snapshots = exit %d stdout %q stderr %q, want exit 0 and no output", code, stdout, stderr)
	}
}

func TestRunRefusesWhileLocked(t *testing.T) {
	state := writeConfig(t)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	release, err := runlog.Lock(filepath.Join(state, "run.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	for _, cmd := range []string{"run", "check"} {
		code, stdout, stderr := runCapture(cmd)
		if code != 1 || stdout != "" || stderr != "another run is in progress\n" {
			t.Errorf("%s = exit %d stdout %q stderr %q, want exit 1 and the lock message", cmd, code, stdout, stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "status.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("status.json touched while locked: %v", err)
	}
}

func TestRunFailureRecordedKeepsLastCheck(t *testing.T) {
	state := writeConfig(t)

	code, _, _ := runCapture("check")
	if code != 1 {
		t.Fatalf("check of an absent repo exit %d, want 1", code)
	}
	code, stdout, _ := runCapture("run")
	if code != 1 {
		t.Fatalf("run against an unreachable bunhost exit %d, want 1", code)
	}
	if !strings.Contains(stdout, "== prepare\n") || !strings.Contains(stdout, "run FAILED: prepare: ") {
		t.Errorf("run stdout lacks the failed prepare step:\n%s", stdout)
	}
	// The run log holds what run printed; the check wrote to its own log.
	for prefix, want := range map[string]string{"run": stdout, "check": "check FAILED: "} {
		logs, err := filepath.Glob(filepath.Join(state, "logs", prefix+"-*.log"))
		if err != nil || len(logs) != 1 {
			t.Fatalf("%s logs = %q (%v), want one", prefix, logs, err)
		}
		logged, _ := os.ReadFile(logs[0])
		if !strings.Contains(string(logged), want) {
			t.Errorf("%s log = %q, want it to contain %q", prefix, logged, want)
		}
	}
	s, err := status.Read(filepath.Join(state, "status.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s.LastRun == nil || s.LastRun.OK || !strings.HasPrefix(s.LastRun.Error, "prepare: ") {
		t.Errorf("last run = %+v, want a prepare failure", s.LastRun)
	}
	if s.LastCheck == nil || s.LastCheck.OK {
		t.Errorf("last check = %+v, want the failed check kept", s.LastCheck)
	}

	code, stdout, _ = runCapture("status")
	if code != 0 || !strings.Contains(stdout, "FAILED") || !strings.Contains(stdout, "snapshots: 0") {
		t.Errorf("status = exit %d:\n%s\nwant FAILED and 0 snapshots", code, stdout)
	}
}

func TestCorruptStatusIsReplaced(t *testing.T) {
	state := writeConfig(t)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	statusFile := filepath.Join(state, "status.json")
	if err := os.WriteFile(statusFile, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := runCapture("run")
	if code != 1 || stderr != "" {
		t.Fatalf("run = exit %d stderr %q, want exit 1 from the failed prepare only", code, stderr)
	}
	if want := "warning: starting a new status file: corrupt status file " + statusFile + ": "; !strings.HasPrefix(stdout, want) {
		t.Errorf("run output starts %q, want %q", stdout, want)
	}
	s, err := status.Read(statusFile)
	if err != nil {
		t.Fatalf("status.json still unreadable: %v", err)
	}
	if s.LastRun == nil || !strings.HasPrefix(s.LastRun.Error, "prepare: ") {
		t.Errorf("last run = %+v, want the prepare failure recorded", s.LastRun)
	}
}

// A status file that exists but cannot be read must stop the run rather than be
// replaced, which would drop the other command's record.
func TestUnreadableStatusFailsRun(t *testing.T) {
	state := writeConfig(t)
	statusFile := filepath.Join(state, "status.json")
	if err := os.MkdirAll(statusFile, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, cmd := range []string{"run", "check"} {
		code, stdout, stderr := runCapture(cmd)
		// Replacing a directory fails anyway, so the output shows whether the
		// heal path was taken.
		if code != 1 || stdout != "" || !strings.Contains(stderr, "read "+statusFile) {
			t.Errorf("%s = exit %d stdout %q stderr %q, want exit 1 with only the read error", cmd, code, stdout, stderr)
		}
		if info, err := os.Stat(statusFile); err != nil || !info.IsDir() {
			t.Errorf("after %s, %s = %v, %v; want the directory left alone", cmd, statusFile, info, err)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "repo")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("run went ahead despite the unreadable status file: repo stat %v", err)
	}
}

// fakeBlockingRestic writes a restic that answers snapshots with none and blocks on
// anything else, touching started first. It returns its path and the started marker.
func fakeBlockingRestic(t *testing.T) (bin, started string) {
	t.Helper()
	dir := t.TempDir()
	bin, started = filepath.Join(dir, "restic"), filepath.Join(dir, "started")
	script := `#!/bin/sh
case " $* " in
*" snapshots "*) echo '[]' ;;
*) touch "` + started + `"; exec sleep 60 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, started
}

// TestKilledRunShowsUnfinished kills run and check while restic is busy, the way a
// timeout or OOM kill would, and checks status no longer shows the earlier success.
func TestKilledRunShowsUnfinished(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "bunhost-backup")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for cmd, want := range map[string]string{
		"run":   "last run: FAILED",
		"check": "last check: FAILED",
	} {
		t.Run(cmd, func(t *testing.T) {
			restic, started := fakeBlockingRestic(t)
			state := writeConfigWithRestic(t, restic)
			if err := os.MkdirAll(state, 0o700); err != nil {
				t.Fatal(err)
			}
			done := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC)
			earlier := status.Status{
				LastRun:   &status.Run{Started: done, Finished: done, OK: true},
				LastCheck: &status.Check{Finished: done, OK: true},
			}
			if err := status.Write(filepath.Join(state, "status.json"), earlier); err != nil {
				t.Fatal(err)
			}

			proc := exec.Command(bin, cmd)
			// Its own process group, so the kill also takes the fake restic's sleep.
			proc.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := proc.Start(); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				if _, err := os.Stat(started); err == nil {
					break
				}
				if time.Now().After(deadline) {
					syscall.Kill(-proc.Process.Pid, syscall.SIGKILL)
					proc.Wait()
					t.Fatalf("%s never reached restic", cmd)
				}
			}
			if err := syscall.Kill(-proc.Process.Pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			proc.Wait()

			code, stdout, stderr := runCapture("status")
			if code != 0 || stderr != "" {
				t.Fatalf("status = exit %d stderr %q", code, stderr)
			}
			if !strings.Contains(stdout, want) || !strings.Contains(stdout, cmd+" did not finish") || strings.Contains(stdout, "0001-01-01") {
				t.Errorf("status after a killed %s:\n%s\nwant %q and %q", cmd, stdout, want, cmd+" did not finish")
			}
		})
	}
}

func TestRestoreUsage(t *testing.T) {
	for _, args := range [][]string{{"restore"}, {"restore", "abc"}, {"restore", "abc", "host", "extra"}} {
		code, _, stderr := runCapture(args...)
		if code != 2 || !strings.Contains(stderr, "usage: bunhost-backup restore <snapshot> <ssh-target>") {
			t.Errorf("%q = exit %d stderr %q, want exit 2 and restore usage", args, code, stderr)
		}
	}
}

func TestRestoreUnknownSnapshot(t *testing.T) {
	stateDir := writeConfig(t)
	// The run fails at prepare, after initializing the repository.
	if code, _, _ := runCapture("run"); code != 1 {
		t.Fatalf("run = exit %d, want 1", code)
	}
	code, stdout, stderr := runCapture("restore", "beef", "nobody@nowhere.invalid")
	if code != 1 || !strings.Contains(stderr, `snapshot "beef" not found`) {
		t.Errorf("restore = exit %d stdout %q stderr %q, want exit 1 and not found", code, stdout, stderr)
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, "restore"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("restore left %s in the state dir's restore dir", e.Name())
	}
}
