package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadErr(t *testing.T, body, want string) {
	t.Helper()
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want containing %q", err, want)
	}
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, "[source]\nhost = \"bunhost.example\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Source: Source{
			Host:           "bunhost.example",
			User:           "bunhost-backup",
			KeyFile:        "/etc/bunhost-backup/id_ed25519",
			KnownHostsFile: "/etc/bunhost-backup/known_hosts",
		},
		Repository: Repository{
			Location:     "/var/lib/bunhost-backup/repo",
			PasswordFile: "/etc/bunhost-backup/restic-password",
		},
		Retention:  Retention{Daily: 7, Weekly: 4, Monthly: 12, Yearly: 5},
		StateDir:   "/var/lib/bunhost-backup",
		ResticPath: "/usr/local/lib/bunhost-backup/restic",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got %+v\nwant %+v", cfg, want)
	}
}

func TestLoadRepositoryLocationFollowsStateDir(t *testing.T) {
	cfg, err := Load(writeConfig(t, "state_dir = \"/srv/bb\"\n[source]\nhost = \"h\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Repository.Location != "/srv/bb/repo" {
		t.Errorf("Location = %q", cfg.Repository.Location)
	}
	if cfg.MirrorDir() != "/srv/bb/mirror" {
		t.Errorf("MirrorDir() = %q", cfg.MirrorDir())
	}
}

func TestLoadFull(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
state_dir = "/srv/bb"
restic_path = "/opt/restic"

[source]
host = "bunhost.example"
user = "backup"
key_file = "/k"
known_hosts_file = "/kh"
excludes = ["binds/**/data/asoftfacade/ghost/logs/"]

[repository]
location = "/var/lib/bunhost-backup/repo"
password_file = "/etc/bunhost-backup/restic-password"

[retention]
daily = 1
weekly = 2
monthly = 3
yearly = 0
`))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Source: Source{
			Host: "bunhost.example", User: "backup", KeyFile: "/k", KnownHostsFile: "/kh",
			Excludes: []string{"binds/**/data/asoftfacade/ghost/logs/"},
		},
		Repository: Repository{
			Location:     "/var/lib/bunhost-backup/repo",
			PasswordFile: "/etc/bunhost-backup/restic-password",
		},
		Retention:  Retention{Daily: 1, Weekly: 2, Monthly: 3, Yearly: 0},
		StateDir:   "/srv/bb",
		ResticPath: "/opt/restic",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got %+v\nwant %+v", cfg, want)
	}
}

func TestLoadSpecExample(t *testing.T) {
	cfg, err := Load(writeConfig(t, `
[source]
host = "bunhost.example"        # ssh target, user is "bunhost-backup"
excludes = ["binds/**/data/asoftfacade/ghost/logs/"]

[repository]
location = "/var/lib/bunhost-backup/repo"   # phase 2: change to the NAS
password_file = "/etc/bunhost-backup/restic-password"

[retention]
daily = 7
weekly = 4
monthly = 12
yearly = 5
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Source.Host != "bunhost.example" || cfg.Retention != (Retention{7, 4, 12, 5}) ||
		len(cfg.Source.Excludes) != 1 || cfg.Source.User != "bunhost-backup" {
		t.Errorf("got %+v", cfg)
	}
}

func TestLoadMissingHost(t *testing.T) {
	loadErr(t, "[retention]\ndaily = 7\n", "source.host is required")
}

// The user and host become ssh's and rsync's user@host argument, so anything that
// could turn into an option or change the destination is rejected.
func TestLoadRejectsUnsafeSourceNames(t *testing.T) {
	for _, bad := range []string{"-oProxyCommand=x", "bun host", "bun\thost", "a@b", "a:b", "bunhost\n"} {
		for _, key := range []string{"host", "user"} {
			t.Run(key+" "+bad, func(t *testing.T) {
				body := "[source]\nhost = \"bunhost\"\n" + key + " = " + strconv.Quote(bad) + "\n"
				if key == "host" {
					body = "[source]\nhost = " + strconv.Quote(bad) + "\n"
				}
				loadErr(t, body, "source."+key)
			})
		}
	}
}

func TestLoadAcceptsTypicalSourceNames(t *testing.T) {
	cfg, err := Load(writeConfig(t, "[source]\nhost = \"bunhost-1.example.com\"\nuser = \"bunhost_backup\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Source.Host != "bunhost-1.example.com" || cfg.Source.User != "bunhost_backup" {
		t.Errorf("source = %+v", cfg.Source)
	}
}

func TestLoadRejectsZeroRetention(t *testing.T) {
	loadErr(t, "[source]\nhost = \"h\"\n[retention]\ndaily = 0\nweekly = 0\nmonthly = 0\nyearly = 0\n",
		"retention: at least one of daily/weekly/monthly/yearly must be > 0")
}

func TestLoadRejectsNegativeRetention(t *testing.T) {
	loadErr(t, "[source]\nhost = \"h\"\n[retention]\nweekly = -1\n", "retention.weekly")
}

func TestLoadUnknownKey(t *testing.T) {
	loadErr(t, "[source]\nhost = \"h\"\nbogus_key = 1\n", "source.bogus_key")
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.toml")); err == nil {
		t.Fatal("want error")
	}
}

func TestPath(t *testing.T) {
	t.Setenv("BUNHOST_BACKUP_CONFIG", "/x/y.toml")
	if got := Path(); got != "/x/y.toml" {
		t.Errorf("Path() = %q", got)
	}
	t.Setenv("BUNHOST_BACKUP_CONFIG", "")
	if got := Path(); got != "/etc/bunhost-backup/config.toml" {
		t.Errorf("Path() = %q", got)
	}
}
