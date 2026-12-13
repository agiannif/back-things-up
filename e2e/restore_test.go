//go:build it

package e2e

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/agiannif/bunhost-backup/internal/manifest"
)

const (
	certsVolume  = "web-hosting_certs"
	writerDBPath = FixtureDir + "/data/writer/app.db"
)

// connectTarget makes target a fresh host Anthony restores to: a user tester with
// passwordless sudo whose authorized_keys holds a new key of bunpi's root. bunpi's root
// ssh config accepts target's host key on first use; the restore command itself never
// weakens host key checking.
func connectTarget(t *testing.T, bunpi, target Container) {
	t.Helper()
	pubkey := generateKey(t, bunpi, "/root/.ssh/id_ed25519", "anthony")
	bunpi.MustExec(t, "sh", "-c", `cat > /root/.ssh/config <<'EOF'
Host target
    StrictHostKeyChecking accept-new
    BatchMode yes
EOF`)
	target.MustExec(t, "useradd", "-m", "-s", "/bin/bash", "tester")
	target.MustExec(t, "usermod", "-p", "*", "tester")
	target.MustExec(t, "sh", "-c", `echo 'tester ALL=(ALL) NOPASSWD: ALL' > /etc/sudoers.d/tester && chmod 440 /etc/sudoers.d/tester`)
	target.MustExec(t, "install", "-d", "-o", "tester", "-g", "tester", "-m", "700", "/home/tester/.ssh")
	target.MustExec(t, "sh", "-c", `printf '%s\n' "$1" > "$0" && chown tester:tester "$0" && chmod 600 "$0"`,
		"/home/tester/.ssh/authorized_keys", pubkey)
}

