package config

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoad_LookupOrder(t *testing.T) {
	base := t.TempDir()
	env := filepath.Join(base, "custom.toml")
	xdg := filepath.Join(base, "xdg")
	write(t, env, `data_dir = "/from-env"`)
	write(t, filepath.Join(xdg, "diskmap", "config.toml"), `data_dir = "/from-xdg"`)
	write(t, filepath.Join(base, ".config", "diskmap", "config.toml"), `data_dir = "/from-home"`)
	t.Setenv("HOME", base)

	for _, tc := range []struct{ name, env, xdg, want string }{
		{"DISKMAP_CONFIG first", env, xdg, "/from-env"},
		{"then XDG_CONFIG_HOME", "", xdg, "/from-xdg"},
		{"then ~/.config", "", "", "/from-home"},
		{"missing DISKMAP_CONFIG file is an error", filepath.Join(base, "nope.toml"), xdg, ""},
		{"missing XDG file is an error", "", filepath.Join(base, "nope"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DISKMAP_CONFIG", tc.env)
			t.Setenv("XDG_CONFIG_HOME", tc.xdg)
			cfg, err := Load()
			if tc.want == "" {
				if err == nil {
					t.Fatalf("fell back to %s", cfg.Path)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.DataDir != tc.want {
				t.Errorf("data_dir = %q, want %q", cfg.DataDir, tc.want)
			}
		})
	}
}

func TestLoad_ExpandsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	write(t, path, `
data_dir = "~/data"
[scan]
roots = ["~/scan"]
exclude = ["~", "/abs/", "~/a/b"]
[destinations.ext]
root = "~/ext"
rust_targets = "~/ext/rust"
volume_uuid = "some-uuid"
`)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	dest, err := cfg.RustTargets()
	if err != nil {
		t.Fatal(err)
	}
	got := append([]string{cfg.DataDir, dest.Root, dest.RustTargets, dest.VolumeUUID, cfg.Scan.Roots[0]}, cfg.Scan.Exclude...)
	want := []string{home + "/data", home + "/ext", home + "/ext/rust", "some-uuid", home + "/scan", home, "/abs", home + "/a/b"}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("path %d = %q, want %q", i, got[i], want[i])
		}
	}

	for _, bad := range []string{"relative/dir", "~other/dir"} {
		write(t, path, `data_dir = "`+bad+`"`)
		if _, err := Load(); err == nil {
			t.Errorf("data_dir %q was accepted", bad)
		}
	}
}

var examples = []string{"../../config.example.toml", "../../config.linux.example.toml"}

func TestLoad_ExampleConfigs(t *testing.T) {
	for _, path := range examples {
		cfg, err := LoadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cfg.RustTargets(); err != nil {
			t.Errorf("%s: %v", path, err)
		}
	}
}

