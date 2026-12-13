//go:build it

package e2e

import (
	"strings"
	"testing"
)

// TestHarnessSmoke checks that the fake hosts can do what the other ITs rely on:
// real Docker inside bunhost, systemd sandboxing inside bunpi, and ssh between them.
func TestHarnessSmoke(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	bunpi := StartBunpi(t, net, "bunpi")

	t.Run("bunhost runs docker", func(t *testing.T) {
		if got := strings.TrimSpace(bunhost.MustExec(t, "docker", "info", "--format", "{{.Driver}}")); got != "vfs" {
			t.Errorf("storage driver = %q, want vfs", got)
		}
		bunhost.MustExec(t, "docker", "compose", "version")
		bunhost.MustExec(t, "docker", "run", "--rm", "busybox", "true")
	})

	t.Run("bunpi runs systemd", func(t *testing.T) {
		stdout, stderr, _ := bunpi.Exec(t, "systemctl", "is-system-running", "--wait")
		if state := strings.TrimSpace(stdout); state != "running" && state != "degraded" {
			t.Fatalf("system state = %q, want running or degraded\nstderr: %s", state, stderr)
		}
	})

	t.Run("bunpi has no dbus", func(t *testing.T) {
		// The real bunpi has no D-Bus, so nothing may depend on it.
		if _, _, code := bunpi.Exec(t, "dpkg-query", "-W", "dbus"); code == 0 {
			t.Error("dbus package is installed; the real bunpi has none")
		}
	})

	t.Run("bunpi sandboxes a oneshot unit", func(t *testing.T) {
		bunpi.MustExec(t, "mkdir", "-p", "/srv/rw", "/srv/ro")
		// stderr goes to a file so the test can check why the second touch failed.
		writeUnit(t, bunpi, "bhb-sandbox-ok.service", `[Service]
Type=oneshot
ProtectSystem=strict
ReadWritePaths=/srv/rw
StandardError=file:/srv/rw/stderr
ExecStart=sh -c 'touch /srv/rw/ok && ! touch /srv/ro/no'
`)
		writeUnit(t, bunpi, "bhb-sandbox-fail.service", `[Service]
Type=oneshot
ExecStart=sh -c 'exit 1'
`)
		bunpi.MustExec(t, "systemctl", "daemon-reload")

		bunpi.MustExec(t, "systemctl", "start", "bhb-sandbox-ok.service")
		// systemctl start blocks until a oneshot finishes, so its effects are visible now.
		bunpi.MustExec(t, "test", "-f", "/srv/rw/ok")
		bunpi.MustExec(t, "test", "!", "-e", "/srv/ro/no")
		if stderr := bunpi.MustExec(t, "cat", "/srv/rw/stderr"); !strings.Contains(stderr, "Read-only file system") {
			t.Errorf("sandboxed unit stderr = %q, want a read-only error", stderr)
		}

		if _, stderr, code := bunpi.Exec(t, "systemctl", "start", "bhb-sandbox-fail.service"); code == 0 {
			t.Errorf("systemctl start of a failing oneshot exited 0, want non-zero\nstderr: %s", stderr)
		}
	})

	t.Run("bunpi has the restic release", func(t *testing.T) {
		if out := bunpi.MustExec(t, "/opt/restic-release/restic", "version"); !strings.HasPrefix(out, "restic ") {
			t.Errorf("restic version output = %q", out)
		}
	})

	t.Run("bunpi ssh to bunhost", func(t *testing.T) {
		bunpi.MustExec(t, "install", "-d", "-m", "700", "/root/.ssh")
		bunpi.MustExec(t, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", "/root/.ssh/id_ed25519")
		pubkey := bunpi.MustExec(t, "cat", "/root/.ssh/id_ed25519.pub")
		bunhost.MustExec(t, "sh", "-c", `install -d -m 700 -o xa -g xa ~xa/.ssh && printf '%s' "$1" > ~xa/.ssh/authorized_keys && chown xa:xa ~xa/.ssh/authorized_keys`, "sh", pubkey)
		if got := strings.TrimSpace(bunpi.MustExec(t, "ssh", "-o", "StrictHostKeyChecking=accept-new", "-o", "BatchMode=yes", "xa@bunhost", "id", "-un")); got != "xa" {
			t.Errorf("ssh as %q, want xa", got)
		}
	})
}

// writeUnit installs a systemd unit file in c's /etc/systemd/system.
func writeUnit(t *testing.T, c Container, name, content string) {
	t.Helper()
	c.MustExec(t, "sh", "-c", `printf '%s' "$1" > /etc/systemd/system/"$2"`, "sh", content, name)
}
