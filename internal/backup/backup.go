// Package backup runs the nightly backup and the repository check, step by step.
package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/agiannif/back-things-up/internal/config"
	"github.com/agiannif/back-things-up/internal/manifest"
	"github.com/agiannif/back-things-up/internal/pull"
	"github.com/agiannif/back-things-up/internal/restic"
	"github.com/agiannif/back-things-up/internal/status"
)

// checkSubset is the share of pack data each check reads back.
const checkSubset = "10%"

// Step is one named stage of a run.
type Step struct {
	Name string
	Do   func(ctx context.Context) error
}

// RunSteps runs steps in order and stops at the first failure, naming the failed step.
func RunSteps(ctx context.Context, steps []Step) error {
	for _, s := range steps {
		if err := s.Do(ctx); err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
		}
	}
	return nil
}

// MakeStateDirs creates the state dir and the dirs a run writes to. The pull unit's
// sandbox needs mirror, pull and restore to exist before it starts.
func MakeStateDirs(stateDir string) error {
	for _, dir := range []string{"", "mirror", "pull", "cache", "logs", "restore"} {
		if err := os.MkdirAll(filepath.Join(stateDir, dir), 0o700); err != nil {
			return err
		}
	}
	return nil
}

// Repo returns the configured restic repository, logging restic's output to log.
func Repo(cfg config.Config, log io.Writer) restic.Repo {
	return restic.Repo{
		Bin:          cfg.ResticPath,
		Location:     cfg.Repository.Location,
		PasswordFile: cfg.Repository.PasswordFile,
		CacheDir:     filepath.Join(cfg.StateDir, "cache"),
		Log:          log,
	}
}

// Run backs up the server: prepare its staging dir, pull it into the mirror, record the
// manifest, snapshot the mirror, and apply retention. A failed step ends the run before
// forget, so a bad night never prunes snapshots.
func Run(ctx context.Context, cfg config.Config, log io.Writer, now func() time.Time) status.Run {
	r := status.Run{Started: now()}
	repo := Repo(cfg, log)
	mirror := cfg.MirrorDir()
	var m manifest.Manifest
	steps := []Step{
		{"init repo", func(ctx context.Context) error {
			if err := requirePasswordFile(cfg.Repository.PasswordFile); err != nil {
				return err
			}
			_, err := repo.InitIfAbsent(ctx)
			return err
		}},
		{"prepare", func(ctx context.Context) error {
			return pull.Prepare(ctx, log, cfg.Source)
		}},
		{"pull", func(ctx context.Context) error {
			return pull.StartPullUnit(ctx, log, cfg.StateDir)
		}},
		{"manifest", func(context.Context) error {
			var err error
			if m, err = manifest.Load(mirror); err != nil {
				return err
			}
			return manifest.Write(filepath.Join(mirror, "manifest.json"), m)
		}},
		{"backup", func(ctx context.Context) error {
			sum, err := repo.Backup(ctx, mirror, m.Host)
			r.SnapshotID, r.BytesAdded = sum.SnapshotID, sum.DataAdded
			return err
		}},
		{"forget", func(ctx context.Context) error {
			return repo.Forget(ctx, cfg.Retention)
		}},
	}
	err := RunSteps(ctx, announced(log, steps))
	r.Finished = now()
	r.OK = err == nil
	if err != nil {
		r.Error = err.Error()
		fmt.Fprintf(log, "run FAILED: %s\n", r.Error)
	} else {
		fmt.Fprintln(log, "run ok")
	}
	return r
}

// announced returns steps that each write a header to log before doing their work, so
// the run log shows which step produced which output.
func announced(log io.Writer, steps []Step) []Step {
	out := make([]Step, len(steps))
	for i, s := range steps {
		out[i] = Step{Name: s.Name, Do: func(ctx context.Context) error {
			fmt.Fprintf(log, "== %s\n", s.Name)
			return s.Do(ctx)
		}}
	}
	return out
}

// requirePasswordFile names a missing restic password file as the failure, rather than
// leaving it inside restic's exit error.
func requirePasswordFile(path string) error {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("password file %s is missing", path)
	} else if err != nil {
		return err
	}
	return nil
}

// Check verifies the repository, reading back part of its data.
func Check(ctx context.Context, cfg config.Config, log io.Writer) status.Check {
	err := Repo(cfg, log).Check(ctx, checkSubset)
	c := status.Check{Finished: time.Now(), OK: err == nil}
	if err != nil {
		c.Error = err.Error()
		fmt.Fprintf(log, "check FAILED: %s\n", c.Error)
	} else {
		fmt.Fprintln(log, "check ok")
	}
	return c
}

// Snapshots lists the repository's snapshots; a repository that does not exist yet has
// none.
func Snapshots(ctx context.Context, cfg config.Config) ([]restic.Snapshot, error) {
	snaps, err := Repo(cfg, io.Discard).Snapshots(ctx)
	if restic.IsRepoMissing(err) {
		return nil, nil
	}
	return snaps, err
}
