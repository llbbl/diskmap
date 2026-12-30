package classify

import (
	"maps"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/llbbl/diskmap/internal/index"
)

// foldCase is whether names that differ only in case are the same. Tests change it.
var foldCase = runtime.GOOS == "darwin"

// key returns a name or path in the form that the tables below use.
func key(name string) string {
	if foldCase {
		return strings.ToLower(name)
	}
	return name
}

// rule tags a folder. If evidence is set, that file must be in the folder, or beside it.
type rule struct {
	kind     index.TagKind
	name     string
	evidence flags
	beside   bool
}

// tooling reports whether the rule only marks a folder. What is inside is then matched as without it,
// but is no project and no user data.
func (r *rule) tooling() bool { return r.kind == index.Toolchain || r.kind == index.ToolData }

// buildRules are matched by the name of the folder.
var buildRules = map[string]*rule{
	"target":       {index.BuildOutput, "target", hasCacheTag, false},
	"node_modules": {index.BuildOutput, "node_modules", 0, false},
	".venv":        {index.BuildOutput, "venv", hasVenvConfig, false},
	"venv":         {index.BuildOutput, "venv", hasVenvConfig, false},
	"__pycache__":  {index.BuildOutput, "__pycache__", 0, false},
	".next":        {index.BuildOutput, "next", hasPackageJSON, true},
	"dist":         {index.BuildOutput, "dist", hasPackageJSON, true},
	"build":        {index.BuildOutput, "build", hasPackageJSON, true},
}

// evidenceFiles say something about the folder they are in.
var evidenceFiles = map[string]flags{
	"go.mod":         hasGoMod,
	"package.json":   hasPackageJSON,
	"Cargo.toml":     hasCargo,
	"pyproject.toml": hasPyproject,
	"CACHEDIR.TAG":   hasCacheTag,
	"pyvenv.cfg":     hasVenvConfig,
	".git":           hasGit | gitFile,
}

// projectKinds decides the kind of a project with several markers: the first one wins.
var projectKinds = []struct {
	marker flags
	kind   string
}{
	{hasGit, "git"}, {hasGoMod, "go"}, {hasCargo, "rust"}, {hasPyproject, "python"}, {hasPackageJSON, "node"},
}

const markers = hasGoMod | hasPackageJSON | hasCargo | hasPyproject

// cachePaths are below the home folder. Every folder directly inside Library/Caches, .cache and
// the pypoetry folder in either is a cache too.
var cachePaths = map[string]string{
	".npm":                    "npm",
	"go/pkg/mod":              "go-mod",
	".go/pkg/mod":             "go-mod", // with GOPATH set to ~/.go
	"Library/Caches/go-build": "go-build",
	".cache/go-build":         "go-build",
	"Library/pnpm/store":      "pnpm",
	".local/share/pnpm/store": "pnpm",
	".pnpm-store":             "pnpm",
	".cargo/registry":         "cargo",
	".bun/install/cache":      "bun",
	".nuget/packages":         "nuget",
	".gradle/caches":          "gradle",
	".cache/uv":               "uv",

	"Library/Caches/pypoetry/virtualenvs": "poetry-envs",
	".cache/pypoetry/virtualenvs":         "poetry-envs",
}

// CachePaths returns the tool of each known cache folder, by its path below the home folder.
func CachePaths() map[string]string { return maps.Clone(cachePaths) }

// toolchainPaths are below the home folder too, and have a folder for each installed version.
var toolchainPaths = map[string]string{
	".rustup/toolchains":     "rustup",
	".nvm/versions/node":     "nvm",
	".pyenv/versions":        "pyenv",
	".rbenv/versions":        "rbenv",
	".local/share/uv/python": "uv",
	"sdk":                    "go",
}

// toolHomes are below the home folder too, and belong to a tool with all that is in them.
var toolHomes = []string{".rustup", ".nvm", ".pyenv", ".rbenv", ".local/share/uv"}

// goSDK is how golang.org/dl names its folders. ~/sdk can also hold other things, such as a go2.
var goSDK = regexp.MustCompile(`^go(tip|1(\.\d+)+((rc|beta)\d+)?)$`)

