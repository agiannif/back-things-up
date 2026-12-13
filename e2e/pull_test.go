//go:build it

package e2e

import (
	"strings"
	"testing"
)

// startPull starts the pull unit on the Pi and returns its exit code and output.log.
func startPull(t *testing.T, pi Container) (code int, output string) {
	t.Helper()
	_, _, code = pi.Exec(t, "systemctl", "start", pullUnit)
	return code, pi.MustExec(t, "cat", pullOutputLog)
}

// pullPi starts a Pi with the binary and the pull unit installed.
func pullPi(t *testing.T, net string) Container {
	t.Helper()
	pi := StartPi(t, net, "pi")
	InstallBinary(t, pi)
	return pi
}

func TestPullUnitPassesSelfCheck(t *testing.T) {
	RequireImages(t)
	pi := pullPi(t, NewNetwork(t))
	// Nothing listens on the Pi's own ssh port, so rsync fails once the self-check passes.
	writeConfigUnpinned(t, pi, "127.0.0.1")

	code, output := startPull(t, pi)
	if code == 0 {
		t.Fatalf("pull unit succeeded against an unreachable host\noutput.log:\n%s", output)
	}
	if strings.Contains(output, "sandbox not enforced") {
		t.Fatalf("self-check tripped inside the unit:\n%s", output)
	}
	if !strings.Contains(output, "Connection refused") || !strings.Contains(output, "rsync exited") {
		t.Errorf("output.log = %q, want ssh's connection error and rsync's failure", output)
	}
	if out := pi.MustExec(t, "ls", "-A", piStateDir+"/repo"); out != "" {
		t.Errorf("repo holds %q after the pull, want it untouched", out)
	}

	t.Run("systemd-analyze security", func(t *testing.T) {
		out := pi.MustExec(t, "systemd-analyze", "security", "--no-pager", pullUnit)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		t.Logf("systemd-analyze security %s: %s", pullUnit, lines[len(lines)-1])
	})
}

// dropInPullUnit replaces the Pi's drop-in for the pull unit with service, then reloads.
func dropInPullUnit(t *testing.T, pi Container, service string) {
	t.Helper()
	pi.MustExec(t, "install", "-d", "/etc/systemd/system/"+pullUnit+".d")
	pi.MustExec(t, "sh", "-c", `printf '[Service]\n%s' "$1" > "$0"`,
		"/etc/systemd/system/"+pullUnit+".d/test.conf", service)
	pi.MustExec(t, "systemctl", "daemon-reload")
}

func TestPullUnitSelfCheckTrips(t *testing.T) {
	RequireImages(t)
	pi := pullPi(t, NewNetwork(t))
	writeConfigUnpinned(t, pi, "127.0.0.1")

	// ProtectSystem=strict still keeps the repo read-only once InaccessiblePaths is gone,
	// so only the password is reachable until the repo is also made writable.
	cases := []struct {
		name    string
		service string
		want    []string
	}{
		{"without InaccessiblePaths", "InaccessiblePaths=\n",
			[]string{"password file " + piConfigDir + "/restic-password is readable"}},
		{"with the repo writable too", "InaccessiblePaths=\nReadWritePaths=" + piStateDir + "/repo\n",
			[]string{"password file " + piConfigDir + "/restic-password is readable", "repo " + piStateDir + "/repo is writable"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dropInPullUnit(t, pi, c.service)
			code, output := startPull(t, pi)
			if code == 0 {
				t.Fatalf("weakened pull unit succeeded\noutput.log:\n%s", output)
			}
			if want := "sandbox not enforced: " + strings.Join(c.want, ", ") + "\n"; output != want {
				t.Errorf("output.log = %q, want %q", output, want)
			}
			if out := pi.MustExec(t, "ls", "-A", piStateDir+"/repo"); out != "" {
				t.Errorf("self-check left %q in repo, want no probe artifacts", out)
			}
		})
	}
}

