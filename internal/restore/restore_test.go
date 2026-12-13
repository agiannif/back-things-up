package restore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/agiannif/bunhost-backup/internal/cmdrun"
	"github.com/agiannif/bunhost-backup/internal/manifest"
	"github.com/agiannif/bunhost-backup/internal/restic"
)

func TestNewPlan(t *testing.T) {
	m, err := manifest.Load("../manifest/testdata")
	if err != nil {
		t.Fatal(err)
	}
	p := NewPlan("abc123", m)

	want := Plan{
		SnapshotID: "abc123",
		Project:    "web-hosting",
		WorkingDir: "/home/xa/projects/web-hosting",
		Binds:      m.BindPaths(),
		Volumes:    []string{"web-hosting_webdata"},
		Pins:       []Pin{{Service: "web", Image: "busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"}},
		Unpinned:   []string{"app"},
	}
	if !reflect.DeepEqual(p, want) {
		t.Errorf("plan = %+v\nwant %+v", p, want)
	}
}

func TestNewPlanSortsPinsAndUnpinned(t *testing.T) {
	m := manifest.Manifest{Containers: []manifest.Container{
		{Service: "zeta", ImageDigest: "z@sha256:1"},
		{Service: "beta"},
		{Service: "alpha", ImageDigest: "a@sha256:2"},
		{Service: "aardvark"},
	}}
	p := NewPlan("id", m)
	wantPins := []Pin{{"alpha", "a@sha256:2"}, {"zeta", "z@sha256:1"}}
	if !reflect.DeepEqual(p.Pins, wantPins) {
		t.Errorf("pins = %+v, want %+v", p.Pins, wantPins)
	}
	if !reflect.DeepEqual(p.Unpinned, []string{"aardvark", "beta"}) {
		t.Errorf("unpinned = %v", p.Unpinned)
	}
}

func smallPlan() Plan {
	return Plan{
		SnapshotID: "0123abcd",
		Project:    "web-hosting",
		WorkingDir: "/home/xa/projects/web-hosting",
		Binds:      []string{"/home/xa/projects/web-hosting", "/srv/my photos"},
		Volumes:    []string{"web-hosting_certs"},
		Pins:       []Pin{{Service: "writer", Image: "python@sha256:feed"}},
		Unpinned:   []string{"stateless"},
	}
}

func TestPlanFile(t *testing.T) {
	want := "project\tweb-hosting\n" +
		"workdir\t/home/xa/projects/web-hosting\n" +
		"bind\t/home/xa/projects/web-hosting\n" +
		"bind\t/srv/my photos\n" +
		"volume\tweb-hosting_certs\n"
	if got := string(smallPlan().PlanFile()); got != want {
		t.Errorf("plan file =\n%q\nwant\n%q", got, want)
	}
}

func TestOverride(t *testing.T) {
	want := "# Written by bunhost-backup restore from snapshot 0123abcd. Delete once upgrades are intentional again.\n" +
		"services:\n" +
		"  writer:\n" +
		"    image: python@sha256:feed\n" +
		"# stateless: no recorded digest, not pinned\n"
	if got := string(smallPlan().Override()); got != want {
		t.Errorf("override =\n%s\nwant\n%s", got, want)
	}
}

// stagingTree builds a restored staging root with one bind and one volume.
func stagingTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(rel), mode); err != nil {
			t.Fatal(err)
		}
		// WriteFile's mode is subject to the umask.
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	write("binds/home/xa/projects/web-hosting/.env", 0o600)
	write("binds/home/xa/projects/web-hosting/compose.yml", 0o644)
	write("binds/srv/my photos/a.jpg", 0o644)
	write("volumes/web-hosting_certs/cert.pem", 0o640)
	if err := os.Symlink("compose.yml", filepath.Join(root, "binds/home/xa/projects/web-hosting/link")); err != nil {
		t.Fatal(err)
	}
	return root
}

type tarEntry struct {
	hdr  *tar.Header
	body string
}

func readPayload(t *testing.T, payload []byte) map[string]tarEntry {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	entries := map[string]tarEntry{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		entries[hdr.Name] = tarEntry{hdr, string(body)}
	}
	return entries
}

