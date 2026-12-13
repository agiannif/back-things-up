// Package restore puts a snapshot back on a host: it restores the snapshot on bunpi,
// streams it to the target over ssh as a tarball with apply.sh, and runs apply.sh there
// as root.
package restore

import (
	"archive/tar"
	"compress/gzip"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/agiannif/bunhost-backup/internal/cmdrun"
	"github.com/agiannif/bunhost-backup/internal/manifest"
	"github.com/agiannif/bunhost-backup/internal/restic"
)

//go:embed apply.sh
var applyScript []byte

// Plan is what apply.sh puts back on the target.
type Plan struct {
	SnapshotID string
	Project    string
	WorkingDir string
	Binds      []string
	Volumes    []string
	Pins       []Pin
	Unpinned   []string
}

// Pin fixes a service's image to the digest it ran at backup time.
type Pin struct {
	Service string
	Image   string
}

// NewPlan builds the plan for restoring the snapshot m was recorded in. Services whose
// image has no recorded digest (locally built ones) are left unpinned. A scaled service
// has several containers but is pinned once.
func NewPlan(snapshotID string, m manifest.Manifest) Plan {
	p := Plan{
		SnapshotID: snapshotID,
		Project:    m.Compose.Project,
		WorkingDir: m.Compose.WorkingDir,
		Binds:      m.BindPaths(),
	}
	for _, v := range m.Volumes {
		p.Volumes = append(p.Volumes, v.Name)
	}
	digests := map[string]string{}
	var services []string
	for _, c := range m.Containers {
		digest, seen := digests[c.Service]
		if !seen {
			services = append(services, c.Service)
		}
		if digest == "" {
			digests[c.Service] = c.ImageDigest
		}
	}
	for _, svc := range services {
		if digest := digests[svc]; digest != "" {
			p.Pins = append(p.Pins, Pin{Service: svc, Image: digest})
		} else {
			p.Unpinned = append(p.Unpinned, svc)
		}
	}
	sort.Slice(p.Pins, func(i, j int) bool { return p.Pins[i].Service < p.Pins[j].Service })
	sort.Strings(p.Unpinned)
	return p
}

// PlanFile is plan.txt, the tab-separated plan apply.sh reads.
func (p Plan) PlanFile() []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "project\t%s\n", p.Project)
	fmt.Fprintf(&b, "workdir\t%s\n", p.WorkingDir)
	for _, path := range p.Binds {
		fmt.Fprintf(&b, "bind\t%s\n", path)
	}
	for _, name := range p.Volumes {
		fmt.Fprintf(&b, "volume\t%s\n", name)
	}
	return []byte(b.String())
}

// Override is the compose.override.yml that pins each service to its recorded image.
// apply.sh reads the unpinned services back from their comment lines, so the two must
// change together.
func (p Plan) Override() []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# Written by bunhost-backup restore from snapshot %s. Delete once upgrades are intentional again.\n", p.SnapshotID)
	b.WriteString("services:\n")
	for _, pin := range p.Pins {
		fmt.Fprintf(&b, "  %s:\n    image: %s\n", pin.Service, pin.Image)
	}
	for _, svc := range p.Unpinned {
		fmt.Fprintf(&b, "# %s: no recorded digest, not pinned\n", svc)
	}
	return []byte(b.String())
}

var (
	// Docker's rule for volume names.
	volumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	// Compose's rule for service names.
	serviceName = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	imageRef    = regexp.MustCompile(`^[a-zA-Z0-9._/:@-]+$`)
)

// check rejects a plan that would make apply.sh act outside what the snapshot holds.
// The manifest comes from the backed-up host, so a compromised host could otherwise
// smuggle extra plan.txt lines or YAML through a path or name, or point apply.sh at
// data the snapshot does not have.
func (p Plan) check(stagingRoot string) error {
	if strings.ContainsAny(p.Project, "\t\n\r") || p.Project == "" {
		return fmt.Errorf("compose project %q is not usable", p.Project)
	}
	if err := checkPath(p.WorkingDir); err != nil {
		return fmt.Errorf("working dir: %w", err)
	}
	for _, path := range p.Binds {
		if err := checkPath(path); err != nil {
			return fmt.Errorf("bind: %w", err)
		}
		if err := noSymlinks(stagingRoot, "binds"+path); err != nil {
			return fmt.Errorf("bind %s: %w", path, err)
		}
	}
	for _, name := range p.Volumes {
		if !volumeName.MatchString(name) {
			return fmt.Errorf("volume name %q is not usable", name)
		}
		if err := noSymlinks(stagingRoot, "volumes/"+name); err != nil {
			return fmt.Errorf("volume %s: %w", name, err)
		}
	}
	for _, pin := range p.Pins {
		if !serviceName.MatchString(pin.Service) || !imageRef.MatchString(pin.Image) {
			return fmt.Errorf("service %q image %q is not usable", pin.Service, pin.Image)
		}
	}
	for _, svc := range p.Unpinned {
		if !serviceName.MatchString(svc) {
			return fmt.Errorf("service name %q is not usable", svc)
		}
	}
	return nil
}

