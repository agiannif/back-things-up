// Package manifest builds manifest.json from the raw docker and git metadata that
// The server's prepare script writes to staging/meta, and reads and writes it.
package manifest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/agiannif/back-things-up/internal/safefile"
)

type Manifest struct {
	TakenAt    time.Time   `json:"taken_at"`
	Host       string      `json:"host"`
	Compose    Compose     `json:"compose"`
	Containers []Container `json:"containers"`
	Volumes    []Volume    `json:"volumes"`
	SQLite     []string    `json:"sqlite"`
}

type Compose struct {
	WorkingDir  string   `json:"working_dir"`
	ConfigFiles []string `json:"config_files"`
	Project     string   `json:"project"`
	GitRemote   string   `json:"git_remote"`
	GitCommit   string   `json:"git_commit"`
	GitDirty    bool     `json:"git_dirty"`
}

type Container struct {
	Name        string  `json:"name"`
	Service     string  `json:"service"`
	Image       string  `json:"image"`
	ImageDigest string  `json:"image_digest"`
	State       string  `json:"state"`
	Mounts      []Mount `json:"mounts"`
}

// Mount.Name is set for named volumes only.
type Mount struct {
	Type        string `json:"type"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Name        string `json:"name,omitempty"`
}

type Volume struct {
	Name string `json:"name"`
}

// maxFileSize caps what Load and Read take from a meta file or manifest.json, which
// come from the server: a planted huge file would otherwise be read into memory whole.
const maxFileSize = 16 << 20

const (
	labelProject     = "com.docker.compose.project"
	labelWorkingDir  = "com.docker.compose.project.working_dir"
	labelConfigFiles = "com.docker.compose.project.config_files"
	labelService     = "com.docker.compose.service"
)

// The subsets of docker's inspect output that Load needs.
type inspectedContainer struct {
	Name   string `json:"Name"`
	Image  string `json:"Image"`
	State  struct{ Status string }
	Config struct {
		Image  string
		Labels map[string]string
	}
	Mounts []struct {
		Type        string
		Name        string
		Source      string
		Destination string
	}
}

type inspectedImage struct {
	ID          string `json:"Id"`
	RepoDigests []string
}

// Load builds a Manifest from the files in stagingRoot/meta.
func Load(stagingRoot string) (Manifest, error) {
	meta := filepath.Join(stagingRoot, "meta")
	if info, err := os.Lstat(meta); err != nil {
		return Manifest{}, err
	} else if !info.IsDir() {
		return Manifest{}, fmt.Errorf("%s is not a directory", meta)
	}
	// safefile's errors name the file.
	read := func(name string) ([]byte, error) {
		return safefile.ReadAll(filepath.Join(meta, name), maxFileSize)
	}
	decode := func(name string, v any) error {
		data, err := read(name)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, v); err != nil {
			return fmt.Errorf("parse %s: %w", filepath.Join(meta, name), err)
		}
		return nil
	}

	var containers []inspectedContainer
	var images []inspectedImage
	var volumes []Volume
	if err := decode("containers.json", &containers); err != nil {
		return Manifest{}, err
	}
	if err := decode("images.json", &images); err != nil {
		return Manifest{}, err
	}
	if err := decode("volumes.json", &volumes); err != nil {
		return Manifest{}, err
	}
	info, err := read("info.env")
	if err != nil {
		return Manifest{}, err
	}
	sqlite, err := read("sqlite.txt")
	if err != nil {
		return Manifest{}, err
	}

	m := Manifest{Containers: []Container{}, Volumes: []Volume{}, SQLite: []string{}}
	if err := applyInfo(&m, info); err != nil {
		return Manifest{}, fmt.Errorf("parse %s: %w", filepath.Join(meta, "info.env"), err)
	}
	for _, c := range containers {
		labels := c.Config.Labels
		if m.Compose.Project == "" {
			m.Compose.Project = labels[labelProject]
			m.Compose.WorkingDir = labels[labelWorkingDir]
			if files := labels[labelConfigFiles]; files != "" {
				m.Compose.ConfigFiles = strings.Split(files, ",")
			}
		}
		out := Container{
			Name:        strings.TrimPrefix(c.Name, "/"),
			Service:     labels[labelService],
			Image:       c.Config.Image,
			ImageDigest: imageDigest(c, images),
			State:       c.State.Status,
			Mounts:      []Mount{},
		}
		for _, mt := range c.Mounts {
			out.Mounts = append(out.Mounts, Mount{Type: mt.Type, Source: mt.Source, Destination: mt.Destination, Name: mt.Name})
		}
		m.Containers = append(m.Containers, out)
	}
	m.Volumes = append(m.Volumes, volumes...)
	for _, line := range strings.Split(string(sqlite), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			m.SQLite = append(m.SQLite, line)
		}
	}
	return m, nil
}

// applyInfo sets the fields of m that come from info.env's key=value lines.
func applyInfo(m *Manifest, info []byte) error {
	scanner := bufio.NewScanner(strings.NewReader(string(info)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("line %q is not key=value", line)
		}
		switch key {
		case "taken_at":
			t, err := time.Parse(time.RFC3339, value)
			if err != nil {
				return fmt.Errorf("taken_at: %w", err)
			}
			m.TakenAt = t
		case "host":
			m.Host = value
		case "git_commit":
			m.Compose.GitCommit = value
		case "git_dirty":
			m.Compose.GitDirty = value == "true"
		case "git_remote":
			m.Compose.GitRemote = value
		}
	}
	return scanner.Err()
}

// imageDigest returns the RepoDigest of the container's image, preferring one whose
// repository matches the image name the container was created from. Locally built
// images have no RepoDigests, so their digest is empty.
func imageDigest(c inspectedContainer, images []inspectedImage) string {
	for _, img := range images {
		if img.ID != c.Image || len(img.RepoDigests) == 0 {
			continue
		}
		repo := imageRepo(c.Config.Image)
		for _, d := range img.RepoDigests {
			if strings.HasPrefix(d, repo+"@") {
				return d
			}
		}
		return img.RepoDigests[0]
	}
	return ""
}

// imageRepo strips the tag and digest from an image reference.
func imageRepo(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		ref = ref[:i]
	}
	return ref
}

// BindPaths returns the host paths prepare copies from: the compose working dir plus
// each bind mount source, sorted, with paths nested inside another listed path dropped.
func (m Manifest) BindPaths() []string {
	seen := map[string]bool{}
	var paths []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	add(m.Compose.WorkingDir)
	for _, c := range m.Containers {
		for _, mt := range c.Mounts {
			if mt.Type == "bind" {
				add(mt.Source)
			}
		}
	}
	sort.Strings(paths)
	var out []string
	for _, p := range paths {
		if !nestedInAny(p, out) {
			out = append(out, p)
		}
	}
	return out
}

func nestedInAny(path string, parents []string) bool {
	for _, parent := range parents {
		if strings.HasPrefix(path, parent+"/") {
			return true
		}
	}
	return false
}

// Write replaces whatever is at path, never writing through a symlink planted there.
func Write(path string, m Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return safefile.Replace(path, append(data, '\n'), 0o644)
}

func Read(path string) (Manifest, error) {
	data, err := safefile.ReadAll(path, maxFileSize)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return m, nil
}
