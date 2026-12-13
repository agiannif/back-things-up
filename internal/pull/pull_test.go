package pull

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/agiannif/bunhost-backup/internal/cmdrun"
	"github.com/agiannif/bunhost-backup/internal/config"
)

var sampleSource = config.Source{
	Host:           "bunhost.example",
	User:           "bunhost-backup",
	KeyFile:        "/etc/bunhost-backup/id_ed25519",
	KnownHostsFile: "/etc/bunhost-backup/known_hosts",
	Excludes:       []string{"binds/**/logs/", "volumes/cache/"},
}

func TestSSHArgs(t *testing.T) {
	want := []string{
		"-F", "/dev/null",
		"-i", "/etc/bunhost-backup/id_ed25519",
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=/etc/bunhost-backup/known_hosts",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=4",
	}
	if got := SSHArgs(sampleSource); !slices.Equal(got, want) {
		t.Errorf("SSHArgs = %q\nwant %q", got, want)
	}
}

func TestRsyncArgs(t *testing.T) {
	got := RsyncArgs(sampleSource, "/s/mirror")
	for _, flag := range []string{"-a", "--delete", "--delete-excluded", "--numeric-ids", "--no-devices", "--no-specials", "--timeout=600",
		"--exclude=binds/**/logs/", "--exclude=volumes/cache/"} {
		if !slices.Contains(got, flag) {
			t.Errorf("RsyncArgs lacks %q: %q", flag, got)
		}
	}
	i := slices.Index(got, "-e")
	if i < 0 || i+1 >= len(got) {
		t.Fatalf("RsyncArgs lacks -e: %q", got)
	}
	wantSSH := "ssh -F /dev/null -i /etc/bunhost-backup/id_ed25519 -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=/etc/bunhost-backup/known_hosts -o ServerAliveInterval=30 -o ServerAliveCountMax=4"
	if got[i+1] != wantSSH {
		t.Errorf("-e %q, want %q", got[i+1], wantSSH)
	}
	if tail := got[len(got)-2:]; !slices.Equal(tail, []string{"bunhost-backup@bunhost.example:", "/s/mirror/"}) {
		t.Errorf("RsyncArgs ends with %q, want source then mirror", tail)
	}
}

// TestRsyncSplitsQuotedSSHCommand runs the real rsync with an -e command whose arguments
// need quoting, and checks the "ssh" it starts receives them intact.
func TestRsyncSplitsQuotedSSHCommand(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	ssh := filepath.Join(dir, "fake ssh")
	// Records its arguments one per line, then fails so rsync stops.
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$FAKE_SSH_ARGS\"\nexit 1\n"
	if err := os.WriteFile(ssh, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_SSH_ARGS", argsFile)
	src := config.Source{Host: "h", User: "u", KeyFile: "/keys/it's a key", KnownHostsFile: `/k "h"`}

	err := cmdrun.Run(context.Background(), io.Discard, "rsync", "-e", rsyncShellCommand(ssh, SSHArgs(src)), "u@h:", dir+"/m/")
	if err == nil {
		t.Fatal("rsync succeeded with a failing ssh")
	}
	recorded, readErr := os.ReadFile(argsFile)
	if readErr != nil {
		t.Fatalf("fake ssh did not run: %v (rsync: %v)", readErr, err)
	}
	got := strings.Split(strings.TrimSuffix(string(recorded), "\n"), "\n")
	if want := SSHArgs(src); len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Errorf("ssh got args %q, want them to start with %q", got, want)
	}
}

func TestPrepareReportsSSHFailure(t *testing.T) {
	dir := t.TempDir()
	src := config.Source{
		Host:           "127.0.0.1",
		User:           "bunhost-backup",
		KeyFile:        filepath.Join(dir, "missing_key"),
		KnownHostsFile: filepath.Join(dir, "known_hosts"),
	}
	err := Prepare(context.Background(), io.Discard, src)
	var cmdErr *cmdrun.Error
	if !errors.As(err, &cmdErr) || cmdErr.Cmd != "ssh" || cmdErr.Code != 255 {
		t.Fatalf("Prepare error = %v, want ssh exiting 255", err)
	}
}

func requireNotRoot(t *testing.T) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Fatal("unit tests must not run as root: root bypasses the file modes these tests rely on")
	}
}

