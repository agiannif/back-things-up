//go:build it

package e2e

import (
	"strings"
	"testing"
)

// serverScripts is where SetupServer copies deployments/server inside the container.
const serverScripts = "/opt/server"

// SetupServer copies deployments/server into c and runs setup.sh with pubkey,
// installing the scripts from the copy instead of downloading them.
func SetupServer(t *testing.T, c Container, pubkey string) {
	t.Helper()
	c.CopyIn(t, "../deployments/server", serverScripts)
	c.MustExec(t, "env", "SCRIPT_DIR="+serverScripts, "bash", serverScripts+"/setup.sh", pubkey)
}

// runSetup runs the already copied-in setup.sh with pubkey and returns its result.
func runSetup(t *testing.T, c Container, pubkey string) (stdout, stderr string, code int) {
	t.Helper()
	return c.Exec(t, "env", "SCRIPT_DIR="+serverScripts, "bash", serverScripts+"/setup.sh", pubkey)
}

// connectPi gives the Pi's root a key and an ssh config that logs in to the server as
// back-things-up without prompting, and returns the public key for setup.sh.
func connectPi(t *testing.T, pi Container) string {
	t.Helper()
	pubkey := generateKey(t, pi, "/root/.ssh/id_ed25519", "pi-test")
	pi.MustExec(t, "sh", "-c", `cat > /root/.ssh/config <<'EOF'
Host server
    User back-things-up
    StrictHostKeyChecking accept-new
    BatchMode yes
EOF`)
	return pubkey
}

func authorizedKeys(t *testing.T, server Container) string {
	t.Helper()
	return server.MustExec(t, "cat", "/home/back-things-up/.ssh/authorized_keys")
}

