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
	cfg, err := Load(writeConfig(t, "[source]\nhost = \"server.example\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		Source: Source{
			Host:           "server.example",
			User:           "back-things-up",
			KeyFile:        "/etc/back-things-up/id_ed25519",
			KnownHostsFile: "/etc/back-things-up/known_hosts",
		},
		Repository: Repository{
			Location:     "/var/lib/back-things-up/repo",
			PasswordFile: "/etc/back-things-up/restic-password",
		},
		Retention:  Retention{Daily: 7, Weekly: 4, Monthly: 12, Yearly: 5},
		StateDir:   "/var/lib/back-things-up",
		ResticPath: "/usr/local/lib/back-things-up/restic",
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
host = "server.example"
user = "backup"
key_file = "/k"
known_hosts_file = "/kh"
excludes = ["binds/**/logs/"]

[repository]
location = "/var/lib/back-things-up/repo"
password_file = "/etc/back-things-up/restic-password"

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
			Host: "server.example", User: "backup", KeyFile: "/k", KnownHostsFile: "/kh",
			Excludes: []string{"binds/**/logs/"},
		},
		Repository: Repository{
			Location:     "/var/lib/back-things-up/repo",
			PasswordFile: "/etc/back-things-up/restic-password",
		},
		Retention:  Retention{Daily: 1, Weekly: 2, Monthly: 3, Yearly: 0},
		StateDir:   "/srv/bb",
		ResticPath: "/opt/restic",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got %+v\nwant %+v", cfg, want)
	}
}

func TestLoadShippedExample(t *testing.T) {
	cfg, err := Load("../../deployments/native/config.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Source.Host != "server.example.com" || cfg.Retention != (Retention{7, 4, 12, 5}) ||
		len(cfg.Source.Excludes) != 0 || cfg.Source.User != "back-things-up" {
		t.Errorf("got %+v", cfg)
	}
}

func TestLoadMissingHost(t *testing.T) {
	loadErr(t, "[retention]\ndaily = 7\n", "source.host is required")
}

// The user and host become ssh's and rsync's user@host argument, so anything that
// could turn into an option or change the destination is rejected.
func TestLoadRejectsUnsafeSourceNames(t *testing.T) {
	for _, bad := range []string{"-oProxyCommand=x", "my host", "my\thost", "a@b", "a:b", "server\n"} {
		for _, key := range []string{"host", "user"} {
			t.Run(key+" "+bad, func(t *testing.T) {
				body := "[source]\nhost = \"server\"\n" + key + " = " + strconv.Quote(bad) + "\n"
				if key == "host" {
					body = "[source]\nhost = " + strconv.Quote(bad) + "\n"
				}
				loadErr(t, body, "source."+key)
			})
		}
	}
}

func TestLoadAcceptsTypicalSourceNames(t *testing.T) {
	cfg, err := Load(writeConfig(t, "[source]\nhost = \"server-1.example.com\"\nuser = \"back_things_up\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Source.Host != "server-1.example.com" || cfg.Source.User != "back_things_up" {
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
	t.Setenv("BACK_THINGS_UP_CONFIG", "/x/y.toml")
	if got := Path(); got != "/x/y.toml" {
		t.Errorf("Path() = %q", got)
	}
	t.Setenv("BACK_THINGS_UP_CONFIG", "")
	if got := Path(); got != "/etc/back-things-up/config.toml" {
		t.Errorf("Path() = %q", got)
	}
}