// TestPullUnitBlocksEscapes swaps the pull unit's command for scripts that try to leave
// the sandbox the way code running as root inside rsync's receiver could. Each script
// prints ESCAPED when an attempt works and "attempted" once it has tried everything.
func TestPullUnitBlocksEscapes(t *testing.T) {
	RequireImages(t)
	pi := pullPi(t, NewNetwork(t))
	writeConfigUnpinned(t, pi, "127.0.0.1")
	password := strings.TrimSpace(pi.MustExec(t, "cat", piConfigDir+"/restic-password"))
	// Outside the sandbox this unit would leave a marker no sandboxed process can write.
	writeUnit(t, pi, "btu-escape.service", `[Service]
Type=oneshot
ExecStart=/usr/bin/touch /var/lib/back-things-up/escaped
`)
	escaped := piStateDir + "/escaped"
	// A snapshot that restore has put back on the Pi, which holds the server's secrets.
	pi.MustExec(t, "sh", "-c", `install -d -m 700 "$0" && echo restored > "$0/secret"`, piStateDir+"/restore/snapshot")

	attempts := map[string]string{
		"systemd private socket": `
systemctl start btu-escape.service && echo ESCAPED`,
		"unmount the sandbox": `
umount /etc/back-things-up/restic-password
cat /etc/back-things-up/restic-password
umount /var/lib/back-things-up/repo
touch /var/lib/back-things-up/repo/escaped && echo ESCAPED
mount -o remount,bind,rw / && touch /var/lib/back-things-up/escaped && echo ESCAPED`,
		"read a snapshot being restored": `
cat /var/lib/back-things-up/restore/snapshot/secret && echo ESCAPED`,
		// Rootless podman already mounts /proc/sys read-only, so this attempt cannot work
		// here even without ProtectKernelTunables; it guards hosts where it could.
		"kernel tunables": `
pattern=$(cat /proc/sys/kernel/core_pattern)
printf '%s\n' "$pattern" > /proc/sys/kernel/core_pattern && echo ESCAPED`,
	}
	for name, attempt := range attempts {
		t.Run(name, func(t *testing.T) {
			pi.MustExec(t, "rm", "-f", escaped, piStateDir+"/repo/escaped")
			pi.MustExec(t, "sh", "-c", `printf '#!/bin/sh\n%s\necho attempted\n' "$1" > "$0" && chmod 755 "$0"`,
				"/usr/local/bin/btu-escape", attempt)
			dropInPullUnit(t, pi, "ExecStart=\nExecStart=/usr/local/bin/btu-escape\n")
			_, output := startPull(t, pi)
			if !strings.Contains(output, "attempted") {
				t.Fatalf("escape script did not finish\noutput.log:\n%s", output)
			}
			if strings.Contains(output, "ESCAPED") || strings.Contains(output, password) {
				t.Errorf("escape worked\noutput.log:\n%s", output)
			}
			for _, marker := range []string{escaped, piStateDir + "/repo/escaped"} {
				if _, _, code := pi.Exec(t, "test", "-e", marker); code == 0 {
					t.Errorf("%s exists: the sandbox was escaped", marker)
				}
			}
		})
	}
}

