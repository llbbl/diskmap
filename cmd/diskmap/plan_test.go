package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
)

// planned makes and scans a home folder with old folders of 200 MB each, and returns the folder
// that holds it, the drive and data_dir. With "/*", a folder also gets a project, so only its own files are user data.
func planned(t *testing.T, folders ...string) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, drive, data := base+"/home", base+"/drive", base+"/data"
	content := "x"
	add := func(path string, size int64, at time.Time) {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o600),
			os.Truncate(path, size), os.Chtimes(path, at, at)); err != nil {
			t.Fatal(err)
		}
	}
	add(home+"/Documents/new", 1, time.Now())
	add(home+"/Music/new", 1, time.Now())
	for _, folder := range folders {
		folder, files := strings.CutSuffix(folder, "/*")
		if files {
			add(home+"/"+folder+"/app/go.mod", 1, time.Now())
			content = "" // takes less room, so it comes after the other folders in a plan
		}
		add(home+"/"+folder+"/x", 200<<20, time.Now().AddDate(0, 0, -800))
		content = "x"
	}
	conf := base + "/conf/config.toml"
	add(conf, 0, time.Now())
	err = errors.Join(os.Mkdir(drive, 0o755), os.Mkdir(data, 0o755), os.WriteFile(conf, fmt.Appendf(nil,
		"data_dir = %q\n[scan]\nroots = [%q]\n[rules]\nmin_unused_size = 0\n[destinations.nas]\nroot = %q\n[destinations.nas.mirror]\n\"~/Documents\" = %q\n",
		data, home, drive, drive+"/Docs"), 0o600))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISKMAP_CONFIG", conf)
	t.Setenv("HOME", home)
	if err := scanFolders(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	return base
}

func longAgo(_ context.Context, paths []string) ([]time.Time, error) {
	dates := make([]time.Time, len(paths))
	for i := range dates {
		dates[i] = time.Now().AddDate(0, 0, -700)
	}
	return dates, nil
}

func missing(string) (mount.Volume, error) { return mount.Volume{}, os.ErrNotExist }

func TestPlan_Prints(t *testing.T) {
	folders := []string{"Documents/old\x1b[2J\u202e"}
	for i := range 12 {
		folders = append(folders, fmt.Sprintf("Music/album-%02d", i))
	}
	base := planned(t, folders...)
	var out strings.Builder
	if err := printPlan(t.Context(), nil, longAgo, missing, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"\nTo nas at " + base + "/drive: 1 folder, needs 200 MiB\n  Warning: it is not connected. Not known: ",
		"\n     200 MiB  800 days old  ~/Documents/old\\x1b[2J\\u202e\n              to " + base + "/drive/Docs/old\\x1b[2J\\u202e\n              1 file, ",
		"\nFor you to decide: 12 folders\n",
		"Not in the plan: no mirror in the config covers it.\n",
		"\n  and 2 more, shown with --all\n",
		"\nNothing was moved just now.",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is missing", want)
		}
	}
	if strings.Contains(out.String(), "\x1b") || strings.Count(out.String(), "~/Music/") != 10 || strings.Contains(out.String(), "Undecided") {
		t.Errorf("printed %q", out.String())
	}
	if t.Failed() {
		t.Log("\n" + out.String())
	}
	if _, err := os.Lstat(base + "/data/plans"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a preview made the plans folder: %v", err)
	}

	out.Reset()
	if err := printPlan(t.Context(), []string{"--all", base + "/data/current.db"}, longAgo, missing, &out); err != nil || strings.Count(out.String(), "~/Music/") != 12 {
		t.Errorf("%v, --all printed\n%s", err, out.String())
	}
}

func TestPlan_PrintsConnectedDestinations(t *testing.T) {
	p := printer{home: "/homes/me"}
	p.plan(&plan.Plan{Unjudged: 1, Destinations: []*plan.Destination{
		{Name: "nas", Root: "/drive", Free: 50 << 30, Need: 3 << 30}, {Name: "b", Root: "/b", Free: 2 << 30, Need: 4 << 30, Short: true}},
		Entries: []plan.Entry{{Source: "/homes/me/a", DestinationName: "nas", Destination: "/drive/a", Kind: plan.Files, Files: 2,
			Logical: 1 << 30, Allocated: 2 << 30, Needs: 3 << 30, IdleDays: 400, Reason: "Because.", Warnings: []string{"careful"}}}})
	for _, want := range []string{
		"\nTo nas at /drive: 1 folder, needs 3.0 GiB\n  It has 50 GiB free now.\n  Removing the originals later would free about 2.0 GiB on the source.\n     2.0 GiB  400 days old  ~/a (only the files directly in it)\n",
		"\n              2 files, 2.0 GiB allocated. Because.\n              Warning: careful.\n",
		"\n  Warning: not enough room. It has 2.0 GiB free, and 1.0 GiB must stay free.",
		"\nUndecided, because contents or usable file times are missing: 1 folder\n\nTogether: needs 7.0 GiB at the destinations, would free about 2.0 GiB on the\nsource.\nClones, snapshots and later changes can make that less.\nNothing was moved just now.",
	} {
		if !strings.Contains(p.String(), want) {
			t.Errorf("%q is missing in\n%s", want, p.String())
		}
	}
}

func TestPlan_PrintsNoTotalWithoutEntries(t *testing.T) {
	p := printer{home: "/home/me"}
	p.plan(&plan.Plan{})
	if got := p.String(); !strings.Contains(got, "\n"+plan.Nothing+"\n\nNothing was moved just now.") || strings.Contains(got, "would free") {
		t.Errorf("printed\n%s", got)
	}
}

func TestPlan_FailedSave(t *testing.T) {
	base := planned(t, "Documents/old")
	save := func(want string) {
		t.Helper()
		var out strings.Builder
		if err := printPlan(t.Context(), []string{"--save"}, longAgo, missing, &out); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want %q", err, want)
		}
		if !strings.Contains(out.String(), "~/Documents/old\n") || strings.Contains(out.String(), "Saved") {
			t.Errorf("printed\n%s", out.String())
		}
		if files := list(t, base+"/data/plans*"); len(files) != 0 {
			t.Errorf("left %q", files)
		}
	}
	save("not saved: destination nas at " + base + "/drive: it is not connected")
	conf := os.Getenv("DISKMAP_CONFIG")
	old, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(conf, []byte(strings.Replace(string(old), "[rules]", "[rules]\nnas_after_days = 400", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	save("run: diskmap classify '" + base + "/data/index-")
}

func TestPlan_StoppedPrintsNothing(t *testing.T) {
	base := planned(t, "Documents/old")
	ctx, cancel := context.WithCancel(t.Context())
	var out strings.Builder
	err := printPlan(ctx, []string{"--save"}, func(context.Context, []string) ([]time.Time, error) { cancel(); return nil, nil }, missing, &out)
	if err == nil || !strings.Contains(err.Error(), "plan stopped") || out.Len() != 0 || len(list(t, base+"/data/plans*")) != 0 {
		t.Errorf("err = %v, printed %q", err, out.String())
	}
}

func TestPlan_EmptyOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux has no last-use dates")
	}
	planned(t, "Documents/old")
	var out strings.Builder
	if err := printPlan(t.Context(), nil, report.Spotlight(), mount.Lookup, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{plan.Nothing, "~/Documents/old\n", "this system has no Spotlight"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q is missing in\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "would free") {
		t.Errorf("printed\n%s", out.String())
	}
}
