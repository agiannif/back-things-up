//go:build it

package e2e

import (
	"testing"
	"time"
)

// FixtureDir is where StartFixture puts the fixture project inside the server, the same
// kind of path a real checkout would have.
const FixtureDir = "/home/deploy/projects/myapp"

// FixtureCertsDB is the fixture writer's database in the myapp_certs volume, as
// seen from the server.
const FixtureCertsDB = "/var/lib/docker/volumes/myapp_certs/_data/app.db"

// FixtureIdleWALDB is a WAL-mode database in the fixture checkout that no process holds
// open, so it has no -wal or -shm file until something opens it.
const FixtureIdleWALDB = FixtureDir + "/data/writer/idle-wal.db"

// AsOwner runs a command as deploy in the fixture project's dir inside c, failing the test if
// it exits non-zero, and returns its output.
func AsOwner(t *testing.T, c Container, args ...string) string {
	t.Helper()
	cmd := []string{"sudo", "-u", "deploy", "-H", "sh", "-c", `cd "$0" && exec "$@"`, FixtureDir}
	return c.MustExec(t, append(cmd, args...)...)
}

// StartFixture copies e2e/fixture/myapp into the server as a git checkout owned by
// deploy with one uncommitted change, adds FixtureIdleWALDB, starts it with docker compose as deploy, seeds its certs
// volume, and waits until the writer has committed rows.
func StartFixture(t *testing.T, server Container) {
	t.Helper()
	server.MustExec(t, "install", "-d", "-o", "deploy", "-g", "deploy", "/home/deploy/projects")
	server.CopyIn(t, "fixture/myapp", FixtureDir)
	server.MustExec(t, "chown", "-R", "deploy:deploy", FixtureDir)

	asOwner := func(args ...string) string {
		t.Helper()
		return AsOwner(t, server, args...)
	}
	asOwner("git", "init", "-q")
	// As in a typical deployment, secrets and app data are not committed. The fixture keeps the
	// ignore list out of a .gitignore, which would hide these files from this repo too.
	asOwner("sh", "-c", `printf '.env\ndata/\n' >> .git/info/exclude`)
	asOwner("git", "add", ".")
	asOwner("git", "-c", "user.name=deploy", "-c", "user.email=deploy@example.invalid", "commit", "-q", "-m", "fixture")
	asOwner("sh", "-c", "echo '# uncommitted change' >> compose.yml")
	asOwner("sqlite3", FixtureIdleWALDB, "PRAGMA journal_mode=WAL; CREATE TABLE notes (body TEXT); INSERT INTO notes VALUES ('kept');")
	asOwner("docker", "compose", "up", "-d", "--build", "--quiet-pull")
	asOwner("docker", "compose", "exec", "-u", "0", "writer", "sh", "-c",
		"echo fixture-cert > /certs/cert.pem && chown 1000:1000 /certs")

	for _, db := range []string{FixtureDir + "/data/writer/app.db", FixtureCertsDB} {
		waitReady(t, server, 60*time.Second, "sh", "-c",
			`[ "$(sqlite3 -cmd '.timeout 5000' "$0" 'SELECT count(*) FROM ticks')" -gt 0 ]`, db)
	}
}
