package classify

import (
	"testing"

	"github.com/llbbl/diskmap/internal/index"
)

func TestRun_InstalledProgramsAreNoProjects(t *testing.T) {
	entries := []string{home + "/w/a/go.mod@200", home + "/w/a/node_modules/x@1"}
	for _, dir := range []string{"/Applications/x", "/Library/x", "/System/Library/x", "/opt/x", "/usr/local/lib/x", "/nix/store/x",
		home + "/Applications/x", home + "/w/Editor.app/Contents"} {
		entries = append(entries, dir+"/.git/", dir+"/package.json@200", dir+"/sub/go.mod@200", dir+"/node_modules/x@200")
	}
	for name, prefix := range map[string]string{"from the top": "", "through the data volume": dataVolume} {
		t.Run(name, func(t *testing.T) {
			var moved []string
			for _, e := range entries {
				moved = append(moved, prefix+e)
			}
			path := build(t, []string{"/"}, moved...)
			if res := run(t, path); res.Projects != 1 || res.Stale != 1 || res.Tags[index.BuildOutput] != 9 || res.Unowned != 8 {
				t.Errorf("result = %+v", res)
			}
			if projects, _ := stored(t, path); len(projects) != 1 || projects[0] != prefix+home+"/w/a: go, 200 days" {
				t.Errorf("projects = %q", projects)
			}
		})
	}
}

func TestRun_ProjectsNearPrograms(t *testing.T) {
	check(t, map[string]testCase{
		"similar names": {
			entries: []string{"/optional/a/go.mod@200", "/srv/usr/a/go.mod@200", home + "/app/go.mod@200", home + "/x.apps/go.mod@200", home + "/w/Applications/go.mod@200"},
			projects: []string{home + "/app: go, 200 days", home + "/w/Applications: go, 200 days", home + "/x.apps: go, 200 days",
				"/optional/a: go, 200 days", "/srv/usr/a: go, 200 days"}},
		"app in a project": {
			entries:  []string{"/a/go.mod@200", "/a/out/A.app/package.json@3", "/a/out/A.app/node_modules/x@1"},
			projects: []string{"/a: go, 3 days"}, tags: []string{"/a/out/A.app/node_modules: build node_modules of /a"}},
		"scan of an app": {
			roots: []string{"/Applications/A.app/Contents"}, entries: []string{"/Applications/A.app/Contents/.git/", "/Applications/A.app/Contents/go.mod@200"}},
		"scan of the data volume": {
			roots: []string{dataVolume}, entries: []string{dataVolume + "/work/a/go.mod@200", dataVolume + "/opt/a/go.mod@200"},
			projects: []string{dataVolume + "/work/a: go, 200 days"}},
	})
}

func TestRun_HomeInAProgramFolder(t *testing.T) {
	path := build(t, []string{"/"}, "/opt/me/a/go.mod@200", "/opt/b/go.mod@200")
	res, err := Run(t.Context(), Request{Path: path, Home: "/opt/me", Rules: rules, Now: now}, nil)
	if err != nil || res.Projects != 1 {
		t.Errorf("result = %+v, %v", res, err)
	}
}
