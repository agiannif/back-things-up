//go:build it

package e2e

import (
	"slices"
	"strings"
	"testing"
)

// Where the IT puts deployments/native and the built binary inside the Pi.
const (
	nativeScripts = "/root/native"
	localBinary   = "/root/btu"
)

var (
	installedUnits = []string{
		"back-things-up.service", "back-things-up.timer",
		"back-things-up-check.service", "back-things-up-check.timer", pullUnit,
	}
	installedTimers = []string{"back-things-up.timer", "back-things-up-check.timer"}
)

// copyInstallFiles copies deployments/native and a freshly built binary into the Pi.
func copyInstallFiles(t *testing.T, pi Container) {
	t.Helper()
	pi.CopyIn(t, "../deployments/native", nativeScripts)
	pi.CopyIn(t, buildBinary(t), localBinary)
}

// runInstall runs the copied-in install.sh from local files and returns its result.
func runInstall(t *testing.T, pi Container) (stdout, stderr string, code int) {
	t.Helper()
	return pi.Exec(t, "env", "BINARY="+localBinary,
		"CONFIG_EXAMPLE="+nativeScripts+"/config.example.toml", "UNIT_DIR="+nativeScripts,
		"RESTIC_BINARY=/opt/restic-release/restic", "bash", nativeScripts+"/install.sh")
}

