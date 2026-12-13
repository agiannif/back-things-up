//go:build it

package e2e

import (
	"slices"
	"strings"
	"testing"
)

// Where the IT puts deployments/native and the built binary inside bunpi.
const (
	nativeScripts = "/root/native"
	localBinary   = "/root/bunhost-backup"
)

var (
	installedUnits = []string{
		"bunhost-backup.service", "bunhost-backup.timer",
		"bunhost-backup-check.service", "bunhost-backup-check.timer", pullUnit,
	}
	installedTimers = []string{"bunhost-backup.timer", "bunhost-backup-check.timer"}
)

// copyInstallFiles copies deployments/native and a freshly built binary into bunpi.
func copyInstallFiles(t *testing.T, bunpi Container) {
	t.Helper()
	bunpi.CopyIn(t, "../deployments/native", nativeScripts)
	bunpi.CopyIn(t, buildBinary(t), localBinary)
}

// runInstall runs the copied-in install.sh from local files and returns its result.
func runInstall(t *testing.T, bunpi Container) (stdout, stderr string, code int) {
	t.Helper()
	return bunpi.Exec(t, "env", "BINARY="+localBinary,
		"CONFIG_EXAMPLE="+nativeScripts+"/config.example.toml", "UNIT_DIR="+nativeScripts,
		"RESTIC_BINARY=/opt/restic-release/restic", "bash", nativeScripts+"/install.sh")
}

