//go:build it

package e2e

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// payloadEntry is one file, dir or symlink of a hand-built restore payload. A payload
// built this way can hold what WritePayload refuses, standing in for a snapshot from a
// compromised host that reaches apply.sh anyway.
type payloadEntry struct {
	name, body, link string
	dir              bool
}

// writePayload builds payload.tar.gz in a temp dir from the repo's apply.sh, plan and
// entries, and returns its path.
func writePayload(t *testing.T, plan string, entries []payloadEntry) string {
	t.Helper()
	script, err := os.ReadFile("../internal/restore/apply.sh")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "payload.tar.gz")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	all := append([]payloadEntry{
		{name: "apply.sh", body: string(script)},
		{name: "plan.txt", body: plan},
		{name: "compose.override.yml", body: "# Written by bunhost-backup restore from snapshot test.\nservices:\n"},
	}, entries...)
	for _, e := range all {
		hdr := &tar.Header{Name: e.name, Mode: 0o644, Typeflag: tar.TypeReg, Size: int64(len(e.body))}
		switch {
		case e.dir:
			hdr = &tar.Header{Name: e.name + "/", Mode: 0o755, Typeflag: tar.TypeDir}
		case e.link != "":
			hdr = &tar.Header{Name: e.name, Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: e.link}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// runApply copies the payload into a fresh dir in c and runs apply.sh there as root,
// the way restore does.
func runApply(t *testing.T, c Container, payload string) (stdout, stderr string, code int) {
	t.Helper()
	dir := "/tmp/" + strings.ReplaceAll(t.Name(), "/", "_")
	c.MustExec(t, "mkdir", dir)
	c.CopyIn(t, payload, dir+"/payload.tar.gz")
	return c.Exec(t, "sh", "-c", `cd "$0" && tar -xzf payload.tar.gz apply.sh && bash apply.sh`, dir)
}

const applyPlan = "project\tapplytest\nworkdir\t/srv/app\nbind\t/srv/app\n"

// TestApply drives apply.sh on a fake bunhost with payloads restore itself would never
// build. /srv/app already holds data each time, so anything wrongly moved aside shows.
func TestApply(t *testing.T) {
	RequireImages(t)
	net := NewNetwork(t)
	host := StartBunhost(t, net, "target")
	fresh := func(t *testing.T) {
		t.Helper()
		host.MustExec(t, "sh", "-c", "rm -rf /srv/* && mkdir /srv/app && echo existing > /srv/app/file")
	}
	asideIn := func(t *testing.T, dir string) string {
		t.Helper()
		return host.MustExec(t, "find", dir, "-maxdepth", "2", "-name", "*.pre-restore-*")
	}
	appTree := []payloadEntry{
		{name: "tree", dir: true}, {name: "tree/binds", dir: true}, {name: "tree/binds/srv", dir: true},
		{name: "tree/binds/srv/app", dir: true}, {name: "tree/binds/srv/app/compose.yml", body: "services: {}\n"},
	}

	refusals := map[string]struct {
		plan    string
		entries []payloadEntry
	}{
		"symlinked workdir": {applyPlan, []payloadEntry{
			{name: "tree", dir: true}, {name: "tree/binds", dir: true}, {name: "tree/binds/srv", dir: true},
			{name: "tree/binds/srv/app", link: "/root"},
		}},
		"symlinked bind parent": {applyPlan, []payloadEntry{
			{name: "tree", dir: true}, {name: "tree/binds", dir: true}, {name: "tree/binds/srv", link: "/etc"},
		}},
		"symlinked workdir inside a bind": {"project\tapplytest\nworkdir\t/srv/app\nbind\t/srv\n", []payloadEntry{
			{name: "tree", dir: true}, {name: "tree/binds", dir: true}, {name: "tree/binds/srv", dir: true},
			{name: "tree/binds/srv/app", link: "/root"},
		}},
		"symlinked volume root": {applyPlan + "volume\tapplytest_data\n", append(append([]payloadEntry{}, appTree...),
			payloadEntry{name: "tree/volumes", dir: true}, payloadEntry{name: "tree/volumes/applytest_data", link: "/root"},
		)},
	}
	for name, c := range refusals {
		t.Run(name, func(t *testing.T) {
			fresh(t)
			stdout, stderr, code := runApply(t, host, writePayload(t, c.plan, c.entries))
			if code == 0 || !strings.Contains(stderr, "symlink") {
				t.Fatalf("apply = exit %d, want a symlink refusal\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			if aside := asideIn(t, "/srv"); aside != "" {
				t.Errorf("a refused apply moved things aside:\n%s", aside)
			}
			if got := host.MustExec(t, "cat", "/srv/app/file"); got != "existing\n" {
				t.Errorf("/srv/app/file = %q, want it left alone", got)
			}
			if _, _, code := host.Exec(t, "docker", "volume", "inspect", "applytest_data"); code == 0 {
				t.Error("a refused apply created the volume")
			}
		})
	}

	t.Run("moves existing override aside", func(t *testing.T) {
		fresh(t)
		entries := append(append([]payloadEntry{}, appTree...),
			payloadEntry{name: "tree/binds/srv/app/compose.override.yml", body: "# from the old host\n"})
		stdout, stderr, code := runApply(t, host, writePayload(t, applyPlan, entries))
		if code != 0 || stderr != "" {
			t.Fatalf("apply = exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		aside := strings.Fields(asideIn(t, "/srv"))
		if len(aside) != 2 {
			t.Fatalf("moved aside %q, want the old /srv/app and the snapshot's override", aside)
		}
		host.MustExec(t, "sh", "-c", `set -- /srv/app/compose.override.yml.pre-restore-* && test "$(cat "$1")" = "# from the old host"`)
		if got := host.MustExec(t, "head", "-n", "1", "/srv/app/compose.override.yml"); !strings.HasPrefix(got, "# Written by bunhost-backup restore") {
			t.Errorf("override = %q, want the payload's", got)
		}
		for _, path := range aside {
			if !strings.Contains(stdout, "  "+path+"\n") {
				t.Errorf("output does not list %s as moved aside:\n%s", path, stdout)
			}
		}
	})

	t.Run("reports an incomplete restore", func(t *testing.T) {
		fresh(t)
		// A regular file where a bind's parent should be makes mkdir -p fail after
		// /srv/app has already been moved aside.
		host.MustExec(t, "sh", "-c", "echo blocker > /srv/blocker")
		plan := applyPlan + "bind\t/srv/blocker/sub\n"
		entries := append(append([]payloadEntry{}, appTree...),
			payloadEntry{name: "tree/binds/srv/blocker", dir: true}, payloadEntry{name: "tree/binds/srv/blocker/sub", dir: true})
		stdout, stderr, code := runApply(t, host, writePayload(t, plan, entries))
		if code == 0 {
			t.Fatalf("apply = exit 0, want a failure\nstdout:\n%s", stdout)
		}
		aside := strings.TrimSpace(asideIn(t, "/srv"))
		if !strings.HasPrefix(aside, "/srv/app.pre-restore-") || !strings.Contains(stderr, "restore incomplete") || !strings.Contains(stderr, "  "+aside+"\n") {
			t.Errorf("stderr = %q, want restore incomplete listing %s", stderr, aside)
		}
	})
}
