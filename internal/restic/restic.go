// Package restic wraps the restic CLI for the operations bunhost-backup needs.
package restic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/agiannif/bunhost-backup/internal/cmdrun"
	"github.com/agiannif/bunhost-backup/internal/config"
)

// exitRepoMissing is restic's exit code when the repository does not exist.
const exitRepoMissing = 10

// Repo is a restic repository and how to reach it.
type Repo struct {
	Bin          string
	Location     string
	PasswordFile string
	CacheDir     string
	Log          io.Writer
}

// Summary is the result of a backup.
type Summary struct {
	SnapshotID string
	DataAdded  int64
}

// Snapshot is one snapshot in the repository.
type Snapshot struct {
	ID       string    `json:"id"`
	ShortID  string    `json:"short_id"`
	Hostname string    `json:"hostname"`
	Time     time.Time `json:"time"`
}

func (r Repo) args(args ...string) []string {
	return append([]string{"--repo", r.Location, "--password-file", r.PasswordFile, "--cache-dir", r.CacheDir}, args...)
}

func (r Repo) run(ctx context.Context, args ...string) error {
	return cmdrun.Run(ctx, r.Log, r.Bin, r.args(args...)...)
}

// IsRepoMissing reports whether err is restic failing because the repository does not exist.
func IsRepoMissing(err error) bool {
	var cmdErr *cmdrun.Error
	return errors.As(err, &cmdErr) && cmdErr.Code == exitRepoMissing
}

// InitIfAbsent initializes the repository when it does not exist yet.
func (r Repo) InitIfAbsent(ctx context.Context) (created bool, err error) {
	// The probe's stderr is held back so an absent repository, the expected case on a
	// first run, does not leave restic's "Fatal: repository does not exist" in the log.
	var probeStderr bytes.Buffer
	_, err = cmdrun.Output(ctx, &probeStderr, r.Bin, r.args("cat", "config")...)
	if IsRepoMissing(err) {
		if err := r.run(ctx, "init"); err != nil {
			return false, err
		}
		return true, nil
	}
	if _, writeErr := r.Log.Write(probeStderr.Bytes()); writeErr != nil {
		return false, writeErr
	}
	return false, err
}

// Backup snapshots dir as host. Only a one-line summary goes to Log; restic's
// JSON progress output is discarded.
func (r Repo) Backup(ctx context.Context, dir, host string) (Summary, error) {
	out, err := cmdrun.Output(ctx, r.Log, r.Bin, r.args("backup", "--json", "--host", host, dir)...)
	if err != nil {
		return Summary{}, err
	}
	sum, err := parseSummary(out)
	if err != nil {
		return Summary{}, err
	}
	fmt.Fprintf(r.Log, "snapshot %.8s saved, %d bytes added\n", sum.SnapshotID, sum.DataAdded)
	return sum, nil
}

func parseSummary(out []byte) (Summary, error) {
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var line struct {
			MessageType string `json:"message_type"`
			SnapshotID  string `json:"snapshot_id"`
			DataAdded   int64  `json:"data_added"`
		}
		if json.Unmarshal(sc.Bytes(), &line) != nil || line.MessageType != "summary" {
			continue
		}
		return Summary{SnapshotID: line.SnapshotID, DataAdded: line.DataAdded}, nil
	}
	if err := sc.Err(); err != nil {
		return Summary{}, fmt.Errorf("read restic backup output: %w", err)
	}
	return Summary{}, errors.New("restic backup output has no summary")
}

// ForgetArgs returns the restic --keep-* flags for ret, omitting zero entries.
func ForgetArgs(ret config.Retention) []string {
	var args []string
	for _, k := range []struct {
		flag string
		n    int
	}{
		{"--keep-daily", ret.Daily},
		{"--keep-weekly", ret.Weekly},
		{"--keep-monthly", ret.Monthly},
		{"--keep-yearly", ret.Yearly},
	} {
		if k.n != 0 {
			args = append(args, k.flag, strconv.Itoa(k.n))
		}
	}
	return args
}

// Forget removes snapshots outside the retention policy and prunes their data.
func (r Repo) Forget(ctx context.Context, ret config.Retention) error {
	return r.run(ctx, append([]string{"forget", "--prune"}, ForgetArgs(ret)...)...)
}

// Check verifies the repository, reading the given subset of pack data (e.g. "10%").
func (r Repo) Check(ctx context.Context, subset string) error {
	return r.run(ctx, "check", "--read-data-subset", subset)
}

// Snapshots lists the snapshots in the repository.
func (r Repo) Snapshots(ctx context.Context) ([]Snapshot, error) {
	out, err := cmdrun.Output(ctx, r.Log, r.Bin, r.args("snapshots", "--json")...)
	if err != nil {
		return nil, err
	}
	var snaps []Snapshot
	if err := json.Unmarshal(out, &snaps); err != nil {
		return nil, fmt.Errorf("parse restic snapshots: %w", err)
	}
	return snaps, nil
}

// Restore restores a snapshot under target.
func (r Repo) Restore(ctx context.Context, snapshotID, target string) error {
	return r.run(ctx, "restore", snapshotID, "--target", target)
}
