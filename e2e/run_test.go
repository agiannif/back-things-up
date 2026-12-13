//go:build it

package e2e

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agiannif/bunhost-backup/internal/manifest"
	"github.com/agiannif/bunhost-backup/internal/status"
)

// bunpiStatus reads status.json on bunpi.
func bunpiStatus(t *testing.T, bunpi Container) status.Status {
	t.Helper()
	var s status.Status
	if err := json.Unmarshal([]byte(bunpi.MustExec(t, "cat", bunpiStateDir+"/status.json")), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// snapshotLines returns the lines bunhost-backup snapshots prints.
func snapshotLines(t *testing.T, bunpi Container) []string {
	t.Helper()
	out := bunpi.MustExec(t, "bunhost-backup", "snapshots")
	if out == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(out, "\n"), "\n")
}

// mustRun runs bunhost-backup run on bunpi and fails the test unless it succeeds. It
// returns the run's output.
func mustRun(t *testing.T, bunpi Container) string {
	t.Helper()
	stdout, stderr, code := bunpi.Exec(t, "bunhost-backup", "run")
	if code != 0 {
		t.Fatalf("run: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	return stdout
}

// TestRun backs up the fixture project from a fake bunhost to a fake bunpi. The subtests
// share one environment and build on each other, so they run in order.
func TestRun(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	bunpi := StartBunpi(t, net, "bunpi")
	InstallBinary(t, bunpi)
	SetupBunhost(t, bunhost, WriteConfig(t, bunpi, "bunhost"))
	StartFixture(t, bunhost)
	mirror := bunpiStateDir + "/mirror"
	photo := "/binds" + FixtureDir + "/data/writer/photo one.jpg"

	t.Run("status before any run", func(t *testing.T) {
		stdout, stderr, code := bunpi.Exec(t, "bunhost-backup", "status")
		if code != 0 || stdout != "no runs yet\n" || stderr != "" {
			t.Errorf("status = exit %d stdout %q stderr %q, want exit 0 and no runs yet", code, stdout, stderr)
		}
	})

	t.Run("run twice", func(t *testing.T) {
		output := mustRun(t, bunpi)
		for _, step := range []string{"init repo", "prepare", "pull", "manifest", "backup", "forget"} {
			if !strings.Contains(output, "== "+step+"\n") {
				t.Errorf("run output lacks step %s:\n%s", step, output)
			}
		}
		if !strings.HasSuffix(output, "run ok\n") || strings.Contains(output, `"message_type"`) {
			t.Errorf("run output should be readable text ending in run ok:\n%s", output)
		}
		if logged := bunpi.MustExec(t, "sh", "-c", `cat "$(ls -d "$0"/logs/run-*.log | tail -n 1)"`, bunpiStateDir); logged != output {
			t.Errorf("run log = %q, want what run printed", logged)
		}
		first := bunpiStatus(t, bunpi).LastRun
		if first == nil || !first.OK || first.SnapshotID == "" || first.BytesAdded == 0 {
			t.Fatalf("first run status = %+v, want ok with a snapshot that added data", first)
		}

		mustRun(t, bunpi)
		second := bunpiStatus(t, bunpi).LastRun
		if second == nil || !second.OK || second.SnapshotID == first.SnapshotID {
			t.Fatalf("second run status = %+v, want ok with a new snapshot", second)
		}
		if second.BytesAdded >= first.BytesAdded {
			t.Errorf("second run added %d bytes, first %d; want the second incremental", second.BytesAdded, first.BytesAdded)
		}
		// forget keeps the second as the day's newest and the first as the oldest.
		snaps := snapshotLines(t, bunpi)
		var ids []string
		for _, line := range snaps {
			if f := strings.Fields(line); len(f) == 3 && f[2] == "bunhost" {
				ids = append(ids, f[0])
			}
		}
		if len(ids) != 2 || !strings.HasPrefix(first.SnapshotID, ids[0]) || !strings.HasPrefix(second.SnapshotID, ids[1]) {
			t.Errorf("snapshots = %q, want both runs' snapshots from bunhost, oldest first", snaps)
		}

		bunhost.MustExec(t, "rm", FixtureDir+"/data/writer/photo one.jpg")
		mustRun(t, bunpi)
		if _, _, code := bunpi.Exec(t, "test", "-e", mirror+photo); code == 0 {
			t.Error("deleted photo still in the mirror, want --delete to remove it")
		}

		var m manifest.Manifest
		if err := json.Unmarshal([]byte(bunpi.MustExec(t, "cat", mirror+"/manifest.json")), &m); err != nil {
			t.Fatal(err)
		}
		if m.Compose.Project != "web-hosting" || m.Host != "bunhost" {
			t.Errorf("manifest project %q host %q, want web-hosting on bunhost", m.Compose.Project, m.Host)
		}
		var writerDigest string
		for _, c := range m.Containers {
			if c.Service == "writer" {
				writerDigest = c.ImageDigest
			}
		}
		if !strings.HasPrefix(writerDigest, "python@sha256:") {
			t.Errorf("manifest writer digest = %q, want python@sha256:...", writerDigest)
		}
	})

	t.Run("overlapping", func(t *testing.T) {
		before := bunpi.MustExec(t, "cat", bunpiStateDir+"/status.json")
		stdout, stderr, code := bunpi.Exec(t, "flock", bunpiStateDir+"/run.lock", "bunhost-backup", "run")
		if code != 1 || stdout != "" || stderr != "another run is in progress\n" {
			t.Errorf("run under a held lock = exit %d stdout %q stderr %q, want exit 1 and the lock message", code, stdout, stderr)
		}
		if after := bunpi.MustExec(t, "cat", bunpiStateDir+"/status.json"); after != before {
			t.Errorf("status.json changed by a refused run:\nbefore %s\nafter %s", before, after)
		}
	})

	t.Run("check", func(t *testing.T) {
		stdout, stderr, code := bunpi.Exec(t, "bunhost-backup", "check")
		if code != 0 || !strings.HasSuffix(stdout, "check ok\n") {
			t.Fatalf("check = exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		summary := bunpi.MustExec(t, "bunhost-backup", "status")
		if !strings.Contains(summary, "last run: ok ") || !strings.Contains(summary, "\nlast check: ok ") {
			t.Errorf("status after check:\n%s\nwant the last run and the check ok", summary)
		}
	})

	// Runs last: it takes bunhost off the network as bunpi sees it.
	t.Run("failure recorded", func(t *testing.T) {
		snapsBefore := snapshotLines(t, bunpi)
		// bunpi runs no sshd, so pointing the name bunhost at bunpi itself refuses the
		// connection the way a bunhost whose sshd is down would.
		bunpi.MustExec(t, "cp", "/etc/hosts", "/etc/hosts.orig")
		t.Cleanup(func() { bunpi.MustExec(t, "sh", "-c", "cat /etc/hosts.orig > /etc/hosts") })
		bunpi.MustExec(t, "sh", "-c", `printf '127.0.0.1 bunhost\n' | cat - /etc/hosts.orig > /etc/hosts`)

		stdout, stderr, code := bunpi.Exec(t, "bunhost-backup", "run")
		if code != 1 || !strings.Contains(stdout, "Connection refused") {
			t.Fatalf("run with bunhost down = exit %d, want 1 with ssh's error\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		summary := bunpi.MustExec(t, "bunhost-backup", "status")
		if !strings.Contains(summary, "last run: FAILED ") || !strings.Contains(summary, "error: prepare: ") {
			t.Errorf("status after a failed run:\n%s\nwant FAILED with the prepare error", summary)
		}
		if snaps := snapshotLines(t, bunpi); strings.Join(snaps, "\n") != strings.Join(snapsBefore, "\n") {
			t.Errorf("snapshots went from %q to %q, want a failed run to leave them alone", snapsBefore, snaps)
		}
		if s := bunpiStatus(t, bunpi); s.LastCheck == nil || !s.LastCheck.OK {
			t.Errorf("last check = %+v, want the earlier check kept", s.LastCheck)
		}
	})
}

// TestRunAgainstCompromisedBunhost plants symlinks the way a compromised bunhost could:
// its prepare plants them in staging, aimed at bunpi's restic repo and at /dev/zero,
// and rsync -a mirrors them as links that the run's manifest step, as root outside the
// pull sandbox, then writes and reads; and code running in the pull unit's receiving
// rsync swaps output.log for a link to the restic password.
func TestRunAgainstCompromisedBunhost(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	bunpi := StartBunpi(t, net, "bunpi")
	InstallBinary(t, bunpi)
	SetupBunhost(t, bunhost, WriteConfig(t, bunpi, "bunhost"))
	StartFixture(t, bunhost)
	mustRun(t, bunpi)

	const prepare = "/usr/local/sbin/bunhost-backup-prepare"
	bunhost.MustExec(t, "cp", prepare, "/root/prepare.orig")
	// plant makes bunhost's prepare finish by running lines in staging.
	plant := func(t *testing.T, lines string) {
		t.Helper()
		bunhost.MustExec(t, "sh", "-c", `cat /root/prepare.orig > "$0" && printf 'cd %s\n%s\n' "$1" "$2" >> "$0"`,
			prepare, stagingDir, lines)
	}
	repoConfig := bunpiStateDir + "/repo/config"
	configSum := bunpi.MustExec(t, "sha256sum", repoConfig)
	assertRepoIntact := func(t *testing.T) {
		t.Helper()
		if got := bunpi.MustExec(t, "sha256sum", repoConfig); got != configSum {
			t.Errorf("repo config changed: %s, was %s", got, configSum)
		}
		if stdout, stderr, code := bunpi.Exec(t, "bunhost-backup", "check"); code != 0 {
			t.Errorf("check after the run = exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	}

	// The run removes the link and writes a new manifest.json, so it goes on safely.
	t.Run("manifest.json linked to the repo config", func(t *testing.T) {
		plant(t, "ln -s ../repo/config manifest.json")
		mustRun(t, bunpi)
		if out := statOf(t, bunpi, "%F", bunpiStateDir+"/mirror/manifest.json"); out != "regular file" {
			t.Errorf("mirror manifest.json is a %s, want a regular file", out)
		}
		assertRepoIntact(t)
	})

	// A meta file is input the manifest cannot be built without, so the run fails.
	t.Run("meta file linked to /dev/zero", func(t *testing.T) {
		plant(t, "ln -sf /dev/zero meta/containers.json")
		snapsBefore := snapshotLines(t, bunpi)
		stdout, stderr, code := bunpi.Exec(t, "bunhost-backup", "run")
		want := "run FAILED: manifest: " + bunpiStateDir + "/mirror/meta/containers.json is a symlink; refusing to follow it\n"
		if code != 1 || !strings.HasSuffix(stdout, want) {
			t.Errorf("run = exit %d, want 1 ending in %q\nstdout:\n%s\nstderr:\n%s", code, want, stdout, stderr)
		}
		if snaps := snapshotLines(t, bunpi); strings.Join(snaps, "\n") != strings.Join(snapsBefore, "\n") {
			t.Errorf("snapshots went from %q to %q, want the failed run to add none", snapsBefore, snaps)
		}
		assertRepoIntact(t)
	})
	// systemd opens output.log with truncate: and follows a link there (see
	// TestPullUnitOutputFollowsSymlink), so the second run checks the link left by the
	// first is gone before the unit starts.
	t.Run("pull swaps output.log for a link to the password", func(t *testing.T) {
		password := bunpiConfigDir + "/restic-password"
		secret := strings.TrimSpace(bunpi.MustExec(t, "cat", password))
		// The pull below never rsyncs, so the mirror would still hold the link above.
		bunpi.MustExec(t, "rm", "-rf", bunpiStateDir+"/mirror/meta")
		bunpi.MustExec(t, "sh", "-c", `printf '#!/bin/sh\necho pulled\nln -sf %s %s\n' "$1" "$2" > "$0" && chmod 755 "$0"`,
			"/usr/local/bin/bhb-swap-output", password, pullOutputLog)
		dropInPullUnit(t, bunpi, "ExecStart=\nExecStart=/usr/local/bin/bhb-swap-output\n")
		want := "run FAILED: pull: read pull output: " + pullOutputLog + " is a symlink; refusing to follow it\n"
		for _, run := range []string{"first", "second"} {
			stdout, stderr, code := bunpi.Exec(t, "bunhost-backup", "run")
			if code != 1 || !strings.HasSuffix(stdout, want) {
				t.Errorf("%s run = exit %d, want 1 ending in %q\nstdout:\n%s\nstderr:\n%s", run, code, want, stdout, stderr)
			}
			for name, text := range map[string]string{
				"run output":  stdout,
				"status.json": bunpi.MustExec(t, "cat", bunpiStateDir+"/status.json"),
				"run log":     bunpi.MustExec(t, "sh", "-c", `cat "$(ls -d "$0"/logs/run-*.log | tail -n 1)"`, bunpiStateDir),
			} {
				if strings.Contains(text, secret) {
					t.Errorf("%s run copied the password into its %s:\n%s", run, name, text)
				}
			}
		}
		if got := strings.TrimSpace(bunpi.MustExec(t, "cat", password)); got != secret {
			t.Errorf("password file = %q after the runs, want it untouched", got)
		}
		assertRepoIntact(t)
	})
}