func TestWritePayload(t *testing.T) {
	root := stagingTree(t)
	p := smallPlan()
	var buf bytes.Buffer
	if err := WritePayload(&buf, root, p); err != nil {
		t.Fatal(err)
	}
	entries := readPayload(t, buf.Bytes())

	apply, ok := entries["apply.sh"]
	if !ok || apply.hdr.Mode != 0o755 || apply.body != string(applyScript) {
		t.Errorf("apply.sh entry = %+v, want the embedded script with mode 0755", apply.hdr)
	}
	if e := entries["plan.txt"]; e.body != string(p.PlanFile()) {
		t.Errorf("plan.txt = %q, want %q", e.body, p.PlanFile())
	}
	if e := entries["compose.override.yml"]; e.body != string(p.Override()) {
		t.Errorf("compose.override.yml = %q, want %q", e.body, p.Override())
	}

	uid, gid := os.Getuid(), os.Getgid()
	for name, mode := range map[string]int64{
		"tree/binds/home/xa/projects/web-hosting/.env":        0o600,
		"tree/binds/home/xa/projects/web-hosting/compose.yml": 0o644,
		"tree/binds/srv/my photos/a.jpg":                      0o644,
		"tree/volumes/web-hosting_certs/cert.pem":             0o640,
	} {
		e, ok := entries[name]
		if !ok {
			t.Errorf("payload lacks %s", name)
			continue
		}
		if e.hdr.Mode != mode || e.hdr.Uid != uid || e.hdr.Gid != gid {
			t.Errorf("%s: mode %o uid %d gid %d, want mode %o uid %d gid %d", name, e.hdr.Mode, e.hdr.Uid, e.hdr.Gid, mode, uid, gid)
		}
		if want := strings.TrimPrefix(name, "tree/"); e.body != want {
			t.Errorf("%s body = %q, want %q", name, e.body, want)
		}
	}
	link := entries["tree/binds/home/xa/projects/web-hosting/link"]
	if link.hdr == nil || link.hdr.Typeflag != tar.TypeSymlink || link.hdr.Linkname != "compose.yml" {
		t.Errorf("link entry = %+v, want a symlink to compose.yml", link.hdr)
	}
	dir := entries["tree/volumes/web-hosting_certs/"]
	if dir.hdr == nil || dir.hdr.Typeflag != tar.TypeDir {
		t.Errorf("volume dir entry = %+v, want a directory", dir.hdr)
	}
}

func TestWritePayloadRejectsUnsafePlans(t *testing.T) {
	root := stagingTree(t)
	bad := map[string]func(p *Plan){
		"relative bind":       func(p *Plan) { p.Binds = []string{"home/xa"} },
		"root bind":           func(p *Plan) { p.Binds = []string{"/"} },
		"unclean bind":        func(p *Plan) { p.Binds = []string{"/home/xa/../etc"} },
		"newline in bind":     func(p *Plan) { p.Binds = []string{"/srv/a\nbind\t/etc"} },
		"tab in workdir":      func(p *Plan) { p.WorkingDir = "/srv/a\tb" },
		"relative workdir":    func(p *Plan) { p.WorkingDir = "web-hosting" },
		"volume with slash":   func(p *Plan) { p.Volumes = []string{"../etc"} },
		"newline in project":  func(p *Plan) { p.Project = "web\nbind\t/etc" },
		"missing staged bind": func(p *Plan) { p.Binds = []string{"/srv/absent"} },
	}
	for name, change := range bad {
		t.Run(name, func(t *testing.T) {
			p := smallPlan()
			change(&p)
			if err := WritePayload(io.Discard, root, p); err == nil {
				t.Errorf("WritePayload accepted plan %+v", p)
			}
		})
	}
}

func TestFindSnapshot(t *testing.T) {
	ids := []string{
		"0123abcd0123abcd0123abcd0123abcd0123abcd0123abcd0123abcd0123abcd",
		"0123ffff0123abcd0123abcd0123abcd0123abcd0123abcd0123abcd0123abcd",
	}
	snaps := []restic.Snapshot{{ID: ids[0]}, {ID: ids[1]}}
	if got, err := findSnapshot(snaps, "0123abcd"); err != nil || got != ids[0] {
		t.Errorf("short id: got %q, %v; want %q", got, err, ids[0])
	}
	if got, err := findSnapshot(snaps, ids[1]); err != nil || got != ids[1] {
		t.Errorf("full id: got %q, %v; want %q", got, err, ids[1])
	}
	if _, err := findSnapshot(snaps, "0123"); err == nil || !strings.Contains(err.Error(), "matches 2 snapshots") {
		t.Errorf("ambiguous prefix: err = %v, want it to say it matches 2 snapshots", err)
	}
	if _, err := findSnapshot(snaps, "beef"); err == nil || !strings.Contains(err.Error(), `snapshot "beef" not found`) {
		t.Errorf("unknown id: err = %v, want not found", err)
	}
	if _, err := findSnapshot(snaps, ""); err == nil {
		t.Error("empty id matched a snapshot")
	}
}

func TestSSHTTYFlag(t *testing.T) {
	if got := sshTTYFlag(true); got != "-t" {
		t.Errorf("terminal: %q, want -t", got)
	}
	if got := sshTTYFlag(false); got != "-T" {
		t.Errorf("no terminal: %q, want -T", got)
	}
}