// systemPaths are where a compose project's data never lives, so a recorded bind under
// one is refused rather than restored as root over the target's system.
var systemPaths = []string{
	"/etc", "/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/boot",
	"/root", "/proc", "/sys", "/dev", "/run", "/var/run", "/var/lock", "/var/lib/docker",
}

// dataParents hold every app's data on a host, so a recorded bind at or above one is
// refused: restoring it would move all of it aside.
var dataParents = []string{"/var/lib", "/home"}

func checkPath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" || strings.ContainsAny(path, "\t\n\r") {
		return fmt.Errorf("path %q is not a usable absolute path", path)
	}
	for _, sys := range systemPaths {
		if path == sys || strings.HasPrefix(path, sys+"/") {
			return fmt.Errorf("%s is a system path; refusing to restore over it", path)
		}
	}
	for _, parent := range dataParents {
		if parent == path || strings.HasPrefix(parent, path+"/") {
			return fmt.Errorf("%s would cover all of %s; refusing to restore over it", path, parent)
		}
	}
	return nil
}

// noSymlinks checks that rel exists under root with no symlink in any of its
// components, so restoring it never follows a link out of the snapshot. Symlinks
// inside rel's contents are fine: they are restored as links and never followed.
func noSymlinks(root, rel string) error {
	cur, sofar := root, ""
	for _, part := range strings.Split(rel, "/") {
		if part == "" {
			continue
		}
		cur, sofar = filepath.Join(cur, part), filepath.Join(sofar, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("not in the snapshot: %w", err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("the snapshot has a symlink at %s; refusing to follow it", sofar)
		}
	}
	return nil
}

// WritePayload writes the gzip tarball apply.sh works from: apply.sh, plan.txt,
// compose.override.yml, and the restored staging tree's binds and volumes under tree/
// with their numeric owners, modes and mtimes.
func WritePayload(w io.Writer, stagingRoot string, p Plan) error {
	if err := p.check(stagingRoot); err != nil {
		return err
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	now := time.Now()
	for _, f := range []struct {
		name string
		mode int64
		data []byte
	}{
		{"apply.sh", 0o755, applyScript},
		{"plan.txt", 0o644, p.PlanFile()},
		{"compose.override.yml", 0o644, p.Override()},
	} {
		hdr := &tar.Header{Typeflag: tar.TypeReg, Name: f.name, Mode: f.mode, Size: int64(len(f.data)), ModTime: now}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := tw.Write(f.data); err != nil {
			return err
		}
	}
	for _, dir := range []string{"binds", "volumes"} {
		if err := addTree(tw, filepath.Join(stagingRoot, dir), "tree/"+dir); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// addTree adds everything under root to tw, named under prefix.
func addTree(tw *tar.Writer, root, prefix string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var link string
		if info.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(path); err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(filepath.Join(prefix, rel))
		if info.IsDir() {
			hdr.Name += "/"
		}
		// apply.sh extracts with --numeric-owner; names from this host would be wrong anyway.
		hdr.Uname, hdr.Gname = "", ""
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
}

// findSnapshot returns the full ID of the one snapshot whose ID starts with id.
func findSnapshot(snaps []restic.Snapshot, id string) (string, error) {
	var matches []string
	for _, s := range snaps {
		if id != "" && strings.HasPrefix(s.ID, id) {
			matches = append(matches, s.ID)
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("snapshot %q not found", id)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("snapshot %q matches %d snapshots; give more of the ID", id, len(matches))
	}
}

// confirm reads one line from in and reports whether it is yes. It reads a byte at a
// time so nothing after the answer is taken from ssh and sudo, which read in next.
func confirm(in io.Reader) (bool, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		n, err := in.Read(b)
		if n == 1 {
			if b[0] == '\n' {
				break
			}
			line = append(line, b[0])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, err
		}
	}
	return strings.TrimSpace(string(line)) == "yes", nil
}

// describe prints what restoring p to target will do.
func describe(out io.Writer, p Plan, host, target string) {
	fmt.Fprintf(out, "Restore snapshot %.8s of %s (%s) to %s:\n", p.SnapshotID, p.Project, host, target)
	fmt.Fprintf(out, "  workdir:  %s\n", p.WorkingDir)
	for _, path := range p.Binds {
		fmt.Fprintf(out, "  bind:     %s\n", path)
	}
	for _, name := range p.Volumes {
		fmt.Fprintf(out, "  volume:   %s\n", name)
	}
	for _, pin := range p.Pins {
		fmt.Fprintf(out, "  pinned:   %s %s\n", pin.Service, pin.Image)
	}
	for _, svc := range p.Unpinned {
		fmt.Fprintf(out, "  unpinned: %s\n", svc)
	}
	fmt.Fprintln(out, "Anything already at these paths or in these volumes on the target is moved aside.")
	fmt.Fprint(out, "Type yes to continue: ")
}

// sshTTYFlag picks ssh -t when Anthony is at a terminal, so sudo on the target can
// prompt for a password, and -T otherwise.
func sshTTYFlag(terminal bool) string {
	if terminal {
		return "-t"
	}
	return "-T"
}

func isTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// Run restores snapshotID to target: it restores the snapshot into a temp dir in the
// restore dir beside mirrorPath (in the state dir, where only root can read, and hidden
// from the pull unit, which handles bunhost's data), shows the plan and asks on in for
// a yes, sends the payload to ~/bunhost-restore-<id> on target over ssh, and runs
// apply.sh there with sudo, with in as its stdin. ssh uses the caller's own config and
// agent. Everything is logged to out.
func Run(ctx context.Context, repo restic.Repo, mirrorPath, snapshotID, target string, in *os.File, out io.Writer) (err error) {
	if target == "" || strings.HasPrefix(target, "-") {
		return fmt.Errorf("ssh target %q is not usable", target)
	}
	snaps, err := repo.Snapshots(ctx)
	if err != nil {
		return err
	}
	id, err := findSnapshot(snaps, snapshotID)
	if err != nil {
		return err
	}
	restoreDir := filepath.Join(filepath.Dir(mirrorPath), "restore")
	if err := os.MkdirAll(restoreDir, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(restoreDir, "")
	if err != nil {
		return err
	}
	defer func() {
		if rmErr := os.RemoveAll(tmp); rmErr != nil {
			err = errors.Join(err, rmErr)
		}
	}()

	fmt.Fprintf(out, "== restoring snapshot %.8s on this host\n", id)
	if err := repo.Restore(ctx, id, tmp); err != nil {
		return err
	}
	if err := noSymlinks(tmp, mirrorPath); err != nil {
		return fmt.Errorf("mirror: %w", err)
	}
	stagingRoot := filepath.Join(tmp, mirrorPath)
	m, err := manifest.Read(filepath.Join(stagingRoot, "manifest.json"))
	if err != nil {
		return err
	}
	p := NewPlan(id, m)
	if err := p.check(stagingRoot); err != nil {
		return err
	}
	describe(out, p, m.Host, target)
	yes, err := confirm(in)
	fmt.Fprintln(out)
	if err != nil {
		return err
	}
	if !yes {
		return errors.New("restore aborted: the answer was not yes")
	}

	dir := "bunhost-restore-" + id[:8]
	fmt.Fprintf(out, "== sending the payload to %s:%s\n", target, dir)
	// The payload holds secrets such as .env, so only the ssh user may read it.
	if err := cmdrun.Run(ctx, out, "ssh", target, "umask 077 && mkdir -p "+dir); err != nil {
		return err
	}
	if err := sendPayload(ctx, out, target, dir+"/payload.tar.gz", stagingRoot, p); err != nil {
		return err
	}
	fmt.Fprintf(out, "== applying on %s\n", target)
	return cmdrun.RunInput(ctx, out, in, "ssh", sshTTYFlag(isTerminal(in)), target,
		"cd "+dir+" && tar -xzf payload.tar.gz apply.sh && sudo bash apply.sh")
}

// sendPayload streams the payload into remotePath on target.
func sendPayload(ctx context.Context, out io.Writer, target, remotePath, stagingRoot string, p Plan) error {
	pr, pw := io.Pipe()
	written := make(chan error, 1)
	go func() {
		err := WritePayload(pw, stagingRoot, p)
		pw.CloseWithError(err)
		written <- err
	}()
	sshErr := cmdrun.RunInput(ctx, out, pr, "ssh", target, "umask 077 && cat > "+remotePath)
	// If ssh stopped reading early, this unblocks the writer.
	pr.CloseWithError(errors.New("ssh stopped reading the payload"))
	if writeErr := <-written; writeErr != nil && sshErr == nil {
		return fmt.Errorf("write payload: %w", writeErr)
	}
	return sshErr
}