func TestPullUnitMirrorsStaging(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	pi := pullPi(t, net)
	SetupServer(t, server, WriteConfig(t, pi, "server"))
	StartFixture(t, server)

	prepare := func() {
		t.Helper()
		pi.MustExec(t, "ssh", "-F", "/dev/null", "-i", piConfigDir+"/id_ed25519",
			"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
			"-o", "UserKnownHostsFile="+piConfigDir+"/known_hosts",
			"back-things-up@server", "prepare")
	}
	prepare()
	mirror := piStateDir + "/mirror"
	pi.MustExec(t, "touch", mirror+"/stale")

	if code, output := startPull(t, pi); code != 0 {
		t.Fatalf("pull unit failed\noutput.log:\n%s", output)
	}
	for _, path := range []string{
		"/binds" + FixtureDir + "/compose.yml",
		"/binds" + FixtureDir + "/data/writer/photo one.jpg",
		"/binds" + FixtureDir + "/data/writer/my album/a.txt",
		"/volumes/myapp_certs/cert.pem",
		"/meta/info.env",
	} {
		if _, _, code := pi.Exec(t, "test", "-f", mirror+path); code != 0 {
			t.Errorf("%s not mirrored", path)
		}
	}
	// deploy owns the fixture checkout; the Pi has no uid 1000, so ids must arrive unmapped.
	if got := statOf(t, pi, "%u:%g", mirror+"/binds"+FixtureDir+"/data/writer/photo one.jpg"); got != "1000:1000" {
		t.Errorf("mirrored photo owner = %s, want numeric 1000:1000", got)
	}
	// The capability bounding set must still let rsync keep owners, modes, and times.
	for _, path := range []string{
		"/binds" + FixtureDir + "/data/writer/photo one.jpg",
		"/binds" + FixtureDir + "/data/writer/my album",
		"/binds" + FixtureDir + "/compose.yml",
		"/volumes/myapp_certs",
	} {
		const format = "%a %u:%g %Y"
		if got, want := statOf(t, pi, format, mirror+path), statOf(t, server, format, stagingDir+path); got != want {
			t.Errorf("mirrored %s mode/owner/mtime = %q, staged %q", path, got, want)
		}
	}
	if _, _, code := pi.Exec(t, "test", "-e", mirror+"/stale"); code == 0 {
		t.Error("stale mirror file survived the pull, want --delete to remove it")
	}

	t.Run("keeps setuid and setgid bits", func(t *testing.T) {
		dir, file := FixtureDir+"/data/writer/shared", FixtureDir+"/data/writer/setuid"
		server.MustExec(t, "install", "-d", "-m", "2775", "-o", "deploy", "-g", "deploy", dir)
		server.MustExec(t, "install", "-m", "4755", "-o", "deploy", "-g", "deploy", "/dev/null", file)
		t.Cleanup(func() { server.MustExec(t, "rm", "-rf", dir, file) })
		prepare()
		if code, output := startPull(t, pi); code != 0 {
			t.Fatalf("pull unit failed\noutput.log:\n%s", output)
		}
		for path, mode := range map[string]string{dir: "2775", file: "4755"} {
			staged := statOf(t, server, "%a %u:%g", stagingDir+"/binds"+path)
			if want := mode + " 1000:1000"; staged != want {
				t.Fatalf("staged %s = %q, want %q", path, staged, want)
			}
			if got := statOf(t, pi, "%a %u:%g", mirror+"/binds"+path); got != staged {
				t.Errorf("mirrored %s = %q, want %q", path, got, staged)
			}
		}
	})
}

// TestPullUnitOutputFollowsSymlink records what systemd does when output.log is a
// symlink as the unit starts: it is why StartPullUnit removes output.log first, since
// the unit itself can leave one there.
func TestPullUnitOutputFollowsSymlink(t *testing.T) {
	RequireImages(t)
	pi := pullPi(t, NewNetwork(t))
	writeConfigUnpinned(t, pi, "127.0.0.1")
	const sentinel = "/root/sentinel"
	pi.MustExec(t, "sh", "-c", `printf 'sentinel\n' > "$0" && ln -sf "$0" "$1"`, sentinel, pullOutputLog)

	startPull(t, pi)
	got := pi.MustExec(t, "cat", sentinel)
	kind := statOf(t, pi, "%F", pullOutputLog)
	t.Logf("after systemctl start with output.log -> %s: output.log is a %s, %s holds %q", sentinel, kind, sentinel, got)
	if kind != "symbolic link" || strings.Contains(got, "sentinel") || !strings.Contains(got, "rsync exited") {
		t.Errorf("want systemd to truncate the link's target and write the unit's output there")
	}
}
