//go:build it

// Package e2e holds the integration tests (ITs). They run the real scripts and binary
// against containers that stand in for bunhost (Docker host) and bunpi (backup host).
// Everything the harness creates is named with a bhb- prefix so `make it-clean` can find it.
package e2e

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// CLI is the container runtime the harness drives: $E2E_CONTAINER_CLI or podman.
func CLI() string {
	if cli := os.Getenv("E2E_CONTAINER_CLI"); cli != "" {
		return cli
	}
	return "podman"
}

// cli runs the container runtime with args and returns its output and exit code.
func cli(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := exec.Command(CLI(), args...)
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err := cmd.Run()
	if err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("%s %s: %v", CLI(), strings.Join(args, " "), err)
		}
		code = exitErr.ExitCode()
	}
	return out.String(), errOut.String(), code
}

// mustCLI runs the container runtime and fails the test if it exits non-zero.
func mustCLI(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr, code := cli(t, args...)
	if code != 0 {
		t.Fatalf("%s %s: exit %d\nstdout: %s\nstderr: %s", CLI(), strings.Join(args, " "), code, stdout, stderr)
	}
	return stdout
}

// uniqueName returns a bhb- prefixed name that won't collide with parallel tests.
func uniqueName(t *testing.T, base string) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "bhb-" + base + "-" + hex.EncodeToString(b)
}

// Container is a running container; Name is its runtime name.
type Container struct{ Name string }

// Exec runs a command in the container and returns its output and exit code.
func (c Container) Exec(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	return cli(t, append([]string{"exec", c.Name}, args...)...)
}

// MustExec runs a command in the container and fails the test if it exits non-zero.
func (c Container) MustExec(t *testing.T, args ...string) string {
	t.Helper()
	stdout, stderr, code := c.Exec(t, args...)
	if code != 0 {
		t.Fatalf("exec in %s: %s: exit %d\nstdout: %s\nstderr: %s", c.Name, strings.Join(args, " "), code, stdout, stderr)
	}
	return stdout
}

// CopyIn copies a host file or directory into the container.
func (c Container) CopyIn(t *testing.T, src, dst string) {
	t.Helper()
	mustCLI(t, "cp", src, c.Name+":"+dst)
}

// CopyOut copies a file or directory from the container to the host.
func (c Container) CopyOut(t *testing.T, src, dst string) {
	t.Helper()
	mustCLI(t, "cp", c.Name+":"+src, dst)
}

// generateKey creates an ed25519 key at path inside c and returns its public key line.
func generateKey(t *testing.T, c Container, path, comment string) string {
	t.Helper()
	c.MustExec(t, "install", "-d", "-m", "700", "/root/.ssh")
	c.MustExec(t, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", path)
	return strings.TrimSpace(c.MustExec(t, "cat", path+".pub"))
}

// RequireImages fails the test if the IT images haven't been built.
func RequireImages(t *testing.T) {
	t.Helper()
	for _, image := range []string{"bhb-bunhost", "bhb-bunpi"} {
		if _, _, code := cli(t, "image", "exists", image); code != 0 {
			t.Fatalf("image %s not found: run make it-images", image)
		}
	}
}

// NewNetwork creates a container network that is removed when the test ends.
func NewNetwork(t *testing.T) string {
	t.Helper()
	name := uniqueName(t, "net")
	mustCLI(t, "network", "create", name)
	t.Cleanup(func() { cli(t, "network", "rm", "-f", name) })
	return name
}

// start runs image detached on net. The container's runtime name is unique, while
// name is its hostname and network alias, so other containers reach it as name.
func start(t *testing.T, net, name, image string, flags ...string) Container {
	t.Helper()
	c := Container{Name: uniqueName(t, name)}
	args := []string{"run", "-d", "--name", c.Name, "--hostname", name,
		"--network", net, "--network-alias", name}
	args = append(append(args, flags...), image)
	mustCLI(t, args...)
	t.Cleanup(func() { cli(t, "rm", "-f", "-t", "0", c.Name) })
	return c
}

// waitReady polls check inside c until it exits 0, failing with the container logs on timeout.
func waitReady(t *testing.T, c Container, timeout time.Duration, check ...string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if _, _, code := c.Exec(t, check...); code == 0 {
			return
		}
		if time.Now().After(deadline) {
			logs, logErr, _ := cli(t, "logs", c.Name)
			t.Fatalf("%s not ready after %s (%s)\nlogs:\n%s%s", c.Name, timeout, strings.Join(check, " "), logs, logErr)
		}
		time.Sleep(time.Second)
	}
}

// StartBunhost starts a fake bunhost: Docker CE running inside, sshd listening on 22.
// It needs --privileged for the inner dockerd.
func StartBunhost(t *testing.T, net, name string) Container {
	t.Helper()
	c := start(t, net, name, "bhb-bunhost", "--privileged")
	// The entrypoint execs sshd only after dockerd answers, so a running sshd means both are up.
	waitReady(t, c, 90*time.Second, "sh", "-c", "docker info >/dev/null 2>&1 && pgrep -x sshd >/dev/null")
	return c
}

// StartBunpi starts a fake bunpi with systemd as PID 1 and waits for it to finish booting.
// It needs CAP_SYS_ADMIN so systemd can set up mount namespaces for sandboxing; without it
// systemd silently ignores settings like ProtectSystem.
func StartBunpi(t *testing.T, net, name string) Container {
	t.Helper()
	c := start(t, net, name, "bhb-bunpi", "--systemd=always", "--cap-add", "SYS_ADMIN")
	// is-system-running exits non-zero for "degraded", so check its output instead.
	waitReady(t, c, 90*time.Second, "sh", "-c",
		`state=$(systemctl is-system-running --wait); [ "$state" = running ] || [ "$state" = degraded ]`)
	return c
}
