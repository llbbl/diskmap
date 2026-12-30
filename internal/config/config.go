// Package config finds and loads the diskmap config file.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config holds the settings the current commands use; other keys are ignored.
type Config struct {
	// Path is the file the config was read from.
	Path    string `toml:"-"`
	DataDir string `toml:"data_dir"`
	Scan    struct {
		Roots   []string `toml:"roots"`
		Exclude []string `toml:"exclude"`
		// OneFilesystem is true unless the config says otherwise.
		OneFilesystem bool `toml:"one_filesystem"`
	} `toml:"scan"`
	History struct {
		// Budget is how much space the index files may take before there is a warning, or 0 for no limit.
		Budget Size `toml:"budget"`
	} `toml:"history"`
	Memory  Memory `toml:"memory"`
	Protect struct {
		// Paths are files and folders that nothing may move or write into, with everything below them.
		Paths []string `toml:"paths"`
	} `toml:"protect"`
	Rules        Rules                  `toml:"rules"`
	Destinations map[string]Destination `toml:"destinations"`
}

// Memory has the settings under [memory].
type Memory struct {
	// Limit is how much Go memory a command may use before it stops, or 0 for no limit. Moves refuse a folder with too
	// many files for it instead.
	Limit Size `toml:"limit"`
}

// Destination is a drive or share that data can be moved to.
type Destination struct {
	Root        string `toml:"root"`
	RustTargets string `toml:"rust_targets"`
	// VolumeUUID is optional and identifies the volume expected at Root.
	VolumeUUID string `toml:"volume_uuid"`
	// Mirror maps folders to where their contents are archived, each inside Root.
	Mirror map[string]string `toml:"mirror"`
	// Taken says for folders in Mirror what to do when a name is taken at the destination. The values
	// are strings once loaded; any lets the check explain a wrong type too.
	Taken map[string]any `toml:"taken"`
}

const (
	takenRefuse   = "refuse"
	takenKeepBoth = "keep-both"
)

// KeepsBoth reports whether a folder whose name is taken at the destination goes beside what is there.
// The argument is a key of Mirror, and a rule on an outer mirrored folder doesn't count for it.
func (d Destination) KeepsBoth(mirrored string) bool { return d.Taken[mirrored] == takenKeepBoth }

// Path returns the config file to use. The first variable that is set wins even
// if its file is missing, so a mistyped test config never falls back to the real one.
func Path() (string, error) {
	if p := os.Getenv("DISKMAP_CONFIG"); p != "" {
		return filepath.Abs(p)
	}
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Abs(filepath.Join(dir, "diskmap", "config.toml"))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "diskmap", "config.toml"), nil
}

// Load reads the config file that Path finds.
func Load() (*Config, error) {
	path, err := Path()
	if err != nil {
		return nil, fmt.Errorf("find config: %w", err)
	}
	return LoadFile(path)
}

// LoadFile reads the config file at path and expands every path in it.
func LoadFile(path string) (*Config, error) {
	cfg := &Config{Path: path}
	cfg.Scan.OneFilesystem = true
	cfg.Rules = defaultRules()
	cfg.History.Budget = 10 << 30
	md, err := toml.DecodeFile(path, cfg)
	if err != nil {
		return nil, fmt.Errorf("load config %s: %w", path, err)
	}
	if err := cfg.Rules.check(); err != nil {
		return nil, fmt.Errorf("config %s, rules: %w", path, err)
	}
	if cfg.DataDir, err = expand(cfg.DataDir); err != nil {
		return nil, fmt.Errorf("config data_dir: %w", err)
	}
	for i, p := range cfg.Scan.Roots {
		if cfg.Scan.Roots[i], err = expand(p); err != nil {
			return nil, fmt.Errorf("config scan.roots: %w", err)
		}
	}
	for i, p := range cfg.Scan.Exclude {
		if cfg.Scan.Exclude[i], err = expand(p); err != nil {
			return nil, fmt.Errorf("config scan.exclude: %w", err)
		}
	}
	// Other unknown keys are ignored, but a mistyped protection must not look like a working one.
	for _, key := range md.Undecoded() {
		if slices.ContainsFunc(key, func(name string) bool { return strings.HasPrefix(strings.ToLower(name), "protect") }) {
			return nil, fmt.Errorf("config: unknown setting %s. Protected files and folders go in paths under [protect]", key)
		}
	}
	if err := checkMemory(md); err != nil {
		return nil, err
	}
	for i, p := range cfg.Protect.Paths {
		if p == "" {
			return nil, errors.New("config protect.paths: a path is empty")
		}
		if cfg.Protect.Paths[i], err = expand(p); err != nil {
			return nil, fmt.Errorf("config protect.paths: %w", err)
		}
	}
	for name, d := range cfg.Destinations {
		if d.Root, err = expand(d.Root); err != nil {
			return nil, fmt.Errorf("config destinations.%s.root: %w", name, err)
		}
		if d.RustTargets, err = expand(d.RustTargets); err != nil {
			return nil, fmt.Errorf("config destinations.%s.rust_targets: %w", name, err)
		}
		// The decoder ignores any other value instead of a table. Dotted keys make a table without a type.
		for _, table := range []string{"mirror", "taken"} {
			if key := []string{"destinations", name, table}; md.IsDefined(key...) && !slices.Contains([]string{"Hash", ""}, md.Type(key...)) {
				return nil, fmt.Errorf("config destinations.%s.%s: must be a table of folders", name, table)
			}
		}
		if d.Mirror, err = d.expandMirror(); err != nil {
			return nil, fmt.Errorf("config destinations.%s.mirror: %w", name, err)
		}
		if d.Taken, err = d.expandTaken(); err != nil {
			return nil, fmt.Errorf("config destinations.%s.taken: %w", name, err)
		}
		cfg.Destinations[name] = d
	}
	return cfg, nil
}

