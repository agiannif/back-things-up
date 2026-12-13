//go:build it

package e2e

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Paths of the bunhost-backup install on bunpi.
const (
	bunpiConfigDir = "/etc/bunhost-backup"
	bunpiStateDir  = "/var/lib/bunhost-backup"
	pullUnit       = "bunhost-backup-pull.service"
	pullOutputLog  = bunpiStateDir + "/pull/output.log"
)

// buildBinary builds bunhost-backup for bunpi and returns its path on the workstation.
func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bunhost-backup")
	build := exec.Command("go", "build", "-o", bin, "../cmd/bunhost-backup")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// InstallBinary builds bunhost-backup for bunpi, copies it to /usr/local/bin, and
// installs the pull unit from deployments/native.
func InstallBinary(t *testing.T, bunpi Container) {
	t.Helper()
	bunpi.CopyIn(t, buildBinary(t), "/usr/local/bin/bunhost-backup")
	bunpi.CopyIn(t, "../deployments/native/"+pullUnit, "/etc/systemd/system/"+pullUnit)
	bunpi.MustExec(t, "systemctl", "daemon-reload")
}

// WriteConfig sets bunpi up to back up host: a config pointing at it, a new ssh key,
// host's ssh host key pinned with ssh-keyscan, a random restic password, and the state
// dirs. It returns the public key for SetupBunhost.
func WriteConfig(t *testing.T, bunpi Container, host string) string {
	t.Helper()
	pubkey := writeConfigUnpinned(t, bunpi, host)
	keys := bunpi.MustExec(t, "ssh-keyscan", "-q", host)
	if strings.TrimSpace(keys) == "" {
		t.Fatalf("ssh-keyscan %s found no host keys", host)
	}
	bunpi.MustExec(t, "sh", "-c", `printf '%s' "$1" > "$0"`, bunpiConfigDir+"/known_hosts", keys)
	return pubkey
}

// writeConfigUnpinned is WriteConfig with an empty known_hosts, for hosts that are not
// meant to answer.
func writeConfigUnpinned(t *testing.T, bunpi Container, host string) string {
	t.Helper()
	bunpi.MustExec(t, "install", "-d", "-m", "700", bunpiConfigDir)
	bunpi.MustExec(t, "install", "-d", "-m", "700",
		bunpiStateDir, bunpiStateDir+"/repo", bunpiStateDir+"/mirror", bunpiStateDir+"/pull", bunpiStateDir+"/restore")
	pubkey := generateKey(t, bunpi, bunpiConfigDir+"/id_ed25519", "bunpi-backup")
	bunpi.MustExec(t, "touch", bunpiConfigDir+"/known_hosts")

	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	bunpi.MustExec(t, "sh", "-c", `umask 077 && printf '%s\n' "$1" > "$0"`,
		bunpiConfigDir+"/restic-password", hex.EncodeToString(b))

	config := `restic_path = "/opt/restic-release/restic"

[source]
host = "` + host + `"
`
	bunpi.MustExec(t, "sh", "-c", `printf '%s' "$1" > "$0"`, bunpiConfigDir+"/config.toml", config)
	return pubkey
}