func TestIsTerminalDevNull(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// /dev/null is a character device like a terminal, so a mode check alone would
	// wrongly pick ssh -t for a non-interactive restore.
	if isTerminal(f) {
		t.Error("isTerminal(/dev/null) = true")
	}
}

func TestNewPlanDedupesServices(t *testing.T) {
	// A scaled service has one container per replica.
	m := manifest.Manifest{Containers: []manifest.Container{
		{Service: "web", ImageDigest: "nginx@sha256:1"},
		{Service: "web", ImageDigest: "nginx@sha256:1"},
		{Service: "worker"},
		{Service: "worker"},
		{Service: "mixed"},
		{Service: "mixed", ImageDigest: "m@sha256:3"},
	}}
	p := NewPlan("id", m)
	wantPins := []Pin{{"mixed", "m@sha256:3"}, {"web", "nginx@sha256:1"}}
	if !reflect.DeepEqual(p.Pins, wantPins) {
		t.Errorf("pins = %+v, want %+v", p.Pins, wantPins)
	}
	if !reflect.DeepEqual(p.Unpinned, []string{"worker"}) {
		t.Errorf("unpinned = %v, want [worker]", p.Unpinned)
	}
}

func TestCheckRefusesSymlinksOnTheWay(t *testing.T) {
	cases := map[string]struct {
		link, to string
		change   func(p *Plan)
	}{
		"bind root":         {link: "binds/home/xa/projects/web-hosting", to: "/root"},
		"bind parent":       {link: "binds/home/xa", to: "/root"},
		"binds dir":         {link: "binds", to: "/"},
		"volume root":       {link: "volumes/web-hosting_certs", to: "/root"},
		"volumes dir":       {link: "volumes", to: "/var/lib"},
		"nested bind's dir": {link: "binds/srv", to: "/etc"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			root := stagingTree(t)
			path := filepath.Join(root, c.link)
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(c.to, path); err != nil {
				t.Fatal(err)
			}
			err := smallPlan().check(root)
			if err == nil || !strings.Contains(err.Error(), "symlink") || !strings.Contains(err.Error(), c.link) {
				t.Errorf("check = %v, want a refusal naming the symlink %s", err, c.link)
			}
		})
	}
}

func TestCheckRefusesSystemBinds(t *testing.T) {
	root := stagingTree(t)
	for _, path := range []string{
		"/etc", "/etc/cron.d", "/usr/local/bin", "/bin", "/sbin", "/lib", "/lib32", "/lib64",
		"/libx32", "/boot", "/root/.ssh", "/proc", "/sys", "/dev", "/run/docker.sock",
		"/var/lib/docker", "/var/lib/docker/volumes/x", "/var/run", "/var/run/docker.sock",
		"/var/lock", "/var/lock/subsys",
	} {
		p := smallPlan()
		p.Binds = append(p.Binds, path)
		err := p.check(root)
		if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "system path") {
			t.Errorf("bind %s: check = %v, want a system path refusal naming it", path, err)
		}
	}
	// Restoring a parent of every app's data would move all of it aside.
	for _, path := range []string{"/var", "/var/lib", "/home"} {
		p := smallPlan()
		p.Binds = append(p.Binds, path)
		err := p.check(root)
		if want := path + " would cover all of "; err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "refusing") {
			t.Errorf("bind %s: check = %v, want a refusal naming it", path, err)
		}
	}
	// Siblings that only share a prefix, and dirs inside the protected parents, are
	// ordinary data.
	for _, rel := range []string{"binds/etcetera", "binds/var/lib/dockerish", "binds/rooted", "binds/var/runner",
		"binds/var/www", "binds/var/lib/app", "binds/home/xa/projects/other", "binds/homes"} {
		if err := os.MkdirAll(filepath.Join(root, rel), 0o755); err != nil {
			t.Fatal(err)
		}
		p := smallPlan()
		p.Binds = append(p.Binds, strings.TrimPrefix(rel, "binds"))
		if err := p.check(root); err != nil {
			t.Errorf("bind %s: check = %v, want it allowed", rel, err)
		}
	}
	p := smallPlan()
	p.WorkingDir = "/root/web-hosting"
	if err := p.check(root); err == nil || !strings.Contains(err.Error(), "system path") {
		t.Errorf("workdir under /root: check = %v, want a system path refusal", err)
	}
}

