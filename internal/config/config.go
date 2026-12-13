// Package config loads and validates the back-things-up config file.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"
)

const defaultPath = "/etc/back-things-up/config.toml"

type Config struct {
	Source     Source     `toml:"source"`
	Repository Repository `toml:"repository"`
	Retention  Retention  `toml:"retention"`
	StateDir   string     `toml:"state_dir"`
	ResticPath string     `toml:"restic_path"`
}

type Source struct {
	Host           string   `toml:"host"`
	User           string   `toml:"user"`
	KeyFile        string   `toml:"key_file"`
	KnownHostsFile string   `toml:"known_hosts_file"`
	Excludes       []string `toml:"excludes"`
}

type Repository struct {
	Location     string `toml:"location"`
	PasswordFile string `toml:"password_file"`
}

type Retention struct {
	Daily   int `toml:"daily"`
	Weekly  int `toml:"weekly"`
	Monthly int `toml:"monthly"`
	Yearly  int `toml:"yearly"`
}

// MirrorDir is where the pull mirrors the server's staging dir and what each snapshot holds.
func (c Config) MirrorDir() string {
	return filepath.Join(c.StateDir, "mirror")
}

// Path returns the config file location: $BACK_THINGS_UP_CONFIG or the default.
func Path() string {
	if p := os.Getenv("BACK_THINGS_UP_CONFIG"); p != "" {
		return p
	}
	return defaultPath
}

// Load reads path, applies defaults for absent keys, and validates the result.
func Load(path string) (Config, error) {
	// Defaults are pre-filled so decoding overwrites them only for keys that
	// are present; an explicit retention 0 stays 0 and is validated below.
	cfg := Config{
		Source: Source{
			User:           "back-things-up",
			KeyFile:        "/etc/back-things-up/id_ed25519",
			KnownHostsFile: "/etc/back-things-up/known_hosts",
		},
		Repository: Repository{PasswordFile: "/etc/back-things-up/restic-password"},
		Retention:  Retention{Daily: 7, Weekly: 4, Monthly: 12, Yearly: 5},
		StateDir:   "/var/lib/back-things-up",
		ResticPath: "/usr/local/lib/back-things-up/restic",
	}
	md, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("load config %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return Config{}, fmt.Errorf("config %s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	if cfg.Repository.Location == "" {
		cfg.Repository.Location = filepath.Join(cfg.StateDir, "repo")
	}
	if err := cfg.validate(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

func (c Config) validate() error {
	if c.Source.Host == "" {
		return fmt.Errorf("source.host is required")
	}
	for _, f := range []struct{ name, value string }{{"host", c.Source.Host}, {"user", c.Source.User}} {
		if err := checkDestinationPart(f.value); err != nil {
			return fmt.Errorf("source.%s %q: %w", f.name, f.value, err)
		}
	}
	r := c.Retention
	for _, f := range []struct {
		name  string
		value int
	}{{"daily", r.Daily}, {"weekly", r.Weekly}, {"monthly", r.Monthly}, {"yearly", r.Yearly}} {
		if f.value < 0 {
			return fmt.Errorf("retention.%s must not be negative", f.name)
		}
	}
	if r.Daily+r.Weekly+r.Monthly+r.Yearly == 0 {
		return fmt.Errorf("retention: at least one of daily/weekly/monthly/yearly must be > 0")
	}
	return nil
}

// checkDestinationPart rejects a source user or host that ssh or rsync could read as an
// option, or that would change the user@host: destination they are joined into.
func checkDestinationPart(s string) error {
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("must not start with -")
	}
	for _, r := range s {
		if unicode.IsSpace(r) || r == '@' || r == ':' {
			return fmt.Errorf("must not contain %q", r)
		}
	}
	return nil
}
