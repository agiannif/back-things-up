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

// Paths of the back-things-up install on the Pi.
const (
	piConfigDir   = "/etc/back-things-up"
	piStateDir    = "/var/lib/back-things-up"
	pullUnit      = "back-things-up-pull.service"
	pullOutputLog = piStateDir + "/pull/output.log"
)

// buildBinary builds back-things-up for the Pi and returns its path on the workstation.
func buildBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "btu")
	build := exec.Command("go", "build", "-o", bin, "../cmd/btu")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// InstallBinary builds back-things-up for the Pi, copies it to /usr/local/bin, and
// installs the pull unit from deployments/native.
func InstallBinary(t *testing.T, pi Container) {
	t.Helper()
	pi.CopyIn(t, buildBinary(t), "/usr/local/bin/btu")
	pi.CopyIn(t, "../deployments/native/"+pullUnit, "/etc/systemd/system/"+pullUnit)
	pi.MustExec(t, "systemctl", "daemon-reload")
}

// WriteConfig sets the Pi up to back up host: a config pointing at it, a new ssh key,
// host's ssh host key pinned with ssh-keyscan, a random restic password, and the state
// dirs. It returns the public key for SetupServer.
func WriteConfig(t *testing.T, pi Container, host string) string {
	t.Helper()
	pubkey := writeConfigUnpinned(t, pi, host)
	keys := pi.MustExec(t, "ssh-keyscan", "-q", host)
	if strings.TrimSpace(keys) == "" {
		t.Fatalf("ssh-keyscan %s found no host keys", host)
	}
	pi.MustExec(t, "sh", "-c", `printf '%s' "$1" > "$0"`, piConfigDir+"/known_hosts", keys)
	return pubkey
}

// writeConfigUnpinned is WriteConfig with an empty known_hosts, for hosts that are not
// meant to answer.
func writeConfigUnpinned(t *testing.T, pi Container, host string) string {
	t.Helper()
	pi.MustExec(t, "install", "-d", "-m", "700", piConfigDir)
	pi.MustExec(t, "install", "-d", "-m", "700",
		piStateDir, piStateDir+"/repo", piStateDir+"/mirror", piStateDir+"/pull", piStateDir+"/restore")
	pubkey := generateKey(t, pi, piConfigDir+"/id_ed25519", "pi-backup")
	pi.MustExec(t, "touch", piConfigDir+"/known_hosts")

	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	pi.MustExec(t, "sh", "-c", `umask 077 && printf '%s\n' "$1" > "$0"`,
		piConfigDir+"/restic-password", hex.EncodeToString(b))

	config := `restic_path = "/opt/restic-release/restic"

[source]
host = "` + host + `"
`
	pi.MustExec(t, "sh", "-c", `printf '%s' "$1" > "$0"`, piConfigDir+"/config.toml", config)
	return pubkey
}
