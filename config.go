package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A profile is one ProxySQL to watch: ~/.config/proxysql-top/<name>.conf with key = value lines.
//
//	addr            = 127.0.0.1:6032
//	credentials     = ~/path/to/stats.credentials   # 'user: ' and 'password: ' lines
//	name            = shop                          # header label
//	compose_project = shop                          # shortens client container names
//	cap             = 20                            # ProxySQL's connection cap to MySQL
//	interval        = 1s
//
// Flags override the profile.
var profileKeys = []string{"addr", "credentials", "name", "compose_project", "cap", "interval"}

func configDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "proxysql-top")
}

func profilePath(name string) string {
	return filepath.Join(configDir(), name+".conf")
}

// loadProfile reads a profile. A missing "default" profile is fine; any other missing one is an error.
func loadProfile(name string) (map[string]string, error) {
	values := map[string]string{}
	path := profilePath(name)
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) && name == "default" {
			return values, nil
		}
		return nil, err
	}
	defer f.Close()

	known := map[string]bool{}
	for _, k := range profileKeys {
		known[k] = true
	}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || !known[k] {
			return nil, fmt.Errorf("%s:%d: expected one of %s = value", path, n, strings.Join(profileKeys, ", "))
		}
		values[k] = v
	}
	return values, sc.Err()
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return p
}