// mustInstall runs install.sh and fails the test unless it exits 0 with nothing on
// stderr. It returns the install's output.
func mustInstall(t *testing.T, pi Container) string {
	t.Helper()
	stdout, stderr, code := runInstall(t, pi)
	if code != 0 || stderr != "" {
		t.Fatalf("install: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	return stdout
}

// installedPi starts a Pi and installs back-things-up with install.sh.
func installedPi(t *testing.T, net string) (Container, string) {
	t.Helper()
	pi := StartPi(t, net, "pi")
	copyInstallFiles(t, pi)
	return pi, mustInstall(t, pi)
}

// isEnabled returns systemctl is-enabled's answer for unit.
func isEnabled(t *testing.T, pi Container, unit string) string {
	t.Helper()
	stdout, _, _ := pi.Exec(t, "systemctl", "is-enabled", unit)
	return strings.TrimSpace(stdout)
}

func TestInstallFresh(t *testing.T) {
	RequireImages(t)
	pi, output := installedPi(t, NewNetwork(t))

	assertStat(t, pi, piConfigDir, "700 root:root")
	assertStat(t, pi, piConfigDir+"/id_ed25519", "600 root:root")
	assertStat(t, pi, piConfigDir+"/restic-password", "600 root:root")
	assertStat(t, pi, piConfigDir+"/config.toml", "600 root:root")
	assertStat(t, pi, "/usr/local/bin/btu", "755 root:root")
	assertStat(t, pi, "/usr/local/lib/back-things-up/restic", "755 root:root")
	for _, dir := range []string{"", "/repo", "/mirror", "/pull", "/restore"} {
		assertStat(t, pi, piStateDir+dir, "700 root:root")
	}
	for _, unit := range installedUnits {
		assertStat(t, pi, "/etc/systemd/system/"+unit, "644 root:root")
	}
	// The Pi has no RTC, so snapshot times and the timers wait for time sync; a large
	// pull, backup or check can outlast systemd's default start timeout.
	for _, unit := range []string{"back-things-up.service", "back-things-up-check.service"} {
		props := map[string]string{}
		for _, line := range strings.Split(pi.MustExec(t, "systemctl", "show", "-p", "TimeoutStartUSec", "-p", "Wants", "-p", "After", unit), "\n") {
			if key, value, ok := strings.Cut(line, "="); ok {
				props[key] = value
			}
		}
		if props["TimeoutStartUSec"] != "4h" {
			t.Errorf("%s TimeoutStartUSec = %q, want 4h", unit, props["TimeoutStartUSec"])
		}
		for _, key := range []string{"Wants", "After"} {
			if !slices.Contains(strings.Fields(props[key]), "time-sync.target") {
				t.Errorf("%s %s = %q, want time-sync.target", unit, key, props[key])
			}
		}
	}

	if config, example := pi.MustExec(t, "cat", piConfigDir+"/config.toml"),
		pi.MustExec(t, "cat", nativeScripts+"/config.example.toml"); config != example {
		t.Errorf("config.toml = %q, want the example", config)
	}
	if password := strings.TrimSpace(pi.MustExec(t, "cat", piConfigDir+"/restic-password")); len(password) != 44 {
		t.Errorf("restic password %q, want 32 random bytes in base64", password)
	}
	if version := pi.MustExec(t, "/usr/local/lib/back-things-up/restic", "version"); !strings.HasPrefix(version, "restic 0.20.0 ") {
		t.Errorf("installed restic version = %q, want 0.20.0", version)
	}
	pubkey := strings.TrimSpace(pi.MustExec(t, "cat", piConfigDir+"/id_ed25519.pub"))
	if !strings.HasSuffix(pubkey, " back-things-up") {
		t.Errorf("public key = %q, want comment back-things-up", pubkey)
	}
	for _, want := range []string{
		pubkey,
		`| sudo VERSION=<tag> bash -s -- "` + pubkey + `"`,
		"ssh-keyscan -t ed25519 <server> > /etc/back-things-up/known_hosts",
		"ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub",
		"sudo cat /etc/back-things-up/restic-password",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("install output lacks %q:\n%s", want, output)
		}
	}
	for _, timer := range installedTimers {
		if got := isEnabled(t, pi, timer); got != "disabled" {
			t.Errorf("%s is %q, want disabled until the host is set and pinned", timer, got)
		}
	}
}

func TestInstallKeepsSecrets(t *testing.T) {
	RequireImages(t)
	pi, _ := installedPi(t, NewNetwork(t))
	pi.MustExec(t, "sh", "-c", `echo '# edited' >> "$0"`, piConfigDir+"/config.toml")
	kept := []string{"id_ed25519", "id_ed25519.pub", "restic-password", "config.toml"}
	contents := func() map[string]string {
		m := map[string]string{}
		for _, f := range kept {
			m[f] = pi.MustExec(t, "cat", piConfigDir+"/"+f)
		}
		return m
	}
	before := contents()
	resticInode := statOf(t, pi, "%i", "/usr/local/lib/back-things-up/restic")

	mustInstall(t, pi)

	after := contents()
	for _, f := range kept {
		if after[f] != before[f] {
			t.Errorf("%s changed by the second install", f)
		}
	}
	if inode := statOf(t, pi, "%i", "/usr/local/lib/back-things-up/restic"); inode != resticInode {
		t.Error("restic reinstalled although the installed version matches")
	}
}

func TestInstallMissingPrereq(t *testing.T) {
	RequireImages(t)
	pi := StartPi(t, NewNetwork(t), "pi")
	copyInstallFiles(t, pi)

	// A PATH of symlinks to every system command except rsync and ssh-keygen hides them
	// without touching the real binaries.
	pi.MustExec(t, "sh", "-c", `mkdir /tmp/hidden
for f in /usr/local/sbin/* /usr/local/bin/* /usr/sbin/* /usr/bin/*; do
    case "$(basename "$f")" in rsync|ssh-keygen) ;; *) ln -sf "$f" /tmp/hidden/ ;; esac
done`)
	_, stderr, code := pi.Exec(t, "env", "PATH=/tmp/hidden", "BINARY="+localBinary,
		"CONFIG_EXAMPLE="+nativeScripts+"/config.example.toml", "UNIT_DIR="+nativeScripts,
		"RESTIC_BINARY=/opt/restic-release/restic", "/usr/bin/bash", nativeScripts+"/install.sh")
	if code == 0 {
		t.Fatal("install exited 0 with rsync and ssh-keygen missing")
	}
	if !strings.Contains(stderr, "missing prerequisites: rsync ssh-keygen") {
		t.Errorf("stderr = %q, want it to name rsync and ssh-keygen", stderr)
	}
	if _, _, code := pi.Exec(t, "test", "-e", piConfigDir); code == 0 {
		t.Error("install created the config dir despite the missing prerequisites")
	}
}

func TestInstallEnablesTimers(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	server := StartServer(t, net, "server")
	pi, _ := installedPi(t, net)
	SetupServer(t, server, strings.TrimSpace(pi.MustExec(t, "cat", piConfigDir+"/id_ed25519.pub")))
	StartFixture(t, server)

	pi.MustExec(t, "sed", "-i", `s/^host = "server.example.com"/host = "server"/`, piConfigDir+"/config.toml")
	output := mustInstall(t, pi)
	if !strings.Contains(output, "ssh-keyscan") {
		t.Errorf("install with known_hosts missing should still print next steps:\n%s", output)
	}
	if got := isEnabled(t, pi, "back-things-up.timer"); got != "disabled" {
		t.Errorf("timer is %q with known_hosts missing, want disabled", got)
	}

	pi.MustExec(t, "sh", "-c", `ssh-keyscan -q -t ed25519 server > "$0"`, piConfigDir+"/known_hosts")
	output = mustInstall(t, pi)
	if strings.Contains(output, "Next steps") {
		t.Errorf("install with host set and pinned still prints next steps:\n%s", output)
	}
	for _, timer := range installedTimers {
		if got := isEnabled(t, pi, timer); got != "enabled" {
			t.Errorf("%s is %q, want enabled", timer, got)
		}
		if _, _, code := pi.Exec(t, "systemctl", "is-active", "--quiet", timer); code != 0 {
			t.Errorf("%s is not active", timer)
		}
	}

	if stdout, stderr, code := pi.Exec(t, "systemctl", "start", "back-things-up.service"); code != 0 {
		journal, _, _ := pi.Exec(t, "journalctl", "--no-pager", "-u", "back-things-up.service", "-u", pullUnit)
		t.Fatalf("start back-things-up.service: exit %d\nstdout: %s\nstderr: %s\njournal:\n%s", code, stdout, stderr, journal)
	}
	if summary := pi.MustExec(t, "btu", "status"); !strings.Contains(summary, "last run: ok ") {
		t.Errorf("status after the unit's run:\n%s\nwant last run ok", summary)
	}
}

func TestUninstallKeepsRepo(t *testing.T) {
	RequireImages(t)
	pi, _ := installedPi(t, NewNetwork(t))
	// Timers as a configured install would have them.
	pi.MustExec(t, append([]string{"systemctl", "enable", "--now"}, installedTimers...)...)

	stdout, stderr, code := pi.Exec(t, "bash", nativeScripts+"/uninstall.sh")
	if code != 0 || stderr != "" {
		t.Fatalf("uninstall: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Kept "+piConfigDir+" and "+piStateDir) {
		t.Errorf("uninstall output should say what it kept:\n%s", stdout)
	}
	assertUninstalled(t, pi)
	for _, path := range []string{piConfigDir + "/restic-password", piConfigDir + "/id_ed25519", piStateDir + "/repo"} {
		if _, _, code := pi.Exec(t, "test", "-e", path); code != 0 {
			t.Errorf("%s removed, want it kept without --purge", path)
		}
	}

	t.Run("second uninstall is a no-op", func(t *testing.T) {
		if stdout, stderr, code := pi.Exec(t, "bash", nativeScripts+"/uninstall.sh"); code != 0 || stderr != "" {
			t.Fatalf("uninstall: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	})
}

func TestUninstallPurge(t *testing.T) {
	RequireImages(t)
	pi, _ := installedPi(t, NewNetwork(t))

	stdout, stderr, code := pi.Exec(t, "bash", nativeScripts+"/uninstall.sh", "--purge")
	if code != 0 || stderr != "" {
		t.Fatalf("uninstall --purge: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	assertUninstalled(t, pi)
	for _, path := range []string{piConfigDir, piStateDir} {
		if _, _, code := pi.Exec(t, "test", "-e", path); code == 0 {
			t.Errorf("%s still exists after --purge", path)
		}
	}
}

// assertUninstalled checks that the units, timers, binary, and restic are gone.
func assertUninstalled(t *testing.T, pi Container) {
	t.Helper()
	for _, path := range []string{"/usr/local/bin/btu", "/usr/local/lib/back-things-up"} {
		if _, _, code := pi.Exec(t, "test", "-e", path); code == 0 {
			t.Errorf("%s still exists", path)
		}
	}
	for _, unit := range installedUnits {
		if _, _, code := pi.Exec(t, "test", "-e", "/etc/systemd/system/"+unit); code == 0 {
			t.Errorf("unit %s still installed", unit)
		}
	}
	for _, timer := range installedTimers {
		if _, _, code := pi.Exec(t, "test", "-e", "/etc/systemd/system/timers.target.wants/"+timer); code == 0 {
			t.Errorf("%s still enabled", timer)
		}
		if _, _, code := pi.Exec(t, "systemctl", "is-active", "--quiet", timer); code == 0 {
			t.Errorf("%s still active", timer)
		}
	}
}