func TestSetupCreatesRestrictedUser(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	pubkey := generateKey(t, server, "/root/test_key", "test")

	server.CopyIn(t, "../deployments/server", serverScripts)
	stdout, stderr, code := runSetup(t, server, pubkey)
	if code != 0 {
		t.Fatalf("setup exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if stderr != "" {
		t.Errorf("setup stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Next step") {
		t.Errorf("setup stdout lacks next step:\n%s", stdout)
	}

	groups := strings.Fields(server.MustExec(t, "id", "-nG", "back-things-up"))
	for _, g := range groups {
		if g == "docker" {
			t.Errorf("back-things-up is in the docker group: %v", groups)
		}
	}
	if shell := strings.TrimSpace(server.MustExec(t, "getent", "passwd", "back-things-up")); !strings.HasSuffix(shell, ":/bin/sh") {
		t.Errorf("passwd entry = %q, want shell /bin/sh", shell)
	}

	server.MustExec(t, "visudo", "-c")
	assertStat(t, server, "/etc/sudoers.d/back-things-up", "440 root:root")
	assertStat(t, server, "/usr/local/sbin/back-things-up-gate", "755 root:root")
	assertStat(t, server, "/usr/local/sbin/back-things-up-prepare", "755 root:root")
	assertStat(t, server, "/var/lib/back-things-up/staging", "700 root:root")
	assertStat(t, server, "/home/back-things-up/.ssh", "700 back-things-up:back-things-up")
	assertStat(t, server, "/home/back-things-up/.ssh/authorized_keys", "600 back-things-up:back-things-up")

	want := `command="/usr/local/sbin/back-things-up-gate",restrict ` + pubkey + "\n"
	if got := authorizedKeys(t, server); got != want {
		t.Errorf("authorized_keys = %q, want %q", got, want)
	}

	t.Run("sudo allows only the two commands", func(t *testing.T) {
		denied := [][]string{
			{"true"},
			{"/bin/sh"},
			{"/usr/local/sbin/back-things-up-prepare", "--extra"},
			{"/usr/bin/rrsync", "-ro", "/"},
			{"/usr/bin/rrsync", "/var/lib/back-things-up/staging"},
		}
		for _, cmd := range denied {
			args := append([]string{"runuser", "-u", "back-things-up", "--", "sudo", "-n"}, cmd...)
			_, stderr, code := server.Exec(t, args...)
			if code == 0 || !strings.Contains(stderr, "sudo:") {
				t.Errorf("sudo %v: exit %d, stderr %q; want a sudo refusal", cmd, code, stderr)
			}
		}
		// With no containers prepare fails on its own, which proves sudo let it run.
		_, stderr, _ := server.Exec(t, "runuser", "-u", "back-things-up", "--", "sudo", "-n", "/usr/local/sbin/back-things-up-prepare")
		if !strings.Contains(stderr, "prepare: error: no containers found") {
			t.Errorf("sudo prepare stderr = %q, want prepare's own error", stderr)
		}
	})
}

// assertStat checks a path's octal mode and owner:group inside c.
func assertStat(t *testing.T, c Container, path, want string) {
	t.Helper()
	if got := strings.TrimSpace(c.MustExec(t, "stat", "-c", "%a %U:%G", path)); got != want {
		t.Errorf("%s: stat = %q, want %q", path, got, want)
	}
}

func TestSetupIdempotent(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	firstKey := generateKey(t, server, "/root/first_key", "first")
	SetupServer(t, server, firstKey)

	if stdout, stderr, code := runSetup(t, server, firstKey); code != 0 {
		t.Fatalf("second setup exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if got := strings.Count(authorizedKeys(t, server), firstKey); got != 1 {
		t.Errorf("key appears %d times after re-run, want 1", got)
	}

	t.Run("a new key replaces the old one", func(t *testing.T) {
		secondKey := generateKey(t, server, "/root/second_key", "second")
		if stdout, stderr, code := runSetup(t, server, secondKey); code != 0 {
			t.Fatalf("setup exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		want := `command="/usr/local/sbin/back-things-up-gate",restrict ` + secondKey + "\n"
		if got := authorizedKeys(t, server); got != want {
			t.Errorf("authorized_keys = %q, want %q", got, want)
		}
	})
}

func TestSetupMissingPrereq(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	pubkey := generateKey(t, server, "/root/test_key", "test")
	server.CopyIn(t, "../deployments/server", serverScripts)

	// A PATH of symlinks to every system command except sqlite3 hides it without
	// touching the real binary.
	server.MustExec(t, "sh", "-c", `mkdir /tmp/nosqlite
for f in /usr/local/sbin/* /usr/local/bin/* /usr/sbin/* /usr/bin/*; do
    [ "$(basename "$f")" = sqlite3 ] || ln -sf "$f" /tmp/nosqlite/
done`)
	_, stderr, code := server.Exec(t, "env", "PATH=/tmp/nosqlite", "SCRIPT_DIR="+serverScripts,
		"/usr/bin/bash", serverScripts+"/setup.sh", pubkey)
	if code == 0 {
		t.Fatal("setup exited 0 with sqlite3 missing")
	}
	if !strings.Contains(stderr, "sqlite3") {
		t.Errorf("stderr = %q, want it to name sqlite3", stderr)
	}
	if _, _, code := server.Exec(t, "id", "back-things-up"); code == 0 {
		t.Error("setup created the user despite the missing prerequisite")
	}
}

func TestSetupRejectsBadKey(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	pubkey := generateKey(t, server, "/root/test_key", "test")
	SetupServer(t, server, pubkey)
	before := authorizedKeys(t, server)

	bad := map[string]string{
		"none":         "",
		"garbage":      "not a key",
		"extra line":   pubkey + "\n" + pubkey,
		"with options": `command="/bin/sh" ` + pubkey,
	}
	for name, key := range bad {
		t.Run(name, func(t *testing.T) {
			_, stderr, code := runSetup(t, server, key)
			if code == 0 {
				t.Fatalf("setup accepted key %q", key)
			}
			if !strings.Contains(stderr, "error:") {
				t.Errorf("stderr = %q, want an error", stderr)
			}
			if got := authorizedKeys(t, server); got != before {
				t.Errorf("authorized_keys changed to %q", got)
			}
		})
	}
}

func TestSetupRequiresVersionToDownload(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	pubkey := generateKey(t, server, "/root/test_key", "test")
	server.CopyIn(t, "../deployments/server", serverScripts)

	_, stderr, code := server.Exec(t, "bash", serverScripts+"/setup.sh", pubkey)
	if code == 0 || !strings.Contains(stderr, "VERSION") {
		t.Errorf("setup without SCRIPT_DIR or VERSION: exit %d, stderr %q; want a VERSION error", code, stderr)
	}
}

// sshFromPi runs ssh on the Pi to the server (as back-things-up, per connectPi's config).
func sshFromPi(t *testing.T, pi Container, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	return pi.Exec(t, append([]string{"ssh"}, args...)...)
}

func TestGateRefuses(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	pi := StartPi(t, net, "pi")
	SetupServer(t, server, connectPi(t, pi))

	refused := map[string][]string{
		"id":                       {"server", "id"},
		"shell":                    {"server", "sh"},
		"docker":                   {"server", "docker", "ps"},
		"no command":               {"-t", "server"},
		"prepare with args":        {"server", "prepare", "--now"},
		"prepare then newline":     {"server", "prepare\nid"},
		"rsync receiver":           {"server", "rsync", "--server", "-logDtpre.iLsfxCIvu", ".", "."},
		"rsync sender, no args":    {"server", "rsync --server --sender"},
		"rsync sender and newline": {"server", "rsync --server --sender -e.iLsfxCIvu . .\nid"},
	}
	for name, args := range refused {
		t.Run(name, func(t *testing.T) {
			_, stderr, code := sshFromPi(t, pi, args...)
			if code == 0 {
				t.Fatalf("ssh %q exited 0", args)
			}
			if !strings.Contains(stderr, "back-things-up-gate: refused:") {
				t.Errorf("ssh %q stderr = %q, want a gate refusal", args, stderr)
			}
		})
	}

	t.Run("rsync push", func(t *testing.T) {
		pi.MustExec(t, "sh", "-c", "echo hi > /tmp/pushed")
		_, stderr, code := pi.Exec(t, "rsync", "/tmp/pushed", "server:")
		if code == 0 || !strings.Contains(stderr, "back-things-up-gate: refused: rsync --server ") {
			t.Errorf("rsync push: exit %d, stderr %q; want a gate refusal", code, stderr)
		}
		if _, _, code := server.Exec(t, "test", "-e", "/var/lib/back-things-up/staging/pushed"); code == 0 {
			t.Error("pushed file landed in staging")
		}
	})

	t.Run("rsync outside staging", func(t *testing.T) {
		server.MustExec(t, "sh", "-c", "echo secret > /var/lib/back-things-up/outside")
		// rrsync, behind the gate, is what rejects the path.
		_, stderr, code := pi.Exec(t, "rsync", "-a", "server:../", "/tmp/escape/")
		if code == 0 || !strings.Contains(stderr, "do not use ..") {
			t.Errorf("rsync ../: exit %d, stderr %q; want rrsync's refusal", code, stderr)
		}
		if out, _, code := pi.Exec(t, "find", "/tmp/escape", "-name", "outside"); code == 0 && out != "" {
			t.Errorf("pulled a file from outside staging: %s", out)
		}
	})
}

func TestGateAllowsPull(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	pi := StartPi(t, net, "pi")
	SetupServer(t, server, connectPi(t, pi))

	server.MustExec(t, "sh", "-c", `echo data > /var/lib/back-things-up/staging/x
chown 1000:1000 /var/lib/back-things-up/staging/x
chmod 0640 /var/lib/back-things-up/staging/x`)

	pi.MustExec(t, "rsync", "-a", "--numeric-ids", "server:", "/tmp/pull/")
	if got := pi.MustExec(t, "cat", "/tmp/pull/x"); got != "data\n" {
		t.Errorf("pulled x = %q, want %q", got, "data\n")
	}
	// The Pi has no uid 1000, so compare numeric ids.
	if got := strings.TrimSpace(pi.MustExec(t, "stat", "-c", "%a %u:%g", "/tmp/pull/x")); got != "640 1000:1000" {
		t.Errorf("pulled x stat = %q, want %q", got, "640 1000:1000")
	}

	t.Run("prepare reaches the prepare script", func(t *testing.T) {
		// With no containers prepare fails on its own, which proves the gate ran it.
		_, stderr, code := sshFromPi(t, pi, "server", "prepare")
		if code == 0 || !strings.Contains(stderr, "prepare: error: no containers found") {
			t.Errorf("ssh prepare: exit %d, stderr %q; want prepare's own error", code, stderr)
		}
	})
}

func TestUninstall(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	pubkey := generateKey(t, server, "/root/test_key", "test")
	SetupServer(t, server, pubkey)

	if stdout, stderr, code := server.Exec(t, "bash", serverScripts+"/uninstall.sh"); code != 0 || stderr != "" {
		t.Fatalf("uninstall exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}

	if _, _, code := server.Exec(t, "id", "back-things-up"); code == 0 {
		t.Error("user back-things-up still exists")
	}
	for _, path := range []string{
		"/home/back-things-up",
		"/etc/sudoers.d/back-things-up",
		"/usr/local/sbin/back-things-up-gate",
		"/usr/local/sbin/back-things-up-prepare",
		"/var/lib/back-things-up",
	} {
		if _, _, code := server.Exec(t, "test", "-e", path); code == 0 {
			t.Errorf("%s still exists", path)
		}
	}
	server.MustExec(t, "visudo", "-c")

	t.Run("second uninstall is a no-op", func(t *testing.T) {
		server.MustExec(t, "bash", serverScripts+"/uninstall.sh")
	})
}
