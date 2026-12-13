//go:build it

package e2e

import (
	"strings"
	"testing"
)

// startPull starts the pull unit on bunpi and returns its exit code and output.log.
func startPull(t *testing.T, bunpi Container) (code int, output string) {
	t.Helper()
	_, _, code = bunpi.Exec(t, "systemctl", "start", pullUnit)
	return code, bunpi.MustExec(t, "cat", pullOutputLog)
}

// pullBunpi starts a bunpi with the binary and the pull unit installed.
func pullBunpi(t *testing.T, net string) Container {
	t.Helper()
	bunpi := StartBunpi(t, net, "bunpi")
	InstallBinary(t, bunpi)
	return bunpi
}

func TestPullUnitPassesSelfCheck(t *testing.T) {
	RequireImages(t)
	bunpi := pullBunpi(t, NewNetwork(t))
	// Nothing listens on bunpi's own ssh port, so rsync fails once the self-check passes.
	writeConfigUnpinned(t, bunpi, "127.0.0.1")

	code, output := startPull(t, bunpi)
	if code == 0 {
		t.Fatalf("pull unit succeeded against an unreachable host\noutput.log:\n%s", output)
	}
	if strings.Contains(output, "sandbox not enforced") {
		t.Fatalf("self-check tripped inside the unit:\n%s", output)
	}
	if !strings.Contains(output, "Connection refused") || !strings.Contains(output, "rsync exited") {
		t.Errorf("output.log = %q, want ssh's connection error and rsync's failure", output)
	}
	if out := bunpi.MustExec(t, "ls", "-A", bunpiStateDir+"/repo"); out != "" {
		t.Errorf("repo holds %q after the pull, want it untouched", out)
	}

	t.Run("systemd-analyze security", func(t *testing.T) {
		out := bunpi.MustExec(t, "systemd-analyze", "security", "--no-pager", pullUnit)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		t.Logf("systemd-analyze security %s: %s", pullUnit, lines[len(lines)-1])
	})
}

// dropInPullUnit replaces bunpi's drop-in for the pull unit with service, then reloads.
func dropInPullUnit(t *testing.T, bunpi Container, service string) {
	t.Helper()
	bunpi.MustExec(t, "install", "-d", "/etc/systemd/system/"+pullUnit+".d")
	bunpi.MustExec(t, "sh", "-c", `printf '[Service]\n%s' "$1" > "$0"`,
		"/etc/systemd/system/"+pullUnit+".d/test.conf", service)
	bunpi.MustExec(t, "systemctl", "daemon-reload")
}

