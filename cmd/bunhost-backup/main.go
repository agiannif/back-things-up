// Command bunhost-backup backs up a Docker Compose host with restic.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/agiannif/bunhost-backup/internal/backup"
	"github.com/agiannif/bunhost-backup/internal/config"
	"github.com/agiannif/bunhost-backup/internal/pull"
	"github.com/agiannif/bunhost-backup/internal/restore"
	"github.com/agiannif/bunhost-backup/internal/runlog"
	"github.com/agiannif/bunhost-backup/internal/status"
)

// keptRunLogs is how many run logs stay in <state>/logs.
const keptRunLogs = 30

const usage = `usage: bunhost-backup <command>

commands:
  run         run a backup
  check       verify the repository
  status      show the last backup result
  snapshots   list snapshots
  restore     restore a snapshot to a host: restore <snapshot> <ssh-target>
  pull        mirror bunhost's staging dir (used by bunhost-backup-pull.service)
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	case "pull":
		return runPull(stdout, stderr)
	case "run":
		return runBackup(stdout, stderr)
	case "check":
		return runCheck(stdout, stderr)
	case "status":
		return printStatus(stdout, stderr)
	case "snapshots":
		return printSnapshots(stdout, stderr)
	case "restore":
		return runRestore(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

const restoreUsage = `usage: bunhost-backup restore <snapshot> <ssh-target>

Restores the snapshot (full or short ID) to the compose project's recorded paths on
<ssh-target>, moving anything already there aside. It shows the plan and asks for yes
before sending anything. Run as root on bunpi with your own ssh agent, e.g.
sudo --preserve-env=SSH_AUTH_SOCK bunhost-backup restore 1a2b3c4d xa@host
`

func runRestore(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 {
		fmt.Fprint(stderr, restoreUsage)
		return 2
	}
	// Cancelling on Ctrl-C lets restore remove its temp copy of the snapshot.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := config.Load(config.Path())
	if err == nil {
		err = restore.Run(ctx, backup.Repo(cfg, stdout), cfg.MirrorDir(), args[0], args[1], os.Stdin, stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func runPull(stdout, stderr io.Writer) int {
	cfg, err := config.Load(config.Path())
	if err == nil {
		err = pull.Pull(context.Background(), stdout, cfg)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// runBackup and runCheck mark their status entry unfinished before starting, so a run
// killed by a timeout or the OOM killer shows as failed instead of leaving the
// previous success in place.
func runBackup(stdout, stderr io.Writer) int {
	return underRunLock(stdout, stderr, "run", func(cfg config.Config, log io.Writer) (bool, error) {
		started := time.Now()
		// Finished is the start time so status shows when the unfinished run began.
		unfinished := status.Run{Started: started, Finished: started, Error: "run did not finish"}
		if err := updateStatus(cfg, log, func(s *status.Status) { s.LastRun = &unfinished }); err != nil {
			return false, err
		}
		r := backup.Run(context.Background(), cfg, log, time.Now)
		return r.OK, updateStatus(cfg, log, func(s *status.Status) { s.LastRun = &r })
	})
}

func runCheck(stdout, stderr io.Writer) int {
	return underRunLock(stdout, stderr, "check", func(cfg config.Config, log io.Writer) (bool, error) {
		unfinished := status.Check{Finished: time.Now(), Error: "check did not finish"}
		if err := updateStatus(cfg, log, func(s *status.Status) { s.LastCheck = &unfinished }); err != nil {
			return false, err
		}
		c := backup.Check(context.Background(), cfg, log)
		return c.OK, updateStatus(cfg, log, func(s *status.Status) { s.LastCheck = &c })
	})
}

// underRunLock loads the config and runs work holding the run lock, with its output
// going to stdout and a new log named for logName. Runs and checks share the lock so
// they never touch the repository or status.json at the same time.
func underRunLock(stdout, stderr io.Writer, logName string, work func(cfg config.Config, log io.Writer) (ok bool, err error)) int {
	cfg, err := config.Load(config.Path())
	if err == nil {
		err = backup.MakeStateDirs(cfg.StateDir)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	release, err := runlog.Lock(filepath.Join(cfg.StateDir, "run.lock"))
	if errors.Is(err, runlog.ErrLocked) {
		fmt.Fprintln(stderr, "another run is in progress")
		return 1
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer release()
	logFile, err := runlog.Open(filepath.Join(cfg.StateDir, "logs"), logName, time.Now(), keptRunLogs)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer logFile.Close()

	ok, err := work(cfg, io.MultiWriter(stdout, logFile))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !ok {
		return 1
	}
	return 0
}

func statusPath(cfg config.Config) string {
	return filepath.Join(cfg.StateDir, "status.json")
}

// updateStatus applies change to status.json, keeping the parts it leaves alone. A
// corrupt status file is replaced, with a warning in log, so one bad file cannot fail
// every later run. Any other read failure is returned and the file left alone, since
// the file may still hold a good record of the other command.
func updateStatus(cfg config.Config, log io.Writer, change func(*status.Status)) error {
	s, err := status.Read(statusPath(cfg))
	if errors.Is(err, status.ErrCorrupt) {
		fmt.Fprintf(log, "warning: starting a new status file: %v\n", err)
		s = status.Status{}
	} else if err != nil {
		return err
	}
	change(&s)
	return status.Write(statusPath(cfg), s)
}

func printStatus(stdout, stderr io.Writer) int {
	cfg, err := config.Load(config.Path())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	s, err := status.Read(statusPath(cfg))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	snaps, err := backup.Snapshots(context.Background(), cfg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stdout, s.Summary(len(snaps)))
	return 0
}

func printSnapshots(stdout, stderr io.Writer) int {
	cfg, err := config.Load(config.Path())
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	snaps, err := backup.Snapshots(context.Background(), cfg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	for _, snap := range snaps {
		fmt.Fprintf(stdout, "%s  %s  %s\n", snap.ShortID, snap.Time.UTC().Format(time.RFC3339), snap.Hostname)
	}
	return 0
}
