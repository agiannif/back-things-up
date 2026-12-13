//go:build it

package e2e

import (
	"strings"
	"testing"
)

// bunhostScripts is where SetupBunhost copies deployments/bunhost inside the container.
const bunhostScripts = "/opt/bunhost"

// SetupBunhost copies deployments/bunhost into c and runs setup.sh with pubkey,
// installing the scripts from the copy instead of downloading them.
func SetupBunhost(t *testing.T, c Container, pubkey string) {
	t.Helper()
	c.CopyIn(t, "../deployments/bunhost", bunhostScripts)
	c.MustExec(t, "env", "SCRIPT_DIR="+bunhostScripts, "bash", bunhostScripts+"/setup.sh", pubkey)
}

// runSetup runs the already copied-in setup.sh with pubkey and returns its result.
func runSetup(t *testing.T, c Container, pubkey string) (stdout, stderr string, code int) {
	t.Helper()
	return c.Exec(t, "env", "SCRIPT_DIR="+bunhostScripts, "bash", bunhostScripts+"/setup.sh", pubkey)
}

// connectBunpi gives bunpi's root a key and an ssh config that logs in to bunhost as
// bunhost-backup without prompting, and returns the public key for setup.sh.
func connectBunpi(t *testing.T, bunpi Container) string {
	t.Helper()
	pubkey := generateKey(t, bunpi, "/root/.ssh/id_ed25519", "bunpi-test")
	bunpi.MustExec(t, "sh", "-c", `cat > /root/.ssh/config <<'EOF'
Host bunhost
    User bunhost-backup
    StrictHostKeyChecking accept-new
    BatchMode yes
EOF`)
	return pubkey
}

func authorizedKeys(t *testing.T, bunhost Container) string {
	t.Helper()
	return bunhost.MustExec(t, "cat", "/home/bunhost-backup/.ssh/authorized_keys")
}