func TestConfirm(t *testing.T) {
	for input, want := range map[string]bool{
		"yes\n":       true,
		"yes":         true,
		"  yes  \n":   true,
		"no\n":        false,
		"y\n":         false,
		"YES\n":       false,
		"":            false,
		"\n":          false,
		"yesplease\n": false,
	} {
		// What follows the answer is only distinguishable after a newline.
		rest := ""
		if strings.HasSuffix(input, "\n") {
			rest = "left for ssh"
		}
		in := strings.NewReader(input + rest)
		got, err := confirm(in)
		if err != nil {
			t.Errorf("confirm(%q): %v", input, err)
		}
		if got != want {
			t.Errorf("confirm(%q) = %v, want %v", input, got, want)
		}
		// confirm must not swallow what follows the answer, which ssh and sudo read.
		if left, _ := io.ReadAll(in); string(left) != rest {
			t.Errorf("confirm(%q) left %q, want %q untouched", input, left, rest)
		}
	}
}

// snapshotOf backs up a mirror holding stagingTree and a manifest for smallPlan's
// project to a new restic repo, and returns the repo, the mirror path and the ID.
func snapshotOf(t *testing.T) (restic.Repo, string, string) {
	t.Helper()
	bin, err := exec.LookPath("restic")
	if err != nil {
		t.Fatal("restic not on PATH: brew install restic")
	}
	state := t.TempDir()
	mirror := filepath.Join(state, "mirror")
	if err := os.Rename(stagingTree(t), mirror); err != nil {
		t.Fatal(err)
	}
	m := manifest.Manifest{
		Host:       "bunhost",
		Compose:    manifest.Compose{Project: "web-hosting", WorkingDir: "/home/xa/projects/web-hosting"},
		Containers: []manifest.Container{{Service: "writer", ImageDigest: "python@sha256:feed"}, {Service: "stateless"}},
		Volumes:    []manifest.Volume{{Name: "web-hosting_certs"}},
	}
	if err := manifest.Write(filepath.Join(mirror, "manifest.json"), m); err != nil {
		t.Fatal(err)
	}
	password := filepath.Join(state, "password")
	if err := os.WriteFile(password, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := restic.Repo{Bin: bin, Location: filepath.Join(state, "repo"), PasswordFile: password,
		CacheDir: filepath.Join(state, "cache"), Log: io.Discard}
	ctx := context.Background()
	if _, err := repo.InitIfAbsent(ctx); err != nil {
		t.Fatal(err)
	}
	sum, err := repo.Backup(ctx, mirror, "bunhost")
	if err != nil {
		t.Fatal(err)
	}
	return repo, mirror, sum.SnapshotID
}

func answerFile(t *testing.T, answer string) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "answer")
	if err := os.WriteFile(path, []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestRunAsksBeforeSending(t *testing.T) {
	repo, mirror, id := snapshotOf(t)
	const target = "nobody@nowhere.invalid"
	for _, answer := range []string{"no\n", ""} {
		var out bytes.Buffer
		err := Run(context.Background(), repo, mirror, id[:8], target, answerFile(t, answer), &out)
		if err == nil || err.Error() != "restore aborted: the answer was not yes" {
			t.Errorf("answer %q: err = %v, want the abort", answer, err)
		}
		for _, want := range []string{
			"Restore snapshot " + id[:8] + " of web-hosting (bunhost) to " + target + ":\n",
			"  bind:     /home/xa/projects/web-hosting\n",
			"  volume:   web-hosting_certs\n",
			"  pinned:   writer python@sha256:feed\n",
			"  unpinned: stateless\n",
			"Type yes to continue: ",
		} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("answer %q: output lacks %q:\n%s", answer, want, out.String())
			}
		}
		if strings.Contains(out.String(), "== sending") {
			t.Errorf("answer %q: restore went on to send the payload:\n%s", answer, out.String())
		}
	}
	// The pull unit cannot see <state>/restore, so the snapshot is restored there.
	restoreDir := filepath.Join(filepath.Dir(mirror), "restore")
	if info, err := os.Stat(restoreDir); err != nil || info.Mode() != fs.ModeDir|0o700 {
		t.Errorf("%s = %v, %v, want a 0700 dir", restoreDir, info, err)
	}
	if leftover, _ := os.ReadDir(restoreDir); len(leftover) != 0 {
		t.Errorf("restore left %v behind in %s", leftover, restoreDir)
	}
}

func TestRunProceedsOnYes(t *testing.T) {
	repo, mirror, id := snapshotOf(t)
	var out bytes.Buffer
	err := Run(context.Background(), repo, mirror, id[:8], "nobody@nowhere.invalid", answerFile(t, "yes\n"), &out)
	// The .invalid host never resolves, so reaching ssh is as far as it gets.
	var cmdErr *cmdrun.Error
	if !errors.As(err, &cmdErr) || cmdErr.Cmd != "ssh" || !strings.Contains(out.String(), "== sending the payload") {
		t.Errorf("err = %v, want ssh's failure after sending started\n%s", err, out.String())
	}
}