func TestVerifySandboxFailsWhenReachable(t *testing.T) {
	requireNotRoot(t)
	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "repo"), 0o700); err != nil {
		t.Fatal(err)
	}
	password := filepath.Join(t.TempDir(), "restic-password")
	if err := os.WriteFile(password, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{StateDir: state, Repository: config.Repository{PasswordFile: password}}

	err := VerifySandbox(cfg)
	if err == nil {
		t.Fatal("VerifySandbox passed with a readable password and a writable repo")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "sandbox not enforced: ") {
		t.Errorf("error = %q, want prefix %q", msg, "sandbox not enforced: ")
	}
	for _, path := range []string{password, filepath.Join(state, "repo")} {
		if !strings.Contains(msg, path) {
			t.Errorf("error = %q, want it to name %s", msg, path)
		}
	}
	assertEmptyDir(t, filepath.Join(state, "repo"))
}

func TestVerifySandboxFailsWhenRepoCreatable(t *testing.T) {
	requireNotRoot(t)
	state := t.TempDir()
	cfg := config.Config{StateDir: state, Repository: config.Repository{PasswordFile: filepath.Join(state, "absent")}}

	err := VerifySandbox(cfg)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(state, "repo")) {
		t.Fatalf("VerifySandbox error = %v, want it to name the creatable repo", err)
	}
	if _, statErr := os.Stat(filepath.Join(state, "repo")); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("probe left repo behind: %v", statErr)
	}
}

func TestVerifySandboxPassesWhenBlocked(t *testing.T) {
	requireNotRoot(t)
	state := t.TempDir()
	repo := filepath.Join(state, "repo")
	if err := os.Mkdir(repo, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(repo, 0o700) })
	cfg := config.Config{StateDir: state, Repository: config.Repository{PasswordFile: filepath.Join(state, "absent")}}

	if err := VerifySandbox(cfg); err != nil {
		t.Errorf("VerifySandbox = %v, want nil", err)
	}
}

// In the pull unit, InaccessiblePaths swaps the password file for an empty placeholder
// that root can still open, so an empty file must count as unreachable.
func TestVerifySandboxPassesWithEmptyPlaceholder(t *testing.T) {
	requireNotRoot(t)
	state := t.TempDir()
	repo := filepath.Join(state, "repo")
	if err := os.Mkdir(repo, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(repo, 0o700) })
	placeholder := filepath.Join(state, "restic-password")
	if err := os.WriteFile(placeholder, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{StateDir: state, Repository: config.Repository{PasswordFile: placeholder}}

	if err := VerifySandbox(cfg); err != nil {
		t.Errorf("VerifySandbox = %v, want nil", err)
	}
}

func TestVerifySandboxProbesRelocatedRepo(t *testing.T) {
	requireNotRoot(t)
	state := t.TempDir()
	repo := filepath.Join(state, "repo")
	if err := os.Mkdir(repo, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(repo, 0o700) })
	relocated := t.TempDir()
	if err := os.WriteFile(filepath.Join(relocated, "config"), []byte("restic repo config"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{StateDir: state, Repository: config.Repository{
		Location: relocated, PasswordFile: filepath.Join(state, "absent")}}

	err := VerifySandbox(cfg)
	want := "sandbox not enforced: repo config " + relocated + "/config is readable, repo " + relocated + " is writable"
	if err == nil || err.Error() != want {
		t.Fatalf("VerifySandbox error = %v, want %q", err, want)
	}
	if entries, _ := os.ReadDir(relocated); len(entries) != 1 {
		t.Errorf("relocated repo holds %d entries, want only config", len(entries))
	}
}

func TestVerifySandboxIgnoresRemoteRepo(t *testing.T) {
	requireNotRoot(t)
	state := t.TempDir()
	repo := filepath.Join(state, "repo")
	if err := os.Mkdir(repo, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(repo, 0o700) })
	cfg := config.Config{StateDir: state, Repository: config.Repository{
		Location: "sftp:nas:/backups", PasswordFile: filepath.Join(state, "absent")}}

	if err := VerifySandbox(cfg); err != nil {
		t.Errorf("VerifySandbox = %v, want nil", err)
	}
}

func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%s holds %d entries, want the probe cleaned up", dir, len(entries))
	}
}

// fakeSystemctl puts a systemctl on PATH that writes output into <state>/pull/output.log
// and exits with code, the way systemctl start of the pull unit does.
func fakeSystemctl(t *testing.T, state, output string, code int) {
	t.Helper()
	fakeSystemctlThen(t, state, output, "exit "+strconv.Itoa(code)+"\n")
}