// MemoryLimit reads nothing but the memory limit, for a command that works without a config or with
// one that has wrong values elsewhere. A file that can't be read or parsed is an error, because it could set a limit.
func MemoryLimit() (Size, error) {
	path, err := Path()
	if err != nil {
		return 0, fmt.Errorf("find config: %w", err)
	}
	var cfg struct {
		Memory Memory `toml:"memory"`
	}
	md, err := toml.DecodeFile(path, &cfg)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("load config %s: %w", path, err)
	}
	return cfg.Memory.Limit, checkMemory(md)
}

// checkMemory refuses a mistyped limit, which must not look like a working one. The name of a destination is free.
func checkMemory(md toml.MetaData) error {
	for _, key := range md.Undecoded() {
		names := key
		if len(key) > 1 && strings.EqualFold(key[0], "destinations") {
			names = key[2:]
		}
		if slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(strings.ToLower(name), "memory") }) {
			return fmt.Errorf("config: unknown setting %s. The memory limit goes in limit under [memory]", key)
		}
	}
	return nil
}

// RustTargets returns the one destination that sets rust_targets.
func (c *Config) RustTargets() (Destination, error) {
	var found []Destination
	for name, d := range c.Destinations {
		if d.RustTargets == "" {
			continue
		}
		// The mount check looks at root, so it only protects folders inside root.
		if d.Root == "" || !Within(d.Root, d.RustTargets) {
			return Destination{}, fmt.Errorf("config destinations.%s: rust_targets must be inside root", name)
		}
		found = append(found, d)
	}
	if len(found) != 1 {
		return Destination{}, fmt.Errorf("config: exactly one destination must set rust_targets, found %d", len(found))
	}
	return found[0], nil
}

func (d Destination) expandMirror() (map[string]string, error) {
	if len(d.Mirror) > 0 && d.Root == "" {
		return nil, errors.New("root is not set for this destination")
	}
	mirror := map[string]string{}
	for _, key := range slices.Sorted(maps.Keys(d.Mirror)) {
		source, err := expand(key)
		if err != nil {
			return nil, err
		}
		target, err := expand(d.Mirror[key])
		switch {
		case err != nil:
			return nil, err
		case source == "" || target == "":
			return nil, errors.New("a folder is empty")
		case !Within(d.Root, target):
			return nil, fmt.Errorf("%s must be inside root", target)
		case mirror[source] != "":
			return nil, fmt.Errorf("%s is listed twice", source)
		}
		mirror[source] = target
	}
	return mirror, nil
}

// expandTaken needs the expanded Mirror, because its keys must match.
func (d Destination) expandTaken() (map[string]any, error) {
	taken := map[string]any{}
	for _, key := range slices.Sorted(maps.Keys(d.Taken)) {
		source, err := expand(key)
		if err != nil {
			return nil, err
		}
		rule := d.Taken[key]
		switch {
		case d.Mirror[source] == "":
			return nil, fmt.Errorf("%q is not one of the folders in mirror", key)
		case rule != takenRefuse && rule != takenKeepBoth:
			return nil, fmt.Errorf("%q must be %q or %q", key, takenRefuse, takenKeepBoth)
		case taken[source] != nil:
			return nil, fmt.Errorf("%s is listed twice", source)
		}
		taken[source] = rule
	}
	return taken, nil
}

// Within reports whether path is dir or below it, comparing whole path components.
func Within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func expand(p string) (string, error) {
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[1:])
	}
	if !filepath.IsAbs(p) {
		return "", errors.New("path must be absolute or start with ~/: " + p)
	}
	return filepath.Clean(p), nil
}