func TestSetupCreatesRestrictedUser(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	pubkey := generateKey(t, bunhost, "/root/test_key", "test")

	bunhost.CopyIn(t, "../deployments/bunhost", bunhostScripts)
	stdout, stderr, code := runSetup(t, bunhost, pubkey)
	if code != 0 {
		t.Fatalf("setup exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if stderr != "" {
		t.Errorf("setup stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "Next step") {
		t.Errorf("setup stdout lacks next step:\n%s", stdout)
	}

	groups := strings.Fields(bunhost.MustExec(t, "id", "-nG", "bunhost-backup"))
	for _, g := range groups {
		if g == "docker" {
			t.Errorf("bunhost-backup is in the docker group: %v", groups)
		}
	}
	if shell := strings.TrimSpace(bunhost.MustExec(t, "getent", "passwd", "bunhost-backup")); !strings.HasSuffix(shell, ":/bin/sh") {
		t.Errorf("passwd entry = %q, want shell /bin/sh", shell)
	}

	bunhost.MustExec(t, "visudo", "-c")
	assertStat(t, bunhost, "/etc/sudoers.d/bunhost-backup", "440 root:root")
	assertStat(t, bunhost, "/usr/local/sbin/bunhost-backup-gate", "755 root:root")
	assertStat(t, bunhost, "/usr/local/sbin/bunhost-backup-prepare", "755 root:root")
	assertStat(t, bunhost, "/var/lib/bunhost-backup/staging", "700 root:root")
	assertStat(t, bunhost, "/home/bunhost-backup/.ssh", "700 bunhost-backup:bunhost-backup")
	assertStat(t, bunhost, "/home/bunhost-backup/.ssh/authorized_keys", "600 bunhost-backup:bunhost-backup")

	want := `command="/usr/local/sbin/bunhost-backup-gate",restrict ` + pubkey + "\n"
	if got := authorizedKeys(t, bunhost); got != want {
		t.Errorf("authorized_keys = %q, want %q", got, want)
	}

	t.Run("sudo allows only the two commands", func(t *testing.T) {
		denied := [][]string{
			{"true"},
			{"/bin/sh"},
			{"/usr/local/sbin/bunhost-backup-prepare", "--extra"},
			{"/usr/bin/rrsync", "-ro", "/"},
			{"/usr/bin/rrsync", "/var/lib/bunhost-backup/staging"},
		}
		for _, cmd := range denied {
			args := append([]string{"runuser", "-u", "bunhost-backup", "--", "sudo", "-n"}, cmd...)
			_, stderr, code := bunhost.Exec(t, args...)
			if code == 0 || !strings.Contains(stderr, "sudo:") {
				t.Errorf("sudo %v: exit %d, stderr %q; want a sudo refusal", cmd, code, stderr)
			}
		}
		// With no containers prepare fails on its own, which proves sudo let it run.
		_, stderr, _ := bunhost.Exec(t, "runuser", "-u", "bunhost-backup", "--", "sudo", "-n", "/usr/local/sbin/bunhost-backup-prepare")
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
	bunhost := StartBunhost(t, net, "bunhost")
	firstKey := generateKey(t, bunhost, "/root/first_key", "first")
	SetupBunhost(t, bunhost, firstKey)

	if stdout, stderr, code := runSetup(t, bunhost, firstKey); code != 0 {
		t.Fatalf("second setup exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	if got := strings.Count(authorizedKeys(t, bunhost), firstKey); got != 1 {
		t.Errorf("key appears %d times after re-run, want 1", got)
	}

	t.Run("a new key replaces the old one", func(t *testing.T) {
		secondKey := generateKey(t, bunhost, "/root/second_key", "second")
		if stdout, stderr, code := runSetup(t, bunhost, secondKey); code != 0 {
			t.Fatalf("setup exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		want := `command="/usr/local/sbin/bunhost-backup-gate",restrict ` + secondKey + "\n"
		if got := authorizedKeys(t, bunhost); got != want {
			t.Errorf("authorized_keys = %q, want %q", got, want)
		}
	})
}

func TestSetupMissingPrereq(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	pubkey := generateKey(t, bunhost, "/root/test_key", "test")
	bunhost.CopyIn(t, "../deployments/bunhost", bunhostScripts)

	// A PATH of symlinks to every system command except sqlite3 hides it without
	// touching the real binary.
	bunhost.MustExec(t, "sh", "-c", `mkdir /tmp/nosqlite
for f in /usr/local/sbin/* /usr/local/bin/* /usr/sbin/* /usr/bin/*; do
    [ "$(basename "$f")" = sqlite3 ] || ln -sf "$f" /tmp/nosqlite/
done`)
	_, stderr, code := bunhost.Exec(t, "env", "PATH=/tmp/nosqlite", "SCRIPT_DIR="+bunhostScripts,
		"/usr/bin/bash", bunhostScripts+"/setup.sh", pubkey)
	if code == 0 {
		t.Fatal("setup exited 0 with sqlite3 missing")
	}
	if !strings.Contains(stderr, "sqlite3") {
		t.Errorf("stderr = %q, want it to name sqlite3", stderr)
	}
	if _, _, code := bunhost.Exec(t, "id", "bunhost-backup"); code == 0 {
		t.Error("setup created the user despite the missing prerequisite")
	}
}

func TestSetupRejectsBadKey(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	pubkey := generateKey(t, bunhost, "/root/test_key", "test")
	SetupBunhost(t, bunhost, pubkey)
	before := authorizedKeys(t, bunhost)

	bad := map[string]string{
		"none":         "",
		"garbage":      "not a key",
		"extra line":   pubkey + "\n" + pubkey,
		"with options": `command="/bin/sh" ` + pubkey,
	}
	for name, key := range bad {
		t.Run(name, func(t *testing.T) {
			_, stderr, code := runSetup(t, bunhost, key)
			if code == 0 {
				t.Fatalf("setup accepted key %q", key)
			}
			if !strings.Contains(stderr, "error:") {
				t.Errorf("stderr = %q, want an error", stderr)
			}
			if got := authorizedKeys(t, bunhost); got != before {
				t.Errorf("authorized_keys changed to %q", got)
			}
		})
	}
}

func TestSetupRequiresVersionToDownload(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	pubkey := generateKey(t, bunhost, "/root/test_key", "test")
	bunhost.CopyIn(t, "../deployments/bunhost", bunhostScripts)

	_, stderr, code := bunhost.Exec(t, "bash", bunhostScripts+"/setup.sh", pubkey)
	if code == 0 || !strings.Contains(stderr, "VERSION") {
		t.Errorf("setup without SCRIPT_DIR or VERSION: exit %d, stderr %q; want a VERSION error", code, stderr)
	}
}

// sshFromBunpi runs ssh on bunpi to bunhost (as bunhost-backup, per connectBunpi's config).
func sshFromBunpi(t *testing.T, bunpi Container, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	return bunpi.Exec(t, append([]string{"ssh"}, args...)...)
}

func TestGateRefuses(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	bunpi := StartBunpi(t, net, "bunpi")
	SetupBunhost(t, bunhost, connectBunpi(t, bunpi))

	refused := map[string][]string{
		"id":                       {"bunhost", "id"},
		"shell":                    {"bunhost", "sh"},
		"docker":                   {"bunhost", "docker", "ps"},
		"no command":               {"-t", "bunhost"},
		"prepare with args":        {"bunhost", "prepare", "--now"},
		"prepare then newline":     {"bunhost", "prepare\nid"},
		"rsync receiver":           {"bunhost", "rsync", "--server", "-logDtpre.iLsfxCIvu", ".", "."},
		"rsync sender, no args":    {"bunhost", "rsync --server --sender"},
		"rsync sender and newline": {"bunhost", "rsync --server --sender -e.iLsfxCIvu . .\nid"},
	}
	for name, args := range refused {
		t.Run(name, func(t *testing.T) {
			_, stderr, code := sshFromBunpi(t, bunpi, args...)
			if code == 0 {
				t.Fatalf("ssh %q exited 0", args)
			}
			if !strings.Contains(stderr, "bunhost-backup-gate: refused:") {
				t.Errorf("ssh %q stderr = %q, want a gate refusal", args, stderr)
			}
		})
	}

	t.Run("rsync push", func(t *testing.T) {
		bunpi.MustExec(t, "sh", "-c", "echo hi > /tmp/pushed")
		_, stderr, code := bunpi.Exec(t, "rsync", "/tmp/pushed", "bunhost:")
		if code == 0 || !strings.Contains(stderr, "bunhost-backup-gate: refused: rsync --server ") {
			t.Errorf("rsync push: exit %d, stderr %q; want a gate refusal", code, stderr)
		}
		if _, _, code := bunhost.Exec(t, "test", "-e", "/var/lib/bunhost-backup/staging/pushed"); code == 0 {
			t.Error("pushed file landed in staging")
		}
	})

	t.Run("rsync outside staging", func(t *testing.T) {
		bunhost.MustExec(t, "sh", "-c", "echo secret > /var/lib/bunhost-backup/outside")
		// rrsync, behind the gate, is what rejects the path.
		_, stderr, code := bunpi.Exec(t, "rsync", "-a", "bunhost:../", "/tmp/escape/")
		if code == 0 || !strings.Contains(stderr, "do not use ..") {
			t.Errorf("rsync ../: exit %d, stderr %q; want rrsync's refusal", code, stderr)
		}
		if out, _, code := bunpi.Exec(t, "find", "/tmp/escape", "-name", "outside"); code == 0 && out != "" {
			t.Errorf("pulled a file from outside staging: %s", out)
		}
	})
}

func TestGateAllowsPull(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	bunpi := StartBunpi(t, net, "bunpi")
	SetupBunhost(t, bunhost, connectBunpi(t, bunpi))

	bunhost.MustExec(t, "sh", "-c", `echo data > /var/lib/bunhost-backup/staging/x
chown 1000:1000 /var/lib/bunhost-backup/staging/x
chmod 0640 /var/lib/bunhost-backup/staging/x`)

	bunpi.MustExec(t, "rsync", "-a", "--numeric-ids", "bunhost:", "/tmp/pull/")
	if got := bunpi.MustExec(t, "cat", "/tmp/pull/x"); got != "data\n" {
		t.Errorf("pulled x = %q, want %q", got, "data\n")
	}
	// bunpi has no uid 1000, so compare numeric ids.
	if got := strings.TrimSpace(bunpi.MustExec(t, "stat", "-c", "%a %u:%g", "/tmp/pull/x")); got != "640 1000:1000" {
		t.Errorf("pulled x stat = %q, want %q", got, "640 1000:1000")
	}

	t.Run("prepare reaches the prepare script", func(t *testing.T) {
		// With no containers prepare fails on its own, which proves the gate ran it.
		_, stderr, code := sshFromBunpi(t, bunpi, "bunhost", "prepare")
		if code == 0 || !strings.Contains(stderr, "prepare: error: no containers found") {
			t.Errorf("ssh prepare: exit %d, stderr %q; want prepare's own error", code, stderr)
		}
	})
}

func TestUninstall(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	pubkey := generateKey(t, bunhost, "/root/test_key", "test")
	SetupBunhost(t, bunhost, pubkey)

	if stdout, stderr, code := bunhost.Exec(t, "bash", bunhostScripts+"/uninstall.sh"); code != 0 || stderr != "" {
		t.Fatalf("uninstall exit %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}

	if _, _, code := bunhost.Exec(t, "id", "bunhost-backup"); code == 0 {
		t.Error("user bunhost-backup still exists")
	}
	for _, path := range []string{
		"/home/bunhost-backup",
		"/etc/sudoers.d/bunhost-backup",
		"/usr/local/sbin/bunhost-backup-gate",
		"/usr/local/sbin/bunhost-backup-prepare",
		"/var/lib/bunhost-backup",
	} {
		if _, _, code := bunhost.Exec(t, "test", "-e", path); code == 0 {
			t.Errorf("%s still exists", path)
		}
	}
	bunhost.MustExec(t, "visudo", "-c")

	t.Run("second uninstall is a no-op", func(t *testing.T) {
		bunhost.MustExec(t, "bash", bunhostScripts+"/uninstall.sh")
	})
}