func TestPullUnitSelfCheckTrips(t *testing.T) {
	RequireImages(t)
	bunpi := pullBunpi(t, NewNetwork(t))
	writeConfigUnpinned(t, bunpi, "127.0.0.1")

	// ProtectSystem=strict still keeps the repo read-only once InaccessiblePaths is gone,
	// so only the password is reachable until the repo is also made writable.
	cases := []struct {
		name    string
		service string
		want    []string
	}{
		{"without InaccessiblePaths", "InaccessiblePaths=\n",
			[]string{"password file " + bunpiConfigDir + "/restic-password is readable"}},
		{"with the repo writable too", "InaccessiblePaths=\nReadWritePaths=" + bunpiStateDir + "/repo\n",
			[]string{"password file " + bunpiConfigDir + "/restic-password is readable", "repo " + bunpiStateDir + "/repo is writable"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dropInPullUnit(t, bunpi, c.service)
			code, output := startPull(t, bunpi)
			if code == 0 {
				t.Fatalf("weakened pull unit succeeded\noutput.log:\n%s", output)
			}
			if want := "sandbox not enforced: " + strings.Join(c.want, ", ") + "\n"; output != want {
				t.Errorf("output.log = %q, want %q", output, want)
			}
			if out := bunpi.MustExec(t, "ls", "-A", bunpiStateDir+"/repo"); out != "" {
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
	bunpi := pullBunpi(t, NewNetwork(t))
	writeConfigUnpinned(t, bunpi, "127.0.0.1")
	password := strings.TrimSpace(bunpi.MustExec(t, "cat", bunpiConfigDir+"/restic-password"))
	// Outside the sandbox this unit would leave a marker no sandboxed process can write.
	writeUnit(t, bunpi, "bhb-escape.service", `[Service]
Type=oneshot
ExecStart=/usr/bin/touch /var/lib/bunhost-backup/escaped
`)
	escaped := bunpiStateDir + "/escaped"
	// A snapshot that restore has put back on bunpi, which holds bunhost's secrets.
	bunpi.MustExec(t, "sh", "-c", `install -d -m 700 "$0" && echo restored > "$0/secret"`, bunpiStateDir+"/restore/snapshot")

	attempts := map[string]string{
		"systemd private socket": `
systemctl start bhb-escape.service && echo ESCAPED`,
		"unmount the sandbox": `
umount /etc/bunhost-backup/restic-password
cat /etc/bunhost-backup/restic-password
umount /var/lib/bunhost-backup/repo
touch /var/lib/bunhost-backup/repo/escaped && echo ESCAPED
mount -o remount,bind,rw / && touch /var/lib/bunhost-backup/escaped && echo ESCAPED`,
		"read a snapshot being restored": `
cat /var/lib/bunhost-backup/restore/snapshot/secret && echo ESCAPED`,
		// Rootless podman already mounts /proc/sys read-only, so this attempt cannot work
		// here even without ProtectKernelTunables; it guards hosts where it could.
		"kernel tunables": `
pattern=$(cat /proc/sys/kernel/core_pattern)
printf '%s\n' "$pattern" > /proc/sys/kernel/core_pattern && echo ESCAPED`,
	}
	for name, attempt := range attempts {
		t.Run(name, func(t *testing.T) {
			bunpi.MustExec(t, "rm", "-f", escaped, bunpiStateDir+"/repo/escaped")
			bunpi.MustExec(t, "sh", "-c", `printf '#!/bin/sh\n%s\necho attempted\n' "$1" > "$0" && chmod 755 "$0"`,
				"/usr/local/bin/bhb-escape", attempt)
			dropInPullUnit(t, bunpi, "ExecStart=\nExecStart=/usr/local/bin/bhb-escape\n")
			_, output := startPull(t, bunpi)
			if !strings.Contains(output, "attempted") {
				t.Fatalf("escape script did not finish\noutput.log:\n%s", output)
			}
			if strings.Contains(output, "ESCAPED") || strings.Contains(output, password) {
				t.Errorf("escape worked\noutput.log:\n%s", output)
			}
			for _, marker := range []string{escaped, bunpiStateDir + "/repo/escaped"} {
				if _, _, code := bunpi.Exec(t, "test", "-e", marker); code == 0 {
					t.Errorf("%s exists: the sandbox was escaped", marker)
				}
			}
		})
	}
}

func TestPullUnitMirrorsStaging(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	bunpi := pullBunpi(t, net)
	SetupBunhost(t, bunhost, WriteConfig(t, bunpi, "bunhost"))
	StartFixture(t, bunhost)

	prepare := func() {
		t.Helper()
		bunpi.MustExec(t, "ssh", "-F", "/dev/null", "-i", bunpiConfigDir+"/id_ed25519",
			"-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
			"-o", "UserKnownHostsFile="+bunpiConfigDir+"/known_hosts",
			"bunhost-backup@bunhost", "prepare")
	}
	prepare()
	mirror := bunpiStateDir + "/mirror"
	bunpi.MustExec(t, "touch", mirror+"/stale")

	if code, output := startPull(t, bunpi); code != 0 {
		t.Fatalf("pull unit failed\noutput.log:\n%s", output)
	}
	for _, path := range []string{
		"/binds" + FixtureDir + "/compose.yml",
		"/binds" + FixtureDir + "/data/writer/photo one.jpg",
		"/binds" + FixtureDir + "/data/writer/my album/a.txt",
		"/volumes/web-hosting_certs/cert.pem",
		"/meta/info.env",
	} {
		if _, _, code := bunpi.Exec(t, "test", "-f", mirror+path); code != 0 {
			t.Errorf("%s not mirrored", path)
		}
	}
	// xa owns the fixture checkout; bunpi has no uid 1000, so ids must arrive unmapped.
	if got := statOf(t, bunpi, "%u:%g", mirror+"/binds"+FixtureDir+"/data/writer/photo one.jpg"); got != "1000:1000" {
		t.Errorf("mirrored photo owner = %s, want numeric 1000:1000", got)
	}
	// The capability bounding set must still let rsync keep owners, modes, and times.
	for _, path := range []string{
		"/binds" + FixtureDir + "/data/writer/photo one.jpg",
		"/binds" + FixtureDir + "/data/writer/my album",
		"/binds" + FixtureDir + "/compose.yml",
		"/volumes/web-hosting_certs",
	} {
		const format = "%a %u:%g %Y"
		if got, want := statOf(t, bunpi, format, mirror+path), statOf(t, bunhost, format, stagingDir+path); got != want {
			t.Errorf("mirrored %s mode/owner/mtime = %q, staged %q", path, got, want)
		}
	}
	if _, _, code := bunpi.Exec(t, "test", "-e", mirror+"/stale"); code == 0 {
		t.Error("stale mirror file survived the pull, want --delete to remove it")
	}

	t.Run("keeps setuid and setgid bits", func(t *testing.T) {
		dir, file := FixtureDir+"/data/writer/shared", FixtureDir+"/data/writer/setuid"
		bunhost.MustExec(t, "install", "-d", "-m", "2775", "-o", "xa", "-g", "xa", dir)
		bunhost.MustExec(t, "install", "-m", "4755", "-o", "xa", "-g", "xa", "/dev/null", file)
		t.Cleanup(func() { bunhost.MustExec(t, "rm", "-rf", dir, file) })
		prepare()
		if code, output := startPull(t, bunpi); code != 0 {
			t.Fatalf("pull unit failed\noutput.log:\n%s", output)
		}
		for path, mode := range map[string]string{dir: "2775", file: "4755"} {
			staged := statOf(t, bunhost, "%a %u:%g", stagingDir+"/binds"+path)
			if want := mode + " 1000:1000"; staged != want {
				t.Fatalf("staged %s = %q, want %q", path, staged, want)
			}
			if got := statOf(t, bunpi, "%a %u:%g", mirror+"/binds"+path); got != staged {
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
	bunpi := pullBunpi(t, NewNetwork(t))
	writeConfigUnpinned(t, bunpi, "127.0.0.1")
	const sentinel = "/root/sentinel"
	bunpi.MustExec(t, "sh", "-c", `printf 'sentinel\n' > "$0" && ln -sf "$0" "$1"`, sentinel, pullOutputLog)

	startPull(t, bunpi)
	got := bunpi.MustExec(t, "cat", sentinel)
	kind := statOf(t, bunpi, "%F", pullOutputLog)
	t.Logf("after systemctl start with output.log -> %s: output.log is a %s, %s holds %q", sentinel, kind, sentinel, got)
	if kind != "symbolic link" || strings.Contains(got, "sentinel") || !strings.Contains(got, "rsync exited") {
		t.Errorf("want systemd to truncate the link's target and write the unit's output there")
	}
}