// isVersion reports whether a folder in one of toolchainPaths is a version. uv has a .temp next to them.
func isVersion(tool, name string) bool {
	if tool == "go" {
		return goSDK.MatchString(name)
	}
	return !strings.HasPrefix(name, ".")
}

// toolDataPaths are below the home folder too. Unlike caches, they can hold what a tool can't get again.
var toolDataPaths = map[string]string{
	".local/share/virtualenvs":             "virtualenvs",
	"Library/Developer/Xcode/DerivedData":  "xcode-derived",
	"Library/Developer/CoreSimulator":      "simulators",
	"Library/Containers/com.docker.docker": "docker",
}

// ToolchainPaths returns the tool that installs versions into each known folder, by its path below the home folder.
func ToolchainPaths() map[string]string { return maps.Clone(toolchainPaths) }

// ToolDataPaths returns the rule of each other known folder of a tool, by its path below the home folder.
func ToolDataPaths() map[string]string { return maps.Clone(toolDataPaths) }

// programPaths hold installed programs. Applications in the home folder does too.
var programPaths = []string{"/Applications", "/Library", "/System", "/opt", "/usr", "/nix"}

var otherCache = &rule{kind: index.ToolCache, name: "other"}

// place is what is known about a path before looking at the index.
type place struct {
	rule     *rule
	versions *rule // of the folders directly in it, with versionsParent
	flags    flags // homeDir, aboveHome, library, programs, tooling, cacheParent, cacheFiles or versionsParent
}

const dataVolume = index.DataVolume

// places returns the paths that matter and every folder above them. The home folder can have
// several paths: through a symlink, or on macOS through the data volume.
func places(home string) map[string]place {
	homes := []string{filepath.Clean(home)}
	if real, err := filepath.EvalSymlinks(home); err == nil {
		homes = append(homes, real)
	}
	found := map[string]place{}
	add := func(path string, p place) {
		found[key(path)] = p
		for path != filepath.Dir(path) {
			path = filepath.Dir(path)
			if _, ok := found[key(path)]; !ok {
				found[key(path)] = place{}
			}
		}
	}
	for _, home := range homes {
		if rest, ok := strings.CutPrefix(home, dataVolume+"/"); ok {
			home = "/" + rest
		}
		for _, home := range []string{home, filepath.Join(dataVolume, home)} {
			add(filepath.Join(home, "Library"), place{flags: library})
			add(filepath.Join(home, "Library/Caches"), place{flags: cacheParent})
			add(filepath.Join(home, "Library/Caches/pypoetry"), place{flags: cacheParent | cacheFiles})
			add(filepath.Join(home, "Applications"), place{flags: programs})
			add(filepath.Join(home, ".cache"), place{flags: cacheParent})
			add(filepath.Join(home, ".cache/pypoetry"), place{flags: cacheParent | cacheFiles})
			add(filepath.Join(home, "Library/Application Support"),
				place{rule: &rule{kind: index.ManualReview, name: "application-support"}})
			for path, name := range cachePaths {
				add(filepath.Join(home, path), place{rule: &rule{kind: index.ToolCache, name: name}})
			}
			for _, path := range toolHomes {
				add(filepath.Join(home, path), place{flags: tooling})
			}
			for path, name := range toolchainPaths {
				add(filepath.Join(home, path), place{flags: versionsParent, versions: &rule{kind: index.Toolchain, name: name}})
			}
			for path, name := range toolDataPaths {
				add(filepath.Join(home, path), place{flags: tooling, rule: &rule{kind: index.ToolData, name: name}})
			}
			for path := home; ; path = filepath.Dir(path) {
				found[key(path)] = place{flags: aboveHome}
				if path == filepath.Dir(path) {
					break
				}
			}
			found[key(home)] = place{flags: aboveHome | homeDir}
		}
	}
	for _, path := range programPaths {
		for _, path := range []string{path, filepath.Join(dataVolume, path)} {
			p := found[key(path)] // can be above the home folder
			p.flags |= programs
			add(path, p)
		}
	}
	return found
}