// mirrorRows counts the ticks rows in a database in bunpi's mirror, which holds what the
// last run's snapshot holds. bunpi has no sqlite3, so the copy is read here.
func mirrorRows(t *testing.T, bunpi Container, rel string) int {
	t.Helper()
	local := filepath.Join(t.TempDir(), "app.db")
	bunpi.CopyOut(t, bunpiStateDir+"/mirror/"+rel, local)
	out, err := exec.Command("sqlite3", local, "SELECT count(*) FROM ticks").CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3 %s: %v\n%s", rel, err, out)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// checkDB asserts db on c passes integrity_check and has at least minRows ticks.
func checkDB(t *testing.T, c Container, db string, minRows int) {
	t.Helper()
	sql := func(query string) string {
		return strings.TrimSpace(c.MustExec(t, "sqlite3", "-cmd", ".timeout 5000", db, query))
	}
	if got := sql("PRAGMA integrity_check"); got != "ok" {
		t.Errorf("%s integrity_check = %q, want ok", db, got)
	}
	rows, err := strconv.Atoi(sql("SELECT count(*) FROM ticks"))
	if err != nil {
		t.Fatal(err)
	}
	if rows < minRows {
		t.Errorf("%s has %d rows, want at least the %d at backup time", db, rows, minRows)
	}
}

// movedAside lists the .pre-restore-* paths on target where restore moves things.
func movedAside(t *testing.T, target Container) string {
	t.Helper()
	return target.MustExec(t, "find", "/home/xa/projects", "/var/lib/docker/volumes",
		"-maxdepth", "2", "-name", "*.pre-restore-*")
}

// TestRestore backs the fixture up once, then restores it to a fresh target host. The
// subtests share one environment and build on each other, so they run in order.
func TestRestore(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	bunpi := StartBunpi(t, net, "bunpi")
	target := StartBunhost(t, net, "target")
	InstallBinary(t, bunpi)
	SetupBunhost(t, bunhost, WriteConfig(t, bunpi, "bunhost"))
	StartFixture(t, bunhost)
	mustRun(t, bunpi)
	connectTarget(t, bunpi, target)

	snapshotID := bunpiStatus(t, bunpi).LastRun.SnapshotID
	var m manifest.Manifest
	if err := json.Unmarshal([]byte(bunpi.MustExec(t, "cat", bunpiStateDir+"/mirror/manifest.json")), &m); err != nil {
		t.Fatal(err)
	}
	var writerDigest string
	for _, c := range m.Containers {
		if c.Service == "writer" {
			writerDigest = c.ImageDigest
		}
	}
	writerRows := mirrorRows(t, bunpi, "binds"+writerDBPath)
	certsRows := mirrorRows(t, bunpi, "volumes/"+certsVolume+"/app.db")
	// restore asks for a yes before sending anything; the answer comes on stdin.
	restore := func() (stdout, stderr string, code int) {
		return bunpi.Exec(t, "sh", "-c", `echo yes | bunhost-backup restore "$0" "$1"`, snapshotID[:8], "tester@target")
	}

	t.Run("to fresh target", func(t *testing.T) {
		stdout, stderr, code := restore()
		if code != 0 || stderr != "" {
			t.Fatalf("restore = exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		for _, want := range []string{
			"Restore snapshot " + snapshotID[:8] + " of web-hosting (bunhost) to tester@target:\n",
			"  bind:     " + FixtureDir + "\n",
			"  volume:   " + certsVolume + "\n",
			"  pinned:   writer " + writerDigest + "\n",
			"  unpinned: stateless\n",
			"Type yes to continue: \n",
			"Nothing was in the way, so nothing was moved aside.\n",
			"Not pinned, no recorded digest (compose builds or pulls these fresh): stateless\n",
			"  cd " + FixtureDir + " && docker compose up -d\n",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("restore output lacks %q:\n%s", want, stdout)
			}
		}
		if leftover := bunpi.MustExec(t, "find", bunpiStateDir+"/restore", "-mindepth", "1", "-maxdepth", "1"); leftover != "" {
			t.Errorf("restore left its temp dir on bunpi: %s", leftover)
		}
		if got := strings.TrimSpace(target.MustExec(t, "stat", "-c", "%a", "/home/tester/bunhost-restore-"+snapshotID[:8])); got != "700" {
			t.Errorf("payload dir mode = %s, want 700", got)
		}

		AsXa(t, target, "docker", "compose", "up", "-d", "--quiet-pull")
		checkDB(t, target, writerDBPath, writerRows)
		checkDB(t, target, FixtureCertsDB, certsRows)
		for _, f := range []string{"data/writer/photo one.jpg", "data/writer/my album/a.txt", "data/writer/app.db"} {
			if got := strings.TrimSpace(target.MustExec(t, "stat", "-c", "%u:%g", FixtureDir+"/"+f)); got != "1000:1000" {
				t.Errorf("%s owner = %s, want 1000:1000", f, got)
			}
		}
		if got := strings.TrimSpace(target.MustExec(t, "stat", "-c", "%u:%g", filepath.Dir(FixtureCertsDB))); got != "1000:1000" {
			t.Errorf("certs volume owner = %s, want 1000:1000 as at backup time", got)
		}
		if got, want := target.MustExec(t, "cat", FixtureDir+"/.env"), bunhost.MustExec(t, "cat", FixtureDir+"/.env"); got != want {
			t.Errorf(".env = %q, want %q", got, want)
		}
		if head := strings.TrimSpace(AsXa(t, target, "git", "rev-parse", "HEAD")); head != m.Compose.GitCommit {
			t.Errorf("HEAD = %s, want the recorded commit %s", head, m.Compose.GitCommit)
		}
		if porcelain := AsXa(t, target, "git", "status", "--porcelain"); !strings.Contains(porcelain, " M compose.yml\n") {
			t.Errorf("git status = %q, want the uncommitted compose.yml change", porcelain)
		}
		writer := strings.TrimSpace(AsXa(t, target, "docker", "compose", "ps", "-q", "writer"))
		if image := strings.TrimSpace(target.MustExec(t, "docker", "inspect", "-f", "{{.Config.Image}}", writer)); image != writerDigest {
			t.Errorf("writer runs %q, want the pinned %q", image, writerDigest)
		}
	})

	t.Run("refuses running stack", func(t *testing.T) {
		stdout, stderr, code := restore()
		if code == 0 || !strings.Contains(stdout+stderr, "docker compose down") {
			t.Fatalf("restore with the stack up = exit %d, want a refusal naming docker compose down\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		if aside := movedAside(t, target); aside != "" {
			t.Errorf("a refused restore moved things aside:\n%s", aside)
		}
	})

	t.Run("moves existing aside", func(t *testing.T) {
		AsXa(t, target, "docker", "compose", "down")
		AsXa(t, target, "sh", "-c", "echo mine > marker")
		stdout, stderr, code := restore()
		if code != 0 || stderr != "" {
			t.Fatalf("restore = exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		aside := strings.Fields(movedAside(t, target))
		if len(aside) != 2 {
			t.Fatalf("moved aside %q, want the working dir and the certs volume", aside)
		}
		for _, path := range aside {
			if !strings.Contains(stdout, "  "+path+"\n") {
				t.Errorf("restore output does not list %s as moved aside:\n%s", path, stdout)
			}
		}
		target.MustExec(t, "sh", "-c", `set -- "$0".pre-restore-*/marker && test "$(cat "$1")" = mine`, FixtureDir)
		target.MustExec(t, "sh", "-c", `set -- "$0".pre-restore-*/app.db && test -s "$1"`, filepath.Dir(FixtureCertsDB))
		if _, _, code := target.Exec(t, "test", "-e", FixtureDir+"/marker"); code == 0 {
			t.Error("marker still in the working dir, want it replaced by the snapshot's")
		}
		if got, want := target.MustExec(t, "cat", FixtureDir+"/compose.yml"), bunhost.MustExec(t, "cat", FixtureDir+"/compose.yml"); got != want {
			t.Errorf("compose.yml = %q, want the snapshot's %q", got, want)
		}
		checkDB(t, target, FixtureCertsDB, certsRows)
	})
}
