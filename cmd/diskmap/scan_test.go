package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/plan"
)

// setupScan writes a config that scans a small tree, and returns the tree and data_dir.
func setupScan(t *testing.T) (root, data string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data = t.TempDir()
	for _, name := range []string{"a/f", "b/f", "skip/f"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(t.TempDir(), "config.toml")
	body := fmt.Appendf(nil, "data_dir = %q\n[scan]\nroots = [%q]\nexclude = [%q]\n", data, root, root+"/skip")
	if err := os.WriteFile(config, body, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISKMAP_CONFIG", config)
	t.Setenv("HOME", t.TempDir())
	return root, data
}

// nothing is the summary of an index without anything to tag.
const nothing = "Classified in TIME: 0 projects (0 idle for more than 90 days, 0 with unknown activity), " +
	"0 build folders (0 without a known project), 0 tool caches, 0 user data folders, 0 to review by hand\n"

var elapsed = regexp.MustCompile(`Classified in [0-9.]+m?s:`)

func TestScan_PrintsASummary(t *testing.T) {
	root, _ := setupScan(t)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"roots from the config": {nil, "Indexed 2 files in 4 folders, 0.0 GiB allocated, in TIME\nINDEX\n" + nothing},
		"folder as argument":    {[]string{root + "/a"}, "Indexed 1 files in 1 folders, 0.0 GiB allocated, in TIME\nINDEX\n" + nothing},
	} {
		t.Run(name, func(t *testing.T) {
			var out strings.Builder
			if err := scanFolders(t.Context(), tc.args, &out); err != nil {
				t.Fatal(err)
			}
			got := regexp.MustCompile(`in [0-9.]+m?s\n.*index-.*\.db\n`).ReplaceAllString(out.String(), "in TIME\nINDEX\n")
			got = elapsed.ReplaceAllString(got, "Classified in TIME:")
			if got != tc.want {
				t.Errorf("output = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestScan_ListsAFewUnreadableFolders(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores folder permissions")
	}
	root, _ := setupScan(t)
	for i := range 7 {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("closed\n%d", i)), 0); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	if err := scanFolders(t.Context(), nil, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "Could not read 7 folders") || !strings.Contains(got, "  and 2 more\nClassified in ") ||
		strings.Count(got, `closed\n`) != 5 || strings.Count(got, "permission denied") != 5 {
		t.Errorf("output = %q", got)
	}
}

func TestScan_StoppedSaysSoAndLeavesNothing(t *testing.T) {
	_, data := setupScan(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := scanFolders(ctx, nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "scan stopped. The unfinished index was removed") {
		t.Errorf("err = %v", err)
	}
	if got := list(t, data); len(got) != 0 {
		t.Errorf("left behind: %q", got)
	}
}

// setupDestination adds the destination nas to the config of setupScan, and makes a normal scan.
func setupDestination(t *testing.T) (nas, data string) {
	t.Helper()
	_, data = setupScan(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	nas = base + "/archive"
	for _, name := range []string{"old/film", "private/f", ".diskmap-staging/ID/data/f"} {
		path := filepath.Join(nas, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(name), 0o640), os.Chtimes(path, time.Unix(scanEnd, 0), time.Unix(scanEnd, 0))); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("film", nas+"/old/link"); err != nil {
		t.Fatal(err)
	}
	path := os.Getenv("DISKMAP_CONFIG")
	replace(t, path, "exclude = [", fmt.Sprintf("exclude = [%q, %q, ", base, nas+"/private"))
	body, err := os.ReadFile(path)
	if err := errors.Join(err, os.WriteFile(path, fmt.Appendf(body, "[destinations.nas]\nroot = %q\n[destinations.unset]\n", nas), 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := scanFolders(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
	return nas, data
}

func scannedDestination(t *testing.T, name string, volume volumeLookup) (string, error) {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err = scanDestination(t.Context(), cfg, name, volume, &out)
	return out.String(), err
}

// newestIn returns the index in data that was started last.
func newestIn(t *testing.T, data string) string {
	t.Helper()
	found, err := index.Snapshots(data)
	if err != nil || len(found) == 0 {
		t.Fatal(found, err)
	}
	return found[0].Path
}

func TestScanDestination_OnlyReadsItAndKeepsTheCurrentIndex(t *testing.T) {
	nas, data := setupDestination(t)
	before, current := tree(t, nas), currentOf(t, data)
	contentsBefore := contents(t, nas+"/old")
	out, err := scannedDestination(t, "nas", func(root string) (mount.Volume, error) {
		v, err := connected(root)
		v.UUID = "U-1"
		return v, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "Indexed 2 files in 4 folders, ") || strings.Contains(out, "Classified") ||
		!strings.HasSuffix(out, "\nSkipped 2 folders excluded from the scan.\nThis lists destination nas as it was just now. The current index is still the same.\n") {
		t.Errorf("printed\n%s", out)
	}
	if after := tree(t, nas); !maps.Equal(before, after) || !maps.Equal(contentsBefore, contents(t, nas+"/old")) {
		t.Errorf("the destination changed\nbefore %v\nafter  %v", before, after)
	}
	made := newestIn(t, data)
	if now := currentOf(t, data); now != current || made == current {
		t.Errorf("current.db leads to %s, not to %s, and the new index is %s", now, current, made)
	}
	r, err := index.Open(made)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	s := r.Summary()
	if s.Destination != "nas" || s.VolumeUUID != "U-1" || !slices.Equal(s.Roots, []string{nas}) || !s.Scope.OneFilesystem || s.Missing[index.Excluded] != 2 {
		t.Errorf("summary = %+v", s)
	}
}

func TestScanDestination_RefusedBeforeAnythingIsMade(t *testing.T) {
	nas, data := setupDestination(t)
	replace(t, os.Getenv("DISKMAP_CONFIG"), "[destinations.unset]", "volume_uuid = 'U-1'\n[destinations.unset]")
	before, there := tree(t, data), tree(t, nas)
	changed := func(change func(*mount.Volume)) volumeLookup {
		return func(root string) (mount.Volume, error) {
			v, err := connected(root)
			v.UUID = "U-1"
			change(&v)
			return v, err
		}
	}
	for name, tc := range map[string]struct {
		destination string
		volume      volumeLookup
		want        string
	}{
		"unknown name":  {"tape", nil, `the config has no destination "tape". It has: nas, unset`},
		"no root":       {"unset", nil, "it has no root in the config"},
		"not connected": {"nas", missing, plan.ProblemNotConnected},
		"plain folder":  {"nas", changed(func(v *mount.Volume) { v.Mounted = false }), plan.ProblemNotMounted},
		"other volume":  {"nas", changed(func(v *mount.Volume) { v.UUID = "U-2" }), plan.ProblemOtherVolume + "U-2"},
		"no UUID":       {"nas", changed(func(v *mount.Volume) { v.UUID = "" }), plan.ProblemNoUUID},
		"unknown UUID":  {"nas", changed(func(v *mount.Volume) { v.UUID, v.UUIDUnknown = "", true }), plan.ProblemUUIDUnknown},
	} {
		if out, err := scannedDestination(t, tc.destination, tc.volume); err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
			t.Errorf("%s: err = %v, printed %q", name, err, out)
		}
	}
	for want, args := range map[string][]string{
		usageScanTo:                    {"--destination", "nas", nas},
		"the name is empty":            {"--destination", ""},
		`has no destination "tape"`:    {"--destination=tape"},
		"nas at " + nas + " can't be ": {"--destination", "nas"}, // a plain folder, for the real lookup
	} {
		if err := scanFolders(t.Context(), args, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v", args, err)
		}
	}
	if after := tree(t, data); !maps.Equal(before, after) || !maps.Equal(there, tree(t, nas)) {
		t.Errorf("data_dir before %v\nafter  %v", before, after)
	}
}

func TestScanDestination_PublishesNothingIfItGoesAway(t *testing.T) {
	_, data := setupDestination(t)
	before, current := contents(t, data), currentOf(t, data)
	for name, tc := range map[string]struct {
		later func(*mount.Volume) error
		want  string
	}{
		"disconnected":   {func(*mount.Volume) error { return os.ErrNotExist }, plan.ProblemNotConnected},
		"another drive":  {func(v *mount.Volume) error { v.UUID = "U-2"; return nil }, plan.ProblemSwapped},
		"another device": {func(v *mount.Volume) error { v.Device++; return nil }, plan.ProblemSwapped},
		"other size":     {func(v *mount.Volume) error { v.Total++; return nil }, ""},
	} {
		calls := 0
		_, err := scannedDestination(t, "nas", func(root string) (mount.Volume, error) {
			v, err := connected(root)
			if calls++; calls > 1 {
				err = errors.Join(err, tc.later(&v))
			}
			return v, err
		})
		if calls != 2 || (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v after %d lookups", name, err, calls)
		}
		if tc.want != "" && !maps.Equal(before, contents(t, data)) || currentOf(t, data) != current {
			t.Errorf("%s: data_dir has %q", name, list(t, data))
		}
		if tc.want == "" { // the others compare with data_dir as it was
			if err := os.Remove(newestIn(t, data)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestScanDestination_OtherCommands(t *testing.T) {
	_, data := setupDestination(t)
	first := currentOf(t, data)
	if err := scanFolders(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	second := currentOf(t, data)
	var listed [2]string
	for i := range listed {
		time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
		if _, err := scannedDestination(t, "nas", connected); err != nil {
			t.Fatal(err)
		}
		listed[i] = newestIn(t, data)
	}
	made := listed[1]

	before, after, err := indexPair(nil)
	if err != nil || before != first || after != second {
		t.Errorf("diff takes %s and %s, %v, want %s and %s", before, after, err, first, second)
	}
	compared(t, filepath.Base(listed[0]), filepath.Base(made))

	for name, run := range map[string]func(args []string) error{
		"classify": func(args []string) error { return classifyIndex(t.Context(), args, io.Discard) },
		"report":   func(args []string) error { return printReport(t.Context(), args, nil, io.Discard) },
		"files":    func(args []string) error { return printFiles(t.Context(), args, nil, io.Discard) },
		"plan":     func(args []string) error { return printPlan(t.Context(), args, longAgo, missing, io.Discard) },
	} {
		if err := run([]string{made}); err == nil || !strings.Contains(err.Error(), `a scan of the destination "nas" and holds no internal files`) || strings.Contains(err.Error(), "To classify it") {
			t.Errorf("%s: err = %v", name, err)
		}
		if err := run(nil); err != nil {
			t.Errorf("%s of the current index: %v", name, err)
		}
	}

	var out strings.Builder
	if err := listHistory(nil, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Count(got, "  destination nas\n") != 2 || !strings.Contains(got, filepath.Base(made)+"  destination nas\n") ||
		!strings.Contains(got, filepath.Base(second)+"  current\n") {
		t.Errorf("printed\n%s", got)
	}
	out.Reset()
	if err := listHistory([]string{"--json"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, s := range decoded(t, out.String())["data"].(map[string]any)["scans"].([]any) {
		row := s.(map[string]any)
		if name, found := row["destination"]; !found || (name == "nas") != slices.Contains(listed[:], row["path"].(string)) || name != nil && name != "nas" {
			t.Errorf("row %v", row)
		}
	}
}

func TestDiff_CountsScansOfDestinationsApart(t *testing.T) {
	_, data := setupDestination(t)
	for range 2 {
		if _, err := scannedDestination(t, "nas", connected); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	const want = "a comparison needs two indexes, and data_dir has 1, apart from 2 scans of destinations"
	if err := printDiff(t.Context(), nil, io.Discard); err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("err = %v with %q", err, list(t, data))
	}
}

// listedIn returns what an index has, by full path and with why contents are missing.
func listedIn(t *testing.T, path string) map[string]index.Reason {
	t.Helper()
	r, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	found := map[string]index.Reason{}
	var add func(dir int64, at string)
	add = func(dir int64, at string) {
		page, err := r.Children(t.Context(), dir, index.ByName, 0, index.MaxPage)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range page {
			found[filepath.Join(at, e.Name)] = e.Missing
			if e.Dir != 0 {
				add(e.Dir, filepath.Join(at, e.Name))
			}
		}
	}
	add(0, "")
	return found
}

func TestScanDestination_LeavesOutDataDir(t *testing.T) {
	for _, linked := range []bool{false, true} {
		nas, old := setupDestination(t)
		data := nas + "/index"
		if err := os.Mkdir(data, 0o700); err != nil {
			t.Fatal(err)
		}
		set := data
		if linked {
			set = t.TempDir() + "/link"
			if err := os.Symlink(data, set); err != nil {
				t.Fatal(err)
			}
		}
		replace(t, os.Getenv("DISKMAP_CONFIG"), fmt.Sprintf("data_dir = %q", old), fmt.Sprintf("data_dir = %q", set))
		for range 2 {
			time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
			out, err := scannedDestination(t, "nas", connected)
			if want := "This lists destination nas as it was just now. There is no current index yet. Make one with \"" + usageScan + "\"\n"; err != nil || !strings.HasSuffix(out, want) {
				t.Errorf("linked %v: err = %v, printed\n%s", linked, err, out)
			}
			found := listedIn(t, newestIn(t, data))
			if found[data] != index.Excluded || found[nas+"/old/film"] != "" {
				t.Errorf("linked %v: %v", linked, found)
			}
			for path := range found {
				if strings.HasPrefix(path, data+"/") {
					t.Errorf("linked %v: the index has %s", linked, path)
				}
			}
		}
	}
}

func TestScanDestination_LeavesOutStagingOfRustTargets(t *testing.T) {
	nas, data := setupDestination(t)
	staged := nas + "/rust/.diskmap-staging"
	if err := errors.Join(os.MkdirAll(staged+"/app/data", 0o755), os.Mkdir(nas+"/rust/app", 0o755)); err != nil {
		t.Fatal(err)
	}
	replace(t, os.Getenv("DISKMAP_CONFIG"), "[destinations.unset]", fmt.Sprintf("rust_targets = %q\n[destinations.unset]", nas+"/rust"))
	if _, err := scannedDestination(t, "nas", connected); err != nil {
		t.Fatal(err)
	}
	found := listedIn(t, newestIn(t, data))
	_, inside := found[staged+"/app"]
	if _, project := found[nas+"/rust/app"]; found[staged] != index.Excluded || inside || !project {
		t.Errorf("index has %v", found)
	}
}

func TestScan_SaysThatAFolderIsOnADestination(t *testing.T) {
	nas, data := setupDestination(t)
	path := os.Getenv("DISKMAP_CONFIG")
	replace(t, path, fmt.Sprintf("exclude = [%q, ", filepath.Dir(nas)), "exclude = [")
	replace(t, path, "[destinations.unset]", fmt.Sprintf("[destinations.tapes]\nroot = %q\n[destinations.unset]", nas+"/old"))
	link := t.TempDir() + "/link"
	if err := os.Symlink(nas+"/old", link); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	for folder, name := range map[string]string{nas: "nas", nas + "/old": "tapes", link: "tapes", outside: ""} {
		time.Sleep(2 * time.Millisecond) // index names have millisecond timestamps
		var out strings.Builder
		if err := scanFolders(t.Context(), []string{folder}, &out); err != nil {
			t.Fatal(err)
		}
		want := "Indexed "
		if name != "" {
			want = "This makes a normal index of a folder on destination " + name + ", which becomes the current one. " +
				"To list a destination instead, use \"diskmap scan --destination <name>\"\nIndexed "
		}
		if !strings.HasPrefix(out.String(), want) || currentOf(t, data) != newestIn(t, data) {
			t.Errorf("%s: printed\n%s", folder, out.String())
		}
	}
}

func TestHistory_GroupsByDestination(t *testing.T) {
	scan := func(name string) history.Scan {
		return history.Scan{Snapshot: index.Snapshot{Path: "/data/index-" + name + ".db"}, Summary: index.Summary{Roots: []string{"/mnt/archive"}, Destination: name}}
	}
	p := printer{home: "/home/me"}
	p.groups([]history.Scan{scan("nas"), scan(""), scan("external"), scan("nas")})
	for title, n := range map[string]int{" as destination nas": 2, " as destination external": 1, "": 1} {
		_, group, _ := strings.Cut(p.String(), "\nScanned /mnt/archive"+title+"\n")
		group, _, _ = strings.Cut(group, "\n\n")
		if got := strings.Count(group, "  index-"); got != n {
			t.Errorf("%q has %d scans, want %d, printed\n%s", title, got, n, p.String())
		}
	}
}

func TestPrintLeftOut(t *testing.T) {
	for want, missing := range map[string]map[index.Reason]int64{
		"": {index.Unreadable: 2, index.Excluded: 0},
		"Skipped 1 folder that disappeared during the scan.\n":                                             {index.Vanished: 1},
		"Skipped 2 folders excluded from the scan.\nSkipped 3 folders that disappeared during the scan.\n": {index.Excluded: 2, index.Vanished: 3},
	} {
		var out strings.Builder
		if printLeftOut(&out, missing); out.String() != want {
			t.Errorf("%v: printed %q, want %q", missing, out.String(), want)
		}
	}
}