func TestRustTargets_RejectsUnusableDestinations(t *testing.T) {
	ok := Destination{Root: "/ext", RustTargets: "/ext/rust"}
	for name, dests := range map[string]map[string]Destination{
		"none":         {"nas": {Root: "/nas"}},
		"two":          {"a": ok, "b": ok},
		"outside root": {"a": {Root: "/ext", RustTargets: "/extra/rust"}},
		"no root":      {"a": {RustTargets: "/ext/rust"}},
	} {
		if _, err := (&Config{Destinations: dests}).RustTargets(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLoad_OneFilesystemUnlessTurnedOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	for body, want := range map[string]bool{"": true, "[scan]\none_filesystem = true": true, "[scan]\none_filesystem = false": false} {
		write(t, path, body)
		if cfg, err := Load(); err != nil || cfg.Scan.OneFilesystem != want {
			t.Errorf("%q: %v, %v, want %v", body, cfg, err, want)
		}
	}
}

func TestLoad_Rules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	for body, want := range map[string]Rules{
		"":                                     {90, 365, 1 << 30},
		"[rules]":                              {90, 365, 1 << 30},
		"[rules]\nstale_days = 30":             {30, 365, 1 << 30},
		"[rules]\nstale_days = 0":              {0, 365, 1 << 30},
		"[rules]\nnas_after_days = 0":          {90, 0, 1 << 30},
		"[rules]\nmin_unused_size = 0":         {90, 365, 0},
		"[rules]\nmin_unused_size = '0 B'":     {90, 365, 0},
		"[rules]\nmin_unused_size = '500 MB'":  {90, 365, 500_000_000},
		"[rules]\nmin_unused_size = '1.5GiB'":  {90, 365, 3 << 29},
		"[rules]\nmin_unused_size = '20 tib'":  {90, 365, 20 << 40},
		"[rules]\nmin_unused_size = '4096 B'":  {90, 365, 4096},
		"[rules]\nmin_unused_size = '512 KiB'": {90, 365, 512 << 10},
	} {
		write(t, path, body)
		if cfg, err := Load(); err != nil || cfg.Rules != want {
			t.Errorf("%q: %+v, %v, want %+v", body, cfg, err, want)
		}
	}
	for _, bad := range []string{
		"stale_days = -1", "stale_days = 1.5", "stale_days = '90'", "nas_after_days = -1",
		"min_unused_size = -1", "min_unused_size = '-1 GiB'", "min_unused_size = 1073741824", "min_unused_size = '1024'",
		"min_unused_size = 1.5", "min_unused_size = ''", "min_unused_size = 'GiB'", "min_unused_size = '1 gigabyte'",
		"min_unused_size = '1,5 GiB'", "min_unused_size = '9 EiB'", "min_unused_size = true",
	} {
		write(t, path, "[rules]\n"+bad)
		if cfg, err := Load(); err == nil {
			t.Errorf("%s was accepted as %+v", bad, cfg.Rules)
		}
	}
}

func TestLoad_ExamplesShowTheDefaultRules(t *testing.T) {
	for _, path := range examples {
		if cfg, err := LoadFile(path); err != nil || cfg.Rules != defaultRules() {
			t.Errorf("%s: rules = %+v, %v", path, cfg, err)
		}
	}
}

func TestLoad_Mirror(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	write(t, path, "[destinations.nas]\nroot = '~/nas'\n[destinations.nas.mirror]\n'~/a/' = '~/nas/A'\n'/b' = '~/nas'")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Destinations["nas"].Mirror, map[string]string{home + "/a": home + "/nas/A", "/b": home + "/nas"}; !maps.Equal(got, want) {
		t.Errorf("mirror = %v, want %v", got, want)
	}
	write(t, path, "[destinations.nas]\nroot = '/nas'\nmirror.'/a' = '/nas/a'")
	if cfg, err := Load(); err != nil || cfg.Destinations["nas"].Mirror["/a"] != "/nas/a" {
		t.Errorf("dotted keys: %+v, %v", cfg, err)
	}
	write(t, path, "[destinations.nas]\nmirror = {'/a' = '/nas'}")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "root is not set") {
		t.Errorf("without root: %v", err)
	}
	for _, bad := range []string{
		"root = '/nas'\nmirror = 'text'", "root = '/nas'\nmirror = 1", "root = '/nas'\nmirror = ['/a']", "root = '/nas'\nmirror = {'/a' = 1}",
		"root = '/nas'\n[[destinations.nas.mirror]]\n'/a' = '/nas/a'",
		"root = '/nas'\nmirror = {'/a' = '/other'}", "root = '/nas'\nmirror = {'/a' = '/nas/../b'}", "mirror = {'/a' = '/nas'}",
		"root = '/nas'\nmirror = {'a' = '/nas/a'}", "root = '/nas'\nmirror = {'/a' = 'a'}", "root = '/nas'\nmirror = {'' = '/nas/a'}",
		"root = '/nas'\nmirror = {'/a' = ''}", "root = '/nas'\nmirror = {'~/a' = '/nas/a', '~/a/' = '/nas/b'}",
	} {
		write(t, path, "[destinations.nas]\n"+bad)
		if _, err := Load(); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestLoad_Taken(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	const nas = "[destinations.nas]\nroot = '/nas'\nmirror = {'~/a' = '/nas/a', '~/a/in' = '/nas/in', '/b' = '/nas/b'}\n"
	for body, want := range map[string][]string{
		"":                              nil,
		"[destinations.nas.taken]":      nil,
		"taken = {'~/a' = 'refuse'}":    nil,
		"taken.'/b/' = 'keep-both'":     {"/b"},
		"taken = {'~/a' = 'keep-both'}": {home + "/a"},
		"[destinations.nas.taken]\n'~/a/' = 'keep-both'\n'~/a/in' = 'refuse'\n'/b' = 'keep-both'": {home + "/a", "/b"},
	} {
		write(t, path, nas+body)
		cfg, err := Load()
		if err != nil {
			t.Errorf("%q: %v", body, err)
			continue
		}
		for _, folder := range []string{home + "/a", home + "/a/in", "/b"} {
			if got := cfg.Destinations["nas"].KeepsBoth(folder); got != slices.Contains(want, folder) {
				t.Errorf("%q: keeps both for %s = %v", body, folder, got)
			}
		}
	}

	const values = `config destinations.nas.taken: "~/a" must be "refuse" or "keep-both"`
	const table = "config destinations.nas.taken: must be a table of folders"
	for body, want := range map[string]string{
		"taken = {'~/a' = 'replace'}":                      values,
		"taken = {'~/a' = 'Keep-Both'}":                    values,
		"taken = {'~/a' = ''}":                             values,
		"taken = {'~/a' = true}":                           values,
		"taken = {'~/a' = ['keep-both']}":                  values,
		"taken = {'~/c' = 'keep-both'}":                    `config destinations.nas.taken: "~/c" is not one of the folders in mirror`,
		"taken = {'/b/sub' = 'refuse'}":                    `config destinations.nas.taken: "/b/sub" is not one of the folders in mirror`,
		"taken = {'' = 'refuse'}":                          `config destinations.nas.taken: "" is not one of the folders in mirror`,
		"taken = {'a' = 'refuse'}":                         "config destinations.nas.taken: path must be absolute or start with ~/: a",
		"taken = {'~/a' = 'refuse', '~/a/' = 'keep-both'}": "config destinations.nas.taken: " + home + "/a is listed twice",
		"taken = 'keep-both'":                              table,
		"[[destinations.nas.taken]]\n'~/a' = 'refuse'":     table,
	} {
		write(t, path, nas+body)
		if _, err := Load(); err == nil || err.Error() != want {
			t.Errorf("%q: %v, want %s", body, err, want)
		}
	}
}

func TestLoad_Protect(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := filepath.Join(home, "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	for body, want := range map[string][]string{
		"":                      nil,
		"[protect]":             nil,
		"[protect]\npaths = []": {},
		"[protect]\npaths = ['~/a/', '/b/../c', '~']": {home + "/a", "/c", home},
		"protect.paths = ['/a']\n[scan]\nroots = []":  {"/a"},
		"[other]\nkey = 1":                            nil,
	} {
		write(t, path, body)
		if cfg, err := Load(); err != nil || !slices.Equal(cfg.Protect.Paths, want) {
			t.Errorf("%q: %+v, %v, want %q", body, cfg, err, want)
		}
	}
	for _, bad := range []string{
		"protect = ['/a']", "protect = '/a'", "[[protect]]\npaths = ['/a']", "[protect]\npaths = '/a'", "[protect]\npaths = [1]",
		"[protect]\npaths = ['']", "[protect]\npaths = ['a']", "[protect]\npath = ['/a']", "[protect]\nprojects = ['/a']",
		"[protected]\npaths = ['/a']", "[scan]\nprotect = ['/a']", "[destinations.nas]\nprotect = ['/a']", "[other]\nprotect.paths = ['/a']",
	} {
		write(t, path, bad)
		if cfg, err := Load(); err == nil {
			t.Errorf("%q was accepted as %+v", bad, cfg.Protect)
		}
	}
}

func TestLoad_HistoryBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	for body, want := range map[string]Size{
		"":                              10 << 30,
		"[history]":                     10 << 30,
		"[history]\nbudget = 0":         0,
		"[history]\nbudget = '500 MB'":  500_000_000,
		"[history]\nbudget = '1.5 TiB'": 3 << 39,
	} {
		write(t, path, body)
		if cfg, err := Load(); err != nil || cfg.History.Budget != want {
			t.Errorf("%q: %+v, %v, want %d", body, cfg, err, want)
		}
	}
	for _, bad := range []string{"10737418240", "'10'", "-1", "'-1 GiB'", "''", "'lots'", "'1,5 GiB'", "true"} {
		write(t, path, "[history]\nbudget = "+bad)
		if cfg, err := Load(); err == nil {
			t.Errorf("%s was accepted as %d", bad, cfg.History.Budget)
		}
	}
	if cfg, err := LoadFile("../../config.example.toml"); err != nil || cfg.History.Budget != 10<<30 {
		t.Errorf("the example doesn't show the default: %+v, %v", cfg, err)
	}
}

func TestMemory_Limit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	for body, want := range map[string]Size{
		"":                             0,
		"[memory]":                     0,
		"[memory]\nlimit = 0":          0,
		"[memory]\nlimit = '1 B'":      1,
		"[memory]\nlimit = '4 GiB'":    4 << 30,
		"[Memory]\nLimit = '500 MB'":   500_000_000,
		"memory.limit = '1 KiB'":       1 << 10,
		"[other]\nkey = 1":             0,
		"[destinations.memory]\nx = 1": 0,
	} {
		write(t, path, body)
		cfg, err := Load()
		alone, aloneErr := MemoryLimit()
		if err != nil || aloneErr != nil || cfg.Memory.Limit != want || alone != want {
			t.Errorf("%q: %+v, %v, alone %d, %v, want %d", body, cfg, err, alone, aloneErr, want)
		}
	}
	const unknown, size = "config: unknown setting ", "is not a size such as"
	for bad, want := range map[string]string{
		"[memory]\nlimt = '4 GiB'":                   unknown + "memory.limt. The memory limit goes in limit under [memory]",
		"[memory]\nlimit = '4 GiB'\nmax = 1":         unknown + "memory.max",
		"[memroy]\n[memory_limit]\nlimit = '1 GiB'":  unknown + "memory_limit",
		"[scan]\nmemory.limit = '4 GiB'":             unknown + "scan.memory",
		"[destinations.nas]\nmemory.limit = '4 GiB'": unknown + "destinations.nas.memory",
		"memory = '4 GiB'":                           "load config " + path,
		"[[memory]]\nlimit = '4 GiB'":                "load config " + path,
		"[memory]\nlimit = '4 gigabyte'":             size,
		"[memory]\nlimit = '-4 GiB'":                 size,
		"[memory]\nlimit = '1,5 GiB'":                size,
		"[memory]\nlimit = ''":                       size,
		"[memory]\nlimit = 4":                        "needs a unit",
		"[memory]\nlimit = '4096'":                   "needs a unit",
	} {
		write(t, path, bad)
		if cfg, err := Load(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %+v, %v, want %q", bad, cfg, err, want)
		}
		if limit, err := MemoryLimit(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q alone: %d, %v, want %q", bad, limit, err, want)
		}
	}
}

func TestMemory_LimitAloneNeedsNothingElse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	if limit, err := MemoryLimit(); err != nil || limit != 0 {
		t.Errorf("without a config: %d, %v", limit, err)
	}
	write(t, path, "data_dir = 'relative'\n[rules]\nstale_days = -1\n[memory]\nlimit = '1 GiB'")
	if limit, err := MemoryLimit(); err != nil || limit != 1<<30 {
		t.Errorf("with other mistakes: %d, %v", limit, err)
	}
}
