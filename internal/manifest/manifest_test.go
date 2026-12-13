package manifest

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const fixtureRoot = "testdata"

func loadFixture(t *testing.T) Manifest {
	t.Helper()
	m, err := Load(fixtureRoot)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func findContainer(t *testing.T, m Manifest, service string) Container {
	t.Helper()
	for _, c := range m.Containers {
		if c.Service == service {
			return c
		}
	}
	t.Fatalf("no container for service %q in %+v", service, m.Containers)
	return Container{}
}

func TestLoadFixture(t *testing.T) {
	m := loadFixture(t)

	if m.Compose.Project != "web-hosting" {
		t.Errorf("project = %q", m.Compose.Project)
	}
	if m.Compose.WorkingDir != "/home/xa/projects/web-hosting" {
		t.Errorf("working dir = %q", m.Compose.WorkingDir)
	}
	wantFiles := []string{"/home/xa/projects/web-hosting/compose.yml"}
	if !reflect.DeepEqual(m.Compose.ConfigFiles, wantFiles) {
		t.Errorf("config files = %v, want %v", m.Compose.ConfigFiles, wantFiles)
	}
	if len(m.Containers) != 2 {
		t.Fatalf("got %d containers, want 2", len(m.Containers))
	}

	web := findContainer(t, m, "web")
	if web.Name != "web-hosting-web-1" {
		t.Errorf("name = %q", web.Name)
	}
	if web.Image != "busybox:1.36" {
		t.Errorf("image = %q", web.Image)
	}
	if web.State != "running" {
		t.Errorf("state = %q", web.State)
	}
	const wantDigest = "busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"
	if web.ImageDigest != wantDigest {
		t.Errorf("digest = %q, want %q", web.ImageDigest, wantDigest)
	}
	wantMounts := []Mount{
		{Type: "bind", Source: "/home/xa/projects/web-hosting/data/site", Destination: "/srv"},
		{Type: "volume", Source: "/var/lib/docker/volumes/web-hosting_webdata/_data", Destination: "/var/data", Name: "web-hosting_webdata"},
	}
	if !reflect.DeepEqual(web.Mounts, wantMounts) {
		t.Errorf("mounts = %+v, want %+v", web.Mounts, wantMounts)
	}

	if !reflect.DeepEqual(m.Volumes, []Volume{{Name: "web-hosting_webdata"}}) {
		t.Errorf("volumes = %+v", m.Volumes)
	}
	wantSQLite := []string{"binds/home/xa/projects/web-hosting/data/site/app.db"}
	if !reflect.DeepEqual(m.SQLite, wantSQLite) {
		t.Errorf("sqlite = %v, want %v", m.SQLite, wantSQLite)
	}
}

func TestLoadNoRepoDigest(t *testing.T) {
	app := findContainer(t, loadFixture(t), "app")
	if app.ImageDigest != "" {
		t.Errorf("digest = %q, want empty", app.ImageDigest)
	}
}

func TestLoadGitInfo(t *testing.T) {
	m := loadFixture(t)
	if !m.Compose.GitDirty {
		t.Error("git dirty = false, want true")
	}
	if len(m.Compose.GitCommit) != 40 {
		t.Errorf("git commit = %q", m.Compose.GitCommit)
	}
	if m.Compose.GitRemote != "https://example.invalid/web-hosting.git" {
		t.Errorf("git remote = %q", m.Compose.GitRemote)
	}
	if m.Host != "bunhost" {
		t.Errorf("host = %q", m.Host)
	}
	want := time.Date(2026, 12, 13, 4, 0, 12, 0, time.UTC)
	if !m.TakenAt.Equal(want) {
		t.Errorf("taken at = %v, want %v", m.TakenAt, want)
	}
}

// copyFixture copies the fixture meta files into a fresh staging root.
func copyFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	meta := filepath.Join(root, "meta")
	if err := os.Mkdir(meta, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(fixtureRoot, "meta"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(fixtureRoot, "meta", e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(meta, e.Name()), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestLoadEmptySQLite(t *testing.T) {
	root := copyFixture(t)
	if err := os.WriteFile(filepath.Join(root, "meta", "sqlite.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.SQLite) != 0 {
		t.Errorf("sqlite = %v, want none", m.SQLite)
	}
}

func TestLoadSplitsConfigFiles(t *testing.T) {
	root := copyFixture(t)
	path := filepath.Join(root, "meta", "containers.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const one = `"com.docker.compose.project.config_files": "/home/xa/projects/web-hosting/compose.yml"`
	const two = `"com.docker.compose.project.config_files": "/home/xa/projects/web-hosting/compose.yml,/home/xa/projects/web-hosting/override.yml"`
	if !strings.Contains(string(data), one) {
		t.Fatal("fixture lacks config_files label")
	}
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(data), one, two)), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/home/xa/projects/web-hosting/compose.yml", "/home/xa/projects/web-hosting/override.yml"}
	if !reflect.DeepEqual(m.Compose.ConfigFiles, want) {
		t.Errorf("config files = %v, want %v", m.Compose.ConfigFiles, want)
	}
}

func TestBindPathsNested(t *testing.T) {
	m := Manifest{
		Compose: Compose{WorkingDir: "/w"},
		Containers: []Container{
			{Mounts: []Mount{
				{Type: "bind", Source: "/w/data/a"},
				{Type: "bind", Source: "/x/b/c"},
				{Type: "volume", Source: "/var/lib/docker/volumes/v/_data", Name: "v"},
			}},
			{Mounts: []Mount{{Type: "bind", Source: "/x/b"}}},
		},
	}
	want := []string{"/w", "/x/b"}
	if got := m.BindPaths(); !reflect.DeepEqual(got, want) {
		t.Errorf("BindPaths = %v, want %v", got, want)
	}
}

func TestBindPathsSiblingPrefixNotNested(t *testing.T) {
	m := Manifest{
		Compose:    Compose{WorkingDir: "/w"},
		Containers: []Container{{Mounts: []Mount{{Type: "bind", Source: "/w2/data"}}}},
	}
	want := []string{"/w", "/w2/data"}
	if got := m.BindPaths(); !reflect.DeepEqual(got, want) {
		t.Errorf("BindPaths = %v, want %v", got, want)
	}
}

func TestBindPathsDashSiblingBeforeNested(t *testing.T) {
	m := Manifest{
		Compose:    Compose{WorkingDir: "/w"},
		Containers: []Container{{Mounts: []Mount{{Type: "bind", Source: "/w-x"}, {Type: "bind", Source: "/w/a"}}}},
	}
	want := []string{"/w", "/w-x"}
	if got := m.BindPaths(); !reflect.DeepEqual(got, want) {
		t.Errorf("BindPaths = %v, want %v", got, want)
	}
}

func TestWriteReadRoundTrip(t *testing.T) {
	m := loadFixture(t)
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := Write(path, m); err != nil {
		t.Fatal(err)
	}
	got, err := Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, m) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", got, m)
	}
}

func TestWriteJSONKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.json")
	if err := Write(path, loadFixture(t)); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"taken_at"`, `"working_dir"`, `"config_files"`, `"git_dirty"`, `"image_digest"`, `"destination"`, `"sqlite"`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("manifest.json lacks %s", key)
		}
	}
}

func TestLoadMissingMeta(t *testing.T) {
	for _, name := range []string{"containers.json", "images.json", "volumes.json", "info.env", "sqlite.txt"} {
		t.Run(name, func(t *testing.T) {
			root := copyFixture(t)
			if err := os.Remove(filepath.Join(root, "meta", name)); err != nil {
				t.Fatal(err)
			}
			_, err := Load(root)
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("err = %v, want error naming %s", err, name)
			}
		})
	}
}

// The mirror holds whatever bunhost sent, so its meta files may be planted symlinks.
func TestLoadRefusesSymlinkedMeta(t *testing.T) {
	root := copyFixture(t)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("taken_at=2026-12-13T04:00:12Z\nhost=leaked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	info := filepath.Join(root, "meta", "info.env")
	if err := os.Remove(info); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, info); err != nil {
		t.Fatal(err)
	}
	_, err := Load(root)
	if err == nil || !strings.Contains(err.Error(), info+" is a symlink") {
		t.Errorf("err = %v, want the symlinked info.env refused", err)
	}
}

func TestLoadRefusesSymlinkedMetaDir(t *testing.T) {
	root := t.TempDir()
	fixtureMeta, err := filepath.Abs(filepath.Join(fixtureRoot, "meta"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fixtureMeta, filepath.Join(root, "meta")); err != nil {
		t.Fatal(err)
	}
	_, err = Load(root)
	if want := filepath.Join(root, "meta") + " is not a directory"; err == nil || err.Error() != want {
		t.Errorf("err = %v, want %q", err, want)
	}
}

func TestLoadRefusesOversizedMeta(t *testing.T) {
	root := copyFixture(t)
	path := filepath.Join(root, "meta", "sqlite.txt")
	if err := os.WriteFile(path, make([]byte, maxFileSize+1), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(root)
	if err == nil || !strings.Contains(err.Error(), path+" is larger than ") {
		t.Errorf("err = %v, want the oversized sqlite.txt refused", err)
	}
}

func TestWriteReplacesPlantedSymlink(t *testing.T) {
	dir := t.TempDir()
	repoConfig := filepath.Join(dir, "repo-config")
	if err := os.WriteFile(repoConfig, []byte("restic config"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "manifest.json")
	if err := os.Symlink(repoConfig, path); err != nil {
		t.Fatal(err)
	}
	m := loadFixture(t)
	if err := Write(path, m); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(repoConfig); string(data) != "restic config" {
		t.Errorf("symlink target = %q, want it untouched", data)
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("manifest.json = %v, %v, want a regular file", info, err)
	}
	if got, err := Read(path); err != nil || !reflect.DeepEqual(got, m) {
		t.Errorf("Read = %+v, %v, want the written manifest", got, err)
	}
}

func TestReadRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.json")
	if err := Write(real, loadFixture(t)); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "manifest.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(link); err == nil || !strings.Contains(err.Error(), "is a symlink") {
		t.Errorf("err = %v, want the symlinked manifest refused", err)
	}
}