// mustInstall runs install.sh and fails the test unless it exits 0 with nothing on
// stderr. It returns the install's output.
func mustInstall(t *testing.T, bunpi Container) string {
	t.Helper()
	stdout, stderr, code := runInstall(t, bunpi)
	if code != 0 || stderr != "" {
		t.Fatalf("install: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	return stdout
}

// installedBunpi starts a bunpi and installs bunhost-backup with install.sh.
func installedBunpi(t *testing.T, net string) (Container, string) {
	t.Helper()
	bunpi := StartBunpi(t, net, "bunpi")
	copyInstallFiles(t, bunpi)
	return bunpi, mustInstall(t, bunpi)
}

// isEnabled returns systemctl is-enabled's answer for unit.
func isEnabled(t *testing.T, bunpi Container, unit string) string {
	t.Helper()
	stdout, _, _ := bunpi.Exec(t, "systemctl", "is-enabled", unit)
	return strings.TrimSpace(stdout)
}

func TestInstallFresh(t *testing.T) {
	RequireImages(t)
	bunpi, output := installedBunpi(t, NewNetwork(t))

	assertStat(t, bunpi, bunpiConfigDir, "700 root:root")
	assertStat(t, bunpi, bunpiConfigDir+"/id_ed25519", "600 root:root")
	assertStat(t, bunpi, bunpiConfigDir+"/restic-password", "600 root:root")
	assertStat(t, bunpi, bunpiConfigDir+"/config.toml", "600 root:root")
	assertStat(t, bunpi, "/usr/local/bin/bunhost-backup", "755 root:root")
	assertStat(t, bunpi, "/usr/local/lib/bunhost-backup/restic", "755 root:root")
	for _, dir := range []string{"", "/repo", "/mirror", "/pull", "/restore"} {
		assertStat(t, bunpi, bunpiStateDir+dir, "700 root:root")
	}
	for _, unit := range installedUnits {
		assertStat(t, bunpi, "/etc/systemd/system/"+unit, "644 root:root")
	}
	// The Pi has no RTC, so snapshot times and the timers wait for time sync; a large
	// pull, backup or check can outlast systemd's default start timeout.
	for _, unit := range []string{"bunhost-backup.service", "bunhost-backup-check.service"} {
		props := map[string]string{}
		for _, line := range strings.Split(bunpi.MustExec(t, "systemctl", "show", "-p", "TimeoutStartUSec", "-p", "Wants", "-p", "After", unit), "\n") {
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

	if config, example := bunpi.MustExec(t, "cat", bunpiConfigDir+"/config.toml"),
		bunpi.MustExec(t, "cat", nativeScripts+"/config.example.toml"); config != example {
		t.Errorf("config.toml = %q, want the example", config)
	}
	if password := strings.TrimSpace(bunpi.MustExec(t, "cat", bunpiConfigDir+"/restic-password")); len(password) != 44 {
		t.Errorf("restic password %q, want 32 random bytes in base64", password)
	}
	if version := bunpi.MustExec(t, "/usr/local/lib/bunhost-backup/restic", "version"); !strings.HasPrefix(version, "restic 0.20.0 ") {
		t.Errorf("installed restic version = %q, want 0.20.0", version)
	}
	pubkey := strings.TrimSpace(bunpi.MustExec(t, "cat", bunpiConfigDir+"/id_ed25519.pub"))
	if !strings.HasSuffix(pubkey, " bunpi-bunhost-backup") {
		t.Errorf("public key = %q, want comment bunpi-bunhost-backup", pubkey)
	}
	for _, want := range []string{
		pubkey,
		`| sudo VERSION=<tag> bash -s -- "` + pubkey + `"`,
		"ssh-keyscan -t ed25519 <bunhost> > /etc/bunhost-backup/known_hosts",
		"ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub",
		"sudo cat /etc/bunhost-backup/restic-password",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("install output lacks %q:\n%s", want, output)
		}
	}
	for _, timer := range installedTimers {
		if got := isEnabled(t, bunpi, timer); got != "disabled" {
			t.Errorf("%s is %q, want disabled until the host is set and pinned", timer, got)
		}
	}
}

func TestInstallKeepsSecrets(t *testing.T) {
	RequireImages(t)
	bunpi, _ := installedBunpi(t, NewNetwork(t))
	bunpi.MustExec(t, "sh", "-c", `echo '# edited' >> "$0"`, bunpiConfigDir+"/config.toml")
	kept := []string{"id_ed25519", "id_ed25519.pub", "restic-password", "config.toml"}
	contents := func() map[string]string {
		m := map[string]string{}
		for _, f := range kept {
			m[f] = bunpi.MustExec(t, "cat", bunpiConfigDir+"/"+f)
		}
		return m
	}
	before := contents()
	resticInode := statOf(t, bunpi, "%i", "/usr/local/lib/bunhost-backup/restic")

	mustInstall(t, bunpi)

	after := contents()
	for _, f := range kept {
		if after[f] != before[f] {
			t.Errorf("%s changed by the second install", f)
		}
	}
	if inode := statOf(t, bunpi, "%i", "/usr/local/lib/bunhost-backup/restic"); inode != resticInode {
		t.Error("restic reinstalled although the installed version matches")
	}
}

func TestInstallMissingPrereq(t *testing.T) {
	RequireImages(t)
	bunpi := StartBunpi(t, NewNetwork(t), "bunpi")
	copyInstallFiles(t, bunpi)

	// A PATH of symlinks to every system command except rsync and ssh-keygen hides them
	// without touching the real binaries.
	bunpi.MustExec(t, "sh", "-c", `mkdir /tmp/hidden
for f in /usr/local/sbin/* /usr/local/bin/* /usr/sbin/* /usr/bin/*; do
    case "$(basename "$f")" in rsync|ssh-keygen) ;; *) ln -sf "$f" /tmp/hidden/ ;; esac
done`)
	_, stderr, code := bunpi.Exec(t, "env", "PATH=/tmp/hidden", "BINARY="+localBinary,
		"CONFIG_EXAMPLE="+nativeScripts+"/config.example.toml", "UNIT_DIR="+nativeScripts,
		"RESTIC_BINARY=/opt/restic-release/restic", "/usr/bin/bash", nativeScripts+"/install.sh")
	if code == 0 {
		t.Fatal("install exited 0 with rsync and ssh-keygen missing")
	}
	if !strings.Contains(stderr, "missing prerequisites: rsync ssh-keygen") {
		t.Errorf("stderr = %q, want it to name rsync and ssh-keygen", stderr)
	}
	if _, _, code := bunpi.Exec(t, "test", "-e", bunpiConfigDir); code == 0 {
		t.Error("install created the config dir despite the missing prerequisites")
	}
}

func TestInstallEnablesTimers(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	bunhost := StartBunhost(t, net, "bunhost")
	bunpi, _ := installedBunpi(t, net)
	SetupBunhost(t, bunhost, strings.TrimSpace(bunpi.MustExec(t, "cat", bunpiConfigDir+"/id_ed25519.pub")))
	StartFixture(t, bunhost)

	bunpi.MustExec(t, "sed", "-i", `s/^host = "bunhost.example"/host = "bunhost"/`, bunpiConfigDir+"/config.toml")
	output := mustInstall(t, bunpi)
	if !strings.Contains(output, "ssh-keyscan") {
		t.Errorf("install with known_hosts missing should still print next steps:\n%s", output)
	}
	if got := isEnabled(t, bunpi, "bunhost-backup.timer"); got != "disabled" {
		t.Errorf("timer is %q with known_hosts missing, want disabled", got)
	}

	bunpi.MustExec(t, "sh", "-c", `ssh-keyscan -q -t ed25519 bunhost > "$0"`, bunpiConfigDir+"/known_hosts")
	output = mustInstall(t, bunpi)
	if strings.Contains(output, "Next steps") {
		t.Errorf("install with host set and pinned still prints next steps:\n%s", output)
	}
	for _, timer := range installedTimers {
		if got := isEnabled(t, bunpi, timer); got != "enabled" {
			t.Errorf("%s is %q, want enabled", timer, got)
		}
		if _, _, code := bunpi.Exec(t, "systemctl", "is-active", "--quiet", timer); code != 0 {
			t.Errorf("%s is not active", timer)
		}
	}

	if stdout, stderr, code := bunpi.Exec(t, "systemctl", "start", "bunhost-backup.service"); code != 0 {
		journal, _, _ := bunpi.Exec(t, "journalctl", "--no-pager", "-u", "bunhost-backup.service", "-u", pullUnit)
		t.Fatalf("start bunhost-backup.service: exit %d\nstdout: %s\nstderr: %s\njournal:\n%s", code, stdout, stderr, journal)
	}
	if summary := bunpi.MustExec(t, "bunhost-backup", "status"); !strings.Contains(summary, "last run: ok ") {
		t.Errorf("status after the unit's run:\n%s\nwant last run ok", summary)
	}
}

func TestUninstallKeepsRepo(t *testing.T) {
	RequireImages(t)
	bunpi, _ := installedBunpi(t, NewNetwork(t))
	// Timers as a configured install would have them.
	bunpi.MustExec(t, append([]string{"systemctl", "enable", "--now"}, installedTimers...)...)

	stdout, stderr, code := bunpi.Exec(t, "bash", nativeScripts+"/uninstall.sh")
	if code != 0 || stderr != "" {
		t.Fatalf("uninstall: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Kept "+bunpiConfigDir+" and "+bunpiStateDir) {
		t.Errorf("uninstall output should say what it kept:\n%s", stdout)
	}
	assertUninstalled(t, bunpi)
	for _, path := range []string{bunpiConfigDir + "/restic-password", bunpiConfigDir + "/id_ed25519", bunpiStateDir + "/repo"} {
		if _, _, code := bunpi.Exec(t, "test", "-e", path); code != 0 {
			t.Errorf("%s removed, want it kept without --purge", path)
		}
	}

	t.Run("second uninstall is a no-op", func(t *testing.T) {
		if stdout, stderr, code := bunpi.Exec(t, "bash", nativeScripts+"/uninstall.sh"); code != 0 || stderr != "" {
			t.Fatalf("uninstall: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
	})
}

func TestUninstallPurge(t *testing.T) {
	RequireImages(t)
	bunpi, _ := installedBunpi(t, NewNetwork(t))

	stdout, stderr, code := bunpi.Exec(t, "bash", nativeScripts+"/uninstall.sh", "--purge")
	if code != 0 || stderr != "" {
		t.Fatalf("uninstall --purge: exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	assertUninstalled(t, bunpi)
	for _, path := range []string{bunpiConfigDir, bunpiStateDir} {
		if _, _, code := bunpi.Exec(t, "test", "-e", path); code == 0 {
			t.Errorf("%s still exists after --purge", path)
		}
	}
}

// assertUninstalled checks that the units, timers, binary, and restic are gone.
func assertUninstalled(t *testing.T, bunpi Container) {
	t.Helper()
	for _, path := range []string{"/usr/local/bin/bunhost-backup", "/usr/local/lib/bunhost-backup"} {
		if _, _, code := bunpi.Exec(t, "test", "-e", path); code == 0 {
			t.Errorf("%s still exists", path)
		}
	}
	for _, unit := range installedUnits {
		if _, _, code := bunpi.Exec(t, "test", "-e", "/etc/systemd/system/"+unit); code == 0 {
			t.Errorf("unit %s still installed", unit)
		}
	}
	for _, timer := range installedTimers {
		if _, _, code := bunpi.Exec(t, "test", "-e", "/etc/systemd/system/timers.target.wants/"+timer); code == 0 {
			t.Errorf("%s still enabled", timer)
		}
		if _, _, code := bunpi.Exec(t, "systemctl", "is-active", "--quiet", timer); code == 0 {
			t.Errorf("%s still active", timer)
		}
	}
}
