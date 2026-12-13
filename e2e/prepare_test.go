//go:build it

package e2e

import (
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agiannif/bunhost-backup/internal/manifest"
)

const stagingDir = "/var/lib/bunhost-backup/staging"

// stagedFixture is where prepare stages the fixture checkout.
const stagedFixture = stagingDir + "/binds" + FixtureDir

// runPrepare triggers prepare on bunhost from bunpi through the ssh gate.
func runPrepare(t *testing.T, bunpi Container) (stdout, stderr string, code int) {
	t.Helper()
	// LogLevel=ERROR keeps ssh's known-hosts notice out of stderr.
	return sshFromBunpi(t, bunpi, "-o", "LogLevel=ERROR", "bunhost", "prepare")
}

var prepareSummary = regexp.MustCompile(`^prepare: staged \d+ paths, \d+ volumes, \d+ sqlite dbs\n$`)

// mustPrepare runs prepare and fails the test unless it succeeds with only its summary.
func mustPrepare(t *testing.T, bunpi Container) string {
	t.Helper()
	stdout, stderr, code := runPrepare(t, bunpi)
	if code != 0 || stderr != "" || !prepareSummary.MatchString(stdout) {
		t.Fatalf("prepare: exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	return stdout
}

// sqliteQuery runs sql against db in c, waiting out the fixture writer's locks.
func sqliteQuery(t *testing.T, c Container, db, sql string) string {
	t.Helper()
	return strings.TrimSpace(c.MustExec(t, "sqlite3", "-cmd", ".timeout 5000", db, sql))
}

// sqliteCount returns the number of rows in the fixture writer's table in db.
func sqliteCount(t *testing.T, c Container, db string) int {
	t.Helper()
	out := sqliteQuery(t, c, db, "SELECT count(*) FROM ticks")
	n, err := strconv.Atoi(out)
	if err != nil {
		t.Fatalf("row count %q: %v", out, err)
	}
	return n
}

// fixtureSQLite is the fixture's SQLite databases as sqlite.txt lists them, sorted.
var fixtureSQLite = []string{
	"binds" + FixtureDir + "/data/writer/app.db",
	"binds" + FixtureDir + "/data/writer/idle-wal.db",
	"volumes/web-hosting_certs/app.db",
}

// stagedSQLite returns the lines of the staged sqlite.txt, sorted.
func stagedSQLite(t *testing.T, c Container) []string {
	t.Helper()
	lines := strings.Fields(c.MustExec(t, "cat", stagingDir+"/meta/sqlite.txt"))
	sort.Strings(lines)
	return lines
}

func statOf(t *testing.T, c Container, format, path string) string {
	t.Helper()
	return strings.TrimSpace(c.MustExec(t, "stat", "-c", format, path))
}

// TestPrepare runs prepare against the fixture project once and checks the staged
// tree; the subtests at the end change the bunhost setup and so run last.
func TestPrepare(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	bunpi := StartBunpi(t, net, "bunpi")
	SetupBunhost(t, bunhost, connectBunpi(t, bunpi))
	StartFixture(t, bunhost)
	// A symlink out of the checkout, which must be staged as a link and never followed.
	bunhost.MustExec(t, "sudo", "-u", "xa", "ln", "-s", "/etc", FixtureDir+"/data/writer/etc-link")

	summary := mustPrepare(t, bunpi)

	t.Run("stages tree", func(t *testing.T) {
		for _, path := range []string{
			stagedFixture + "/.env",
			stagedFixture + "/compose.yml",
			stagedFixture + "/.git/HEAD",
			stagedFixture + "/data/writer/photo one.jpg",
			stagedFixture + "/data/writer/my album/a.txt",
			stagingDir + "/volumes/web-hosting_certs/cert.pem",
			stagingDir + "/meta/containers.json",
			stagingDir + "/meta/images.json",
			stagingDir + "/meta/volumes.json",
			stagingDir + "/meta/info.env",
			stagingDir + "/meta/sqlite.txt",
		} {
			if _, _, code := bunhost.Exec(t, "test", "-f", path); code != 0 {
				t.Errorf("%s not staged", path)
			}
		}
		if want := "prepare: staged 1 paths, 1 volumes, 3 sqlite dbs\n"; summary != want {
			t.Errorf("summary = %q, want %q", summary, want)
		}
	})

	t.Run("hardlinks", func(t *testing.T) {
		live := statOf(t, bunhost, "%i", FixtureDir+"/data/writer/photo one.jpg")
		staged := statOf(t, bunhost, "%i", stagedFixture+"/data/writer/photo one.jpg")
		if live != staged {
			t.Errorf("staged photo inode %s, live %s; want a hardlink", staged, live)
		}
	})

	t.Run("sqlite consistent", func(t *testing.T) {
		dbs := []struct{ live, staged string }{
			{FixtureDir + "/data/writer/app.db", stagedFixture + "/data/writer/app.db"},
			{FixtureCertsDB, stagingDir + "/volumes/web-hosting_certs/app.db"},
		}
		for _, db := range dbs {
			live, staged := db.live, db.staged
			if statOf(t, bunhost, "%i", live) == statOf(t, bunhost, "%i", staged) {
				t.Fatalf("staged %s shares the live inode; want a copy", staged)
			}
			if got := sqliteQuery(t, bunhost, staged, "PRAGMA integrity_check"); got != "ok" {
				t.Errorf("staged %s integrity_check = %q, want ok", staged, got)
			}
			if n := sqliteCount(t, bunhost, staged); n == 0 {
				t.Errorf("staged %s has no rows", staged)
			}
			if got := sqliteQuery(t, bunhost, live, "PRAGMA integrity_check"); got != "ok" {
				t.Errorf("live %s integrity_check = %q, want ok", live, got)
			}
			before := sqliteCount(t, bunhost, live)
			time.Sleep(500 * time.Millisecond)
			if after := sqliteCount(t, bunhost, live); after <= before {
				t.Errorf("live %s row count went %d -> %d; want the writer still writing", live, before, after)
			}
			if l, s := statOf(t, bunhost, "%U:%G %a", live), statOf(t, bunhost, "%U:%G %a", staged); l != s {
				t.Errorf("staged %s owner/mode %q, live %q", staged, s, l)
			}
			for _, sibling := range []string{"-journal", "-wal", "-shm"} {
				if _, _, code := bunhost.Exec(t, "test", "-e", staged+sibling); code == 0 {
					t.Errorf("staged %s left in staging", filepath.Base(staged+sibling))
				}
			}
		}
		if got := stagedSQLite(t, bunhost); strings.Join(got, ",") != strings.Join(fixtureSQLite, ",") {
			t.Errorf("sqlite.txt lists %q, want %q", got, fixtureSQLite)
		}
	})

	// sqlite3 -readonly opening an idle WAL database creates its -wal and -shm beside
	// the live file, as root; left root's, they would stop the app writing it.
	t.Run("idle WAL database stays writable by its owner", func(t *testing.T) {
		want := statOf(t, bunhost, "%u:%g %a", FixtureIdleWALDB)
		for _, sibling := range []string{"-wal", "-shm"} {
			path := FixtureIdleWALDB + sibling
			if _, _, code := bunhost.Exec(t, "test", "-e", path); code != 0 {
				continue
			}
			if got := statOf(t, bunhost, "%u:%g %a", path); got != want {
				t.Errorf("%s owner/mode %q, want the database's %q", filepath.Base(path), got, want)
			}
		}
		AsXa(t, bunhost, "sqlite3", FixtureIdleWALDB, "INSERT INTO notes VALUES ('after prepare')")
	})

	t.Run("git dirty", func(t *testing.T) {
		commit := strings.TrimSpace(bunhost.MustExec(t, "sudo", "-u", "xa", "git", "-C", FixtureDir, "rev-parse", "HEAD"))
		info := bunhost.MustExec(t, "cat", stagingDir+"/meta/info.env")
		for _, line := range []string{"git_dirty=true", "git_commit=" + commit, "git_remote=", "host=bunhost"} {
			if !strings.Contains("\n"+info, "\n"+line+"\n") {
				t.Errorf("info.env lacks line %q:\n%s", line, info)
			}
		}
	})

	t.Run("manifest loads staged meta", func(t *testing.T) {
		root := t.TempDir()
		bunhost.CopyOut(t, stagingDir+"/meta", root)
		m, err := manifest.Load(root)
		if err != nil {
			t.Fatal(err)
		}
		if m.Compose.Project != "web-hosting" || m.Compose.WorkingDir != FixtureDir {
			t.Errorf("compose = %+v, want project web-hosting in %s", m.Compose, FixtureDir)
		}
		if !m.Compose.GitDirty || m.Compose.GitCommit == "" {
			t.Errorf("git: dirty %v commit %q, want dirty with a commit", m.Compose.GitDirty, m.Compose.GitCommit)
		}
		if time.Since(m.TakenAt) > 10*time.Minute || m.Host != "bunhost" {
			t.Errorf("taken_at %s host %q, want just now on bunhost", m.TakenAt, m.Host)
		}
		digests := map[string]string{}
		for _, c := range m.Containers {
			digests[c.Service] = c.ImageDigest
		}
		if len(digests) != 2 {
			t.Fatalf("services %v, want writer and stateless", digests)
		}
		if !strings.HasPrefix(digests["writer"], "python@sha256:") {
			t.Errorf("writer digest = %q, want python@sha256:...", digests["writer"])
		}
		if d, ok := digests["stateless"]; !ok || d != "" {
			t.Errorf("stateless digest = %q (present %v), want empty for a locally built image", d, ok)
		}
		if len(m.Volumes) != 1 || m.Volumes[0].Name != "web-hosting_certs" {
			t.Errorf("volumes = %+v, want web-hosting_certs", m.Volumes)
		}
		got := append([]string(nil), m.SQLite...)
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(fixtureSQLite, ",") {
			t.Errorf("sqlite = %v, want %v", got, fixtureSQLite)
		}
		if got := m.BindPaths(); len(got) != 1 || got[0] != FixtureDir {
			t.Errorf("bind paths = %v, want [%s]", got, FixtureDir)
		}
	})

	t.Run("symlinks are not followed", func(t *testing.T) {
		link := stagedFixture + "/data/writer/etc-link"
		if got := statOf(t, bunhost, "%F", link); got != "symbolic link" {
			t.Errorf("staged etc-link is a %s, want a symbolic link", got)
		}
		if got := strings.TrimSpace(bunhost.MustExec(t, "readlink", link)); got != "/etc" {
			t.Errorf("staged etc-link -> %q, want /etc", got)
		}

		writerDir := "bunhost:binds" + FixtureDir + "/data/writer/"
		bunpi.MustExec(t, "rsync", "-a", writerDir, "/tmp/pull-plain/")
		if got := statOf(t, bunpi, "%F", "/tmp/pull-plain/etc-link"); got != "symbolic link" {
			t.Errorf("pulled etc-link is a %s, want a symbolic link", got)
		}

		// rrsync refuses both; either way nothing from bunhost's /etc may arrive.
		pulls := []struct {
			name    string
			args    []string
			refusal string
		}{
			{"follow links", []string{"rsync", "-aL", writerDir, "/tmp/pull-follow/"}, "option -L has been disabled"},
			{"absolute", []string{"rsync", "-a", "bunhost:/etc/", "/tmp/pull-abs/"}, "/etc/ No such file or directory"},
		}
		for _, pull := range pulls {
			_, stderr, code := bunpi.Exec(t, pull.args...)
			if code == 0 || !strings.Contains(stderr, "rrsync error: ") || !strings.Contains(stderr, pull.refusal) {
				t.Errorf("%s pull: exit %d, stderr %q; want rrsync's refusal %q", pull.name, code, stderr, pull.refusal)
			}
			dst := pull.args[len(pull.args)-1]
			if out, _, _ := bunpi.Exec(t, "find", dst, "-name", "passwd"); out != "" {
				t.Errorf("%s pull delivered bunhost's /etc: %s", pull.name, out)
			}
		}
	})

	t.Run("skips special files", func(t *testing.T) {
		fifo := FixtureDir + "/data/writer/fifo"
		bunhost.MustExec(t, "sudo", "-u", "xa", "mkfifo", fifo)
		t.Cleanup(func() { bunhost.MustExec(t, "rm", "-f", fifo) })
		stdout, stderr, code := runPrepare(t, bunpi)
		if code != 0 || !prepareSummary.MatchString(stdout) {
			t.Fatalf("prepare: exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		if want := "prepare: warning: skipping special file: binds" + fifo + "\n"; stderr != want {
			t.Errorf("stderr = %q, want %q", stderr, want)
		}
		if _, _, code := bunhost.Exec(t, "test", "-e", stagedFixture+"/data/writer/fifo"); code == 0 {
			t.Error("fifo was staged")
		}
	})

	t.Run("sqlite path escapes stay literal", func(t *testing.T) {
		dir := FixtureDir + "/data/writer"
		target := dir + "/target.db"
		// sqlite3's shell decodes \057 to / inside a quoted dot-command argument, so if
		// prepare passed this name to .backup, the copy would land on target.db.
		escaped := dir + "/" + strings.Repeat(`..\057`, 12) +
			strings.ReplaceAll(strings.TrimPrefix(target, "/"), "/", `\057`)
		bunhost.MustExec(t, "sudo", "-u", "xa", "sqlite3", target, "CREATE TABLE t (v); INSERT INTO t VALUES ('target')")
		bunhost.MustExec(t, "sudo", "-u", "xa", "sqlite3", escaped, "CREATE TABLE t (v); INSERT INTO t VALUES ('escaped')")
		t.Cleanup(func() { bunhost.MustExec(t, "rm", "-f", target, escaped) })
		before := bunhost.MustExec(t, "sha256sum", target)

		mustPrepare(t, bunpi)
		if after := bunhost.MustExec(t, "sha256sum", target); after != before {
			t.Errorf("live target.db changed: %s -> %s", before, after)
		}
		if got := sqliteQuery(t, bunhost, stagingDir+"/binds"+escaped, "SELECT v FROM t"); got != "escaped" {
			t.Errorf("staged escaped db holds %q, want escaped", got)
		}
		if got := stagedSQLite(t, bunhost); !slices.Contains(got, "binds"+escaped) {
			t.Errorf("sqlite.txt lists %q, want it to include the escaped name", got)
		}
	})

	t.Run("vanished live db fails without recreating it", func(t *testing.T) {
		vanish := FixtureDir + "/data/writer/vanish.db"
		bunhost.MustExec(t, "sudo", "-u", "xa", "sqlite3", vanish, "CREATE TABLE t (v)")
		// This sqlite3 comes first on sudo's secure_path. It stands in for the app
		// deleting the database after staging, then runs the real sqlite3.
		bunhost.MustExec(t, "sh", "-c", `cat > /usr/local/bin/sqlite3 <<'EOF'
#!/bin/sh
rm -f `+vanish+`
exec /usr/bin/sqlite3 "$@"
EOF
chmod 755 /usr/local/bin/sqlite3`)
		t.Cleanup(func() { bunhost.MustExec(t, "rm", "-f", "/usr/local/bin/sqlite3", vanish) })

		stdout, stderr, code := runPrepare(t, bunpi)
		if code == 0 || stderr == "" {
			t.Errorf("prepare: exit %d\nstdout: %s\nstderr: %s\nwant a failure", code, stdout, stderr)
		}
		if _, _, code := bunhost.Exec(t, "test", "-e", vanish); code == 0 {
			t.Error("prepare recreated the vanished live database")
		}
	})

	t.Run("rejects forbidden characters", func(t *testing.T) {
		for name, char := range map[string]string{"double quote": `"`, "tab": "\t", "newline": "\n"} {
			t.Run(name, func(t *testing.T) {
				db := FixtureDir + "/data/writer/bad" + char + ".db"
				bunhost.MustExec(t, "sudo", "-u", "xa", "sqlite3", db, "CREATE TABLE t (v)")
				t.Cleanup(func() { bunhost.MustExec(t, "rm", "-f", db) })
				_, stderr, code := runPrepare(t, bunpi)
				if code == 0 || !strings.Contains(stderr, "unsupported character") || !strings.Contains(stderr, "bad"+char+".db") {
					t.Errorf("prepare: exit %d, stderr %q; want a failure naming %q", code, stderr, db)
				}
			})
		}
	})

	t.Run("records origin remote", func(t *testing.T) {
		const url = "https://example.invalid/web-hosting.git"
		bunhost.MustExec(t, "sudo", "-u", "xa", "git", "-C", FixtureDir, "remote", "add", "origin", url)
		t.Cleanup(func() { bunhost.MustExec(t, "sudo", "-u", "xa", "git", "-C", FixtureDir, "remote", "remove", "origin") })
		mustPrepare(t, bunpi)
		if info := bunhost.MustExec(t, "cat", stagingDir+"/meta/info.env"); !strings.Contains(info, "\ngit_remote="+url+"\n") {
			t.Errorf("info.env lacks git_remote=%s:\n%s", url, info)
		}
	})

	t.Run("rebuilds staging", func(t *testing.T) {
		bunhost.MustExec(t, "touch", stagingDir+"/stale")
		mustPrepare(t, bunpi)
		if _, _, code := bunhost.Exec(t, "test", "-e", stagingDir+"/stale"); code == 0 {
			t.Error("stale file survived prepare")
		}
	})

	t.Run("rejects second project", func(t *testing.T) {
		bunhost.MustExec(t, "sh", "-c", `mkdir -p /tmp/other && cat > /tmp/other/compose.yml <<'EOF'
services:
  idle:
    image: busybox
    command: ["sleep", "infinity"]
EOF`)
		bunhost.MustExec(t, "docker", "compose", "-f", "/tmp/other/compose.yml", "-p", "other", "up", "-d", "--quiet-pull")
		t.Cleanup(func() {
			bunhost.MustExec(t, "docker", "compose", "-f", "/tmp/other/compose.yml", "-p", "other", "down", "-t", "0")
		})
		_, stderr, code := runPrepare(t, bunpi)
		if code == 0 || !strings.Contains(stderr, "other") {
			t.Errorf("prepare with a second project: exit %d, stderr %q; want a failure naming other", code, stderr)
		}
	})

	t.Run("rejects bind on another filesystem", func(t *testing.T) {
		bunhost.MustExec(t, "mkdir", "-p", "/mnt/elsewhere")
		bunhost.MustExec(t, "mount", "-t", "tmpfs", "tmpfs", "/mnt/elsewhere")
		t.Cleanup(func() { bunhost.MustExec(t, "umount", "/mnt/elsewhere") })
		bunhost.MustExec(t, "docker", "run", "-d", "--quiet", "--name", "elsewhere",
			"--label", "com.docker.compose.project=web-hosting",
			"--label", "com.docker.compose.project.working_dir="+FixtureDir,
			"-v", "/mnt/elsewhere:/data", "busybox", "sleep", "1000")
		t.Cleanup(func() { bunhost.MustExec(t, "docker", "rm", "-f", "elsewhere") })
		_, stderr, code := runPrepare(t, bunpi)
		if code == 0 || !strings.Contains(stderr, "/mnt/elsewhere is not on the same filesystem") {
			t.Errorf("prepare with a tmpfs bind: exit %d, stderr %q; want a same-filesystem failure", code, stderr)
		}
	})

	t.Run("rejects unlabeled container", func(t *testing.T) {
		bunhost.MustExec(t, "docker", "run", "-d", "--quiet", "--name", "loose", "busybox", "sleep", "1000")
		t.Cleanup(func() { bunhost.MustExec(t, "docker", "rm", "-f", "loose") })
		_, stderr, code := runPrepare(t, bunpi)
		if code == 0 || !strings.Contains(stderr, "loose") {
			t.Errorf("prepare with an unlabeled container: exit %d, stderr %q; want a failure naming loose", code, stderr)
		}
	})
}