// fakeSystemctlThen is fakeSystemctl that runs the shell lines then after writing
// output, the way a compromised rsync inside the unit could.
func fakeSystemctlThen(t *testing.T, state, output, then string) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"[ \"$*\" = 'start bunhost-backup-pull.service' ] || { echo \"unexpected args: $*\" >&2; exit 99; }\n" +
		"cat > \"$FAKE_PULL_LOG\" <<'EOF'\n" + output + "EOF\n" +
		then
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "pull"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_PULL_LOG", filepath.Join(state, "pull", "output.log"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestStartPullUnitCopiesOutput(t *testing.T) {
	state := t.TempDir()
	fakeSystemctl(t, state, "receiving file list\nsent 10 bytes\n", 0)
	var log strings.Builder
	if err := StartPullUnit(context.Background(), &log, state); err != nil {
		t.Fatal(err)
	}
	if got := log.String(); got != "receiving file list\nsent 10 bytes\n" {
		t.Errorf("log = %q, want the unit's output", got)
	}
}

func TestStartPullUnitFailureCarriesOutputTail(t *testing.T) {
	state := t.TempDir()
	var output strings.Builder
	for i := 1; i <= 25; i++ {
		output.WriteString("line " + strings.Repeat("x", i) + "\n")
	}
	output.WriteString("rsync error: unexplained error (code 255)\n")
	fakeSystemctl(t, state, output.String(), 1)

	var log strings.Builder
	err := StartPullUnit(context.Background(), &log, state)
	if err == nil {
		t.Fatal("StartPullUnit succeeded with a failing unit")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "pull unit failed: ") || !strings.HasSuffix(msg, "rsync error: unexplained error (code 255)") {
		t.Errorf("error = %q, want the unit's last lines", msg)
	}
	if got := strings.Count(msg, "\n") + 1; got != 20 {
		t.Errorf("error carries %d lines, want 20", got)
	}
	if !strings.Contains(log.String(), output.String()) {
		t.Errorf("log = %q, want the whole unit output", log.String())
	}
}

// pullSecret writes a file that a planted output.log symlink points at.
func pullSecret(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "restic-password")
	if err := os.WriteFile(path, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// systemd opens output.log with truncate:, so a link left from the last pull must be
// gone before the unit starts.
func TestStartPullUnitRemovesPlantedOutputLog(t *testing.T) {
	state := t.TempDir()
	fakeSystemctl(t, state, "receiving file list\n", 0)
	secret := pullSecret(t)
	if err := os.Symlink(secret, filepath.Join(state, "pull", "output.log")); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	if err := StartPullUnit(context.Background(), &log, state); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(secret); string(data) != "hunter2\n" {
		t.Errorf("secret = %q, want it untouched", data)
	}
	if got := log.String(); got != "receiving file list\n" {
		t.Errorf("log = %q, want the unit's output", got)
	}
}

func TestStartPullUnitRefusesSwappedOutputLog(t *testing.T) {
	state := t.TempDir()
	secret := pullSecret(t)
	fakeSystemctlThen(t, state, "receiving file list\n", `ln -sf "$FAKE_SECRET" "$FAKE_PULL_LOG"`+"\n")
	t.Setenv("FAKE_SECRET", secret)
	var log strings.Builder
	err := StartPullUnit(context.Background(), &log, state)
	want := "read pull output: " + filepath.Join(state, "pull", "output.log") + " is a symlink; refusing to follow it"
	if err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
	if strings.Contains(log.String(), "hunter2") {
		t.Errorf("log = %q, want the secret kept out", log.String())
	}
}

func TestStartPullUnitCopiesOnlyOutputTail(t *testing.T) {
	state := t.TempDir()
	output := strings.Repeat("x", maxPullOutput) + "\nlast line\n"
	fakeSystemctl(t, state, output, 0)
	var log strings.Builder
	if err := StartPullUnit(context.Background(), &log, state); err != nil {
		t.Fatal(err)
	}
	if got := log.String(); len(got) != maxPullOutput || !strings.HasSuffix(got, "\nlast line\n") {
		t.Errorf("log holds %d bytes ending %q, want the last %d", len(got), got[max(0, len(got)-20):], maxPullOutput)
	}
}
