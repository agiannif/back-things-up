// Package pull triggers prepare on the server and rsyncs its staging dir into the local
// mirror, inside a sandbox that keeps the server away from the restic repository.
package pull

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/agiannif/back-things-up/internal/cmdrun"
	"github.com/agiannif/back-things-up/internal/config"
	"github.com/agiannif/back-things-up/internal/safefile"
)

const unit = "back-things-up-pull.service"

// maxPullOutput caps how much of the pull unit's output a run copies into its log.
const maxPullOutput = 64 << 10

// SSHArgs returns the ssh options for reaching the server: only the configured key and
// pinned host key, never a prompt, and keepalives so a dead connection ends in about
// two minutes instead of hanging the run until its unit times out.
func SSHArgs(src config.Source) []string {
	return []string{
		"-F", "/dev/null",
		"-i", src.KeyFile,
		"-o", "BatchMode=yes",
		"-o", "StrictHostKeyChecking=yes",
		"-o", "UserKnownHostsFile=" + src.KnownHostsFile,
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=4",
	}
}

func destination(src config.Source) string {
	return src.User + "@" + src.Host
}

// Prepare runs prepare on the server, which rebuilds its staging dir.
func Prepare(ctx context.Context, log io.Writer, src config.Source) error {
	args := append(SSHArgs(src), destination(src), "prepare")
	return cmdrun.Run(ctx, log, "ssh", args...)
}

// RsyncArgs returns the rsync arguments that mirror the server's staging dir into mirror.
func RsyncArgs(src config.Source, mirror string) []string {
	args := []string{"-a", "--delete", "--delete-excluded", "--numeric-ids", "--no-devices", "--no-specials",
		"--timeout=600", "-e", rsyncShellCommand("ssh", SSHArgs(src))}
	for _, pattern := range src.Excludes {
		args = append(args, "--exclude="+pattern)
	}
	return append(args, destination(src)+":", mirror+"/")
}

// rsyncShellCommand joins name and args into one -e value that rsync splits back into
// the same arguments.
func rsyncShellCommand(name string, args []string) string {
	quoted := []string{quoteRsyncArg(name)}
	for _, arg := range args {
		quoted = append(quoted, quoteRsyncArg(arg))
	}
	return strings.Join(quoted, " ")
}

// quoteRsyncArg quotes s for rsync's -e splitting, which honors single and double
// quotes but not backslashes: inside single quotes, a doubled quote is a literal one.
func quoteRsyncArg(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%+=:,./_-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// VerifySandbox fails if the restic password can be read, or if a repository's config
// can be read or a file created in it: systemd silently skips protections it cannot
// apply, so the pull unit checks them itself before talking to the server. It probes
// <state>/repo, which the unit hides, and the configured repository when that is a
// different local path, which the unit does not know about.
func VerifySandbox(cfg config.Config) error {
	var reachable []string
	if password := cfg.Repository.PasswordFile; readable(password) {
		reachable = append(reachable, "password file "+password+" is readable")
	}
	repos := []string{filepath.Join(cfg.StateDir, "repo")}
	if loc := filepath.Clean(cfg.Repository.Location); filepath.IsAbs(loc) && loc != repos[0] {
		repos = append(repos, loc)
	}
	for _, repo := range repos {
		if repoConfig := filepath.Join(repo, "config"); readable(repoConfig) {
			reachable = append(reachable, "repo config "+repoConfig+" is readable")
		}
		if creatable(repo) {
			reachable = append(reachable, "repo "+repo+" is writable")
		}
	}
	if len(reachable) > 0 {
		return fmt.Errorf("sandbox not enforced: %s", strings.Join(reachable, ", "))
	}
	return nil
}

// readable reports whether any byte of the file can be read. Opening alone is not
// enough: InaccessiblePaths swaps a file for an empty mode 0000 placeholder, which root
// can still open.
func readable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	n, _ := f.Read(make([]byte, 1))
	return n > 0
}

// creatable reports whether a file can be created in dir or, if dir does not exist,
// in its nearest existing ancestor (from which dir itself could be created). The probe
// file is removed.
func creatable(dir string) bool {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		return creatable(parent)
	}
	probe, err := os.CreateTemp(dir, ".sandbox-probe-*")
	if err != nil {
		return false
	}
	probe.Close()
	os.Remove(probe.Name())
	return true
}

// Pull checks the sandbox, then mirrors the server's staging dir into <state>/mirror. It
// runs inside the pull unit.
func Pull(ctx context.Context, log io.Writer, cfg config.Config) error {
	if err := VerifySandbox(cfg); err != nil {
		return err
	}
	return cmdrun.Run(ctx, log, "rsync", RsyncArgs(cfg.Source, cfg.MirrorDir())...)
}

// StartPullUnit runs the pull unit to completion and copies the end of its output into
// log. The unit can write output.log's dir, so a compromised rsync could leave a link
// there to a file only this process can reach: the old output.log is removed so
// systemd's truncate: creates a new file, and the new one is read without following
// links.
func StartPullUnit(ctx context.Context, log io.Writer, stateDir string) error {
	outputLog := filepath.Join(stateDir, "pull", "output.log")
	if err := os.RemoveAll(outputLog); err != nil {
		return err
	}
	startErr := cmdrun.Run(ctx, log, "systemctl", "start", unit)
	output, readErr := safefile.ReadTail(outputLog, maxPullOutput)
	if _, err := log.Write(output); err != nil {
		return err
	}
	if startErr != nil {
		if len(output) == 0 {
			return fmt.Errorf("pull unit failed: %w", startErr)
		}
		return fmt.Errorf("pull unit failed: %s", cmdrun.Tail(string(output)))
	}
	if readErr != nil {
		return fmt.Errorf("read pull output: %w", readErr)
	}
	return nil
}
