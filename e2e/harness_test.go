//go:build it

package e2e

import (
	"strings"
	"testing"
)

// TestHarnessSmoke checks that the fake hosts can do what the other ITs rely on:
// real Docker inside the server, systemd sandboxing inside the Pi, and ssh between them.
func TestHarnessSmoke(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	pi := StartPi(t, net, "pi")

	t.Run("server runs docker", func(t *testing.T) {
		if got := strings.TrimSpace(server.MustExec(t, "docker", "info", "--format", "{{.Driver}}")); got != "vfs" {
			t.Errorf("storage driver = %q, want vfs", got)
		}
		server.MustExec(t, "docker", "compose", "version")
		server.MustExec(t, "docker", "run", "--rm", "busybox", "true")
	})

	t.Run("pi runs systemd", func(t *testing.T) {
		stdout, stderr, _ := pi.Exec(t, "systemctl", "is-system-running", "--wait")
		if state := strings.TrimSpace(stdout); state != "running" && state != "degraded" {
			t.Fatalf("system state = %q, want running or degraded\nstderr: %s", state, stderr)
		}
	})

	t.Run("pi has no dbus", func(t *testing.T) {
		// A minimal Pi install may have no D-Bus, so nothing may depend on it.
		if _, _, code := pi.Exec(t, "dpkg-query", "-W", "dbus"); code == 0 {
			t.Error("dbus package is installed; a minimal Pi has none")
		}
	})

	t.Run("pi sandboxes a oneshot unit", func(t *testing.T) {
		pi.MustExec(t, "mkdir", "-p", "/srv/rw", "/srv/ro")
		// stderr goes to a file so the test can check why the second touch failed.
		writeUnit(t, pi, "btu-sandbox-ok.service", `[Service]
Type=oneshot
ProtectSystem=strict
ReadWritePaths=/srv/rw
StandardError=file:/srv/rw/stderr
ExecStart=sh -c 'touch /srv/rw/ok && ! touch /srv/ro/no'
`)
		writeUnit(t, pi, "btu-sandbox-fail.service", `[Service]
Type=oneshot
ExecStart=sh -c 'exit 1'
`)
		pi.MustExec(t, "systemctl", "daemon-reload")

		pi.MustExec(t, "systemctl", "start", "btu-sandbox-ok.service")
		// systemctl start blocks until a oneshot finishes, so its effects are visible now.
		pi.MustExec(t, "test", "-f", "/srv/rw/ok")
		pi.MustExec(t, "test", "!", "-e", "/srv/ro/no")
		if stderr := pi.MustExec(t, "cat", "/srv/rw/stderr"); !strings.Contains(stderr, "Read-only file system") {
			t.Errorf("sandboxed unit stderr = %q, want a read-only error", stderr)
		}

		if _, stderr, code := pi.Exec(t, "systemctl", "start", "btu-sandbox-fail.service"); code == 0 {
			t.Errorf("systemctl start of a failing oneshot exited 0, want non-zero\nstderr: %s", stderr)
		}
	})

	t.Run("pi has the restic release", func(t *testing.T) {
		if out := pi.MustExec(t, "/opt/restic-release/restic", "version"); !strings.HasPrefix(out, "restic ") {
			t.Errorf("restic version output = %q", out)
		}
	})

	t.Run("pi ssh to server", func(t *testing.T) {
		pi.MustExec(t, "install", "-d", "-m", "700", "/root/.ssh")
		pi.MustExec(t, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", "/root/.ssh/id_ed25519")
		pubkey := pi.MustExec(t, "cat", "/root/.ssh/id_ed25519.pub")
		server.MustExec(t, "sh", "-c", `install -d -m 700 -o deploy -g deploy ~deploy/.ssh && printf '%s' "$1" > ~deploy/.ssh/authorized_keys && chown deploy:deploy ~deploy/.ssh/authorized_keys`, "sh", pubkey)
		if got := strings.TrimSpace(pi.MustExec(t, "ssh", "-o", "StrictHostKeyChecking=accept-new", "-o", "BatchMode=yes", "deploy@server", "id", "-un")); got != "deploy" {
			t.Errorf("ssh as %q, want deploy", got)
		}
	})
}

// writeUnit installs a systemd unit file in c's /etc/systemd/system.
func writeUnit(t *testing.T, c Container, name, content string) {
	t.Helper()
	c.MustExec(t, "sh", "-c", `printf '%s' "$1" > /etc/systemd/system/"$2"`, "sh", content, name)
}
