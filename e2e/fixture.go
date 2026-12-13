//go:build it

package e2e

import (
	"testing"
	"time"
)

// FixtureDir is where StartFixture puts the fixture project inside bunhost, the same
// path as the real web-hosting checkout.
const FixtureDir = "/home/xa/projects/web-hosting"

// FixtureCertsDB is the fixture writer's database in the web-hosting_certs volume, as
// seen from bunhost.
const FixtureCertsDB = "/var/lib/docker/volumes/web-hosting_certs/_data/app.db"

// FixtureIdleWALDB is a WAL-mode database in the fixture checkout that no process holds
// open, so it has no -wal or -shm file until something opens it.
const FixtureIdleWALDB = FixtureDir + "/data/writer/idle-wal.db"

// AsXa runs a command as xa in the fixture project's dir inside c, failing the test if
// it exits non-zero, and returns its output.
func AsXa(t *testing.T, c Container, args ...string) string {
	t.Helper()
	cmd := []string{"sudo", "-u", "xa", "-H", "sh", "-c", `cd "$0" && exec "$@"`, FixtureDir}
	return c.MustExec(t, append(cmd, args...)...)
}

// StartFixture copies e2e/fixture/web-hosting into bunhost as a git checkout owned by
// xa with one uncommitted change, adds FixtureIdleWALDB, starts it with docker compose as xa, seeds its certs
// volume, and waits until the writer has committed rows.
func StartFixture(t *testing.T, bunhost Container) {
	t.Helper()
	bunhost.MustExec(t, "install", "-d", "-o", "xa", "-g", "xa", "/home/xa/projects")
	bunhost.CopyIn(t, "fixture/web-hosting", FixtureDir)
	bunhost.MustExec(t, "chown", "-R", "xa:xa", FixtureDir)

	asXa := func(args ...string) string {
		t.Helper()
		return AsXa(t, bunhost, args...)
	}
	asXa("git", "init", "-q")
	// Like web-hosting, secrets and app data are not committed. The fixture keeps the
	// ignore list out of a .gitignore, which would hide these files from this repo too.
	asXa("sh", "-c", `printf '.env\ndata/\n' >> .git/info/exclude`)
	asXa("git", "add", ".")
	asXa("git", "-c", "user.name=xa", "-c", "user.email=xa@example.invalid", "commit", "-q", "-m", "fixture")
	asXa("sh", "-c", "echo '# uncommitted change' >> compose.yml")
	asXa("sqlite3", FixtureIdleWALDB, "PRAGMA journal_mode=WAL; CREATE TABLE notes (body TEXT); INSERT INTO notes VALUES ('kept');")
	asXa("docker", "compose", "up", "-d", "--build", "--quiet-pull")
	asXa("docker", "compose", "exec", "-u", "0", "writer", "sh", "-c",
		"echo fixture-cert > /certs/cert.pem && chown 1000:1000 /certs")

	for _, db := range []string{FixtureDir + "/data/writer/app.db", FixtureCertsDB} {
		waitReady(t, bunhost, 60*time.Second, "sh", "-c",
			`[ "$(sqlite3 -cmd '.timeout 5000' "$0" 'SELECT count(*) FROM ticks')" -gt 0 ]`, db)
	}
}
