package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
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

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
)

var east = time.FixedZone("", 9*60*60)

// everyPlan has a destination of each kind and more folders to decide on than are shown.
func everyPlan() *plan.Plan {
	ended := time.Date(2026, 3, 1, 18, 14, 0, 0, east)
	made := &plan.Plan{Index: "/mnt/archive/index-a.db", ScanEnded: ended, About: "Scanned 2026-03-01 18:14. Ages are counted up to then.", AsOf: ended, RulesChanged: true, Unjudged: 5,
		Destinations: []*plan.Destination{
			{Name: "nas", Root: "/mnt/nas", Free: 50 << 30, Need: 7 << 30},
			{Name: "small", Root: "/mnt/small", Free: 2 << 30, Need: 4 << 30, Short: true},
			{Name: "usb", Root: "/mnt/usb", Need: 6 << 30, Problem: "it is not connected"},
		},
		Entries: []plan.Entry{
			{Source: "/home/me/a", DestinationName: "nas", Destination: "/mnt/nas/a", Kind: plan.Files, Files: 2, Logical: 1 << 30, Allocated: 2 << 30,
				Newest: time.Date(2024, 1, 1, 8, 0, 0, 0, east), IdleDays: 790, Reason: "Because.",
				Warnings: []string{"some files are hard links to each other, which not every drive can store", "links and special files directly in this folder are not included"}},
			{Source: "/home/me/c", DestinationName: "usb", Destination: "/mnt/usb/c", Kind: plan.Folder, Files: 6, Logical: 6 << 30, Allocated: 3 << 29,
				Newest: time.Date(2024, 2, 1, 9, 0, 0, 0, east), IdleDays: 759, Reason: "Because of c."},
			{Source: "/home/me/b", DestinationName: "nas", Destination: "/mnt/nas/b", Kind: plan.Folder, Files: 1, Logical: 5 << 30, Allocated: 1 << 30,
				Newest: time.Date(2024, 3, 1, 9, 0, 0, 0, east), IdleDays: 730, Reason: "Because of b."},
			{Source: "/home/me/d", DestinationName: "small", Destination: "/mnt/small/d", Kind: plan.Folder, Files: 9, Logical: 4 << 30, Allocated: 3 << 30,
				Newest: time.Date(2024, 4, 1, 9, 0, 0, 0, east), IdleDays: 699, Reason: "Because of d."},
		}}
	for i := range 12 {
		row := report.Row{Section: report.Unused, Path: fmt.Sprintf("/home/me/u%02d", i), Allocated: int64(20-i) << 20, IdleDays: int64(400 + i), FilesOnly: i == 1}
		why := "no mirror in the config covers it"
		if i == 0 {
			row.Unknown, why = report.NoDate, "last use unknown: "+report.Reason(report.NoDate)
		}
		made.Undecided = append(made.Undecided, plan.Candidate{Row: row, Why: why})
	}
	return made
}

func TestPlan_Text(t *testing.T) {
	p := printer{home: "/home/me"}
	p.plan(everyPlan())
	equal(t, p.String(), planText)
	p = printer{home: "/home/me", all: true}
	p.plan(everyPlan())
	equal(t, p.String(), strings.Replace(planText, "  and 2 more, shown with --all\n", `      10 MiB  410 days old  ~/u10
              Not in the plan: no mirror in the config covers it.
     9.0 MiB  411 days old  ~/u11
              Not in the plan: no mirror in the config covers it.
`, 1))
}

const planText = `
Index /mnt/archive/index-a.db
Scanned 2026-03-01 18:14. Ages are counted up to then.
The [rules] in the config are different now. This report uses those stored in
the index. To apply the new ones, run:
  diskmap classify '/mnt/archive/index-a.db'

To nas at /mnt/nas: 2 folders, needs 7.0 GiB
  It has 50 GiB free now.
  Removing the originals later would free about 3.0 GiB on the source.
     2.0 GiB  790 days old  ~/a (only the files directly in it)
              to /mnt/nas/a
              2 files, 2.0 GiB allocated. Because.
              Warning: some files are hard links to each other, which not every
              drive can store.
              Warning: links and special files directly in this folder are not
              included.
     5.0 GiB  730 days old  ~/b
              to /mnt/nas/b
              1 file, 1.0 GiB allocated. Because of b.

To small at /mnt/small: 1 folder, needs 4.0 GiB
  Warning: not enough room. It has 2.0 GiB free, and 1.0 GiB must stay free.
  Destinations of the same total size are counted together. This plan can't be
  saved.
  Removing the originals later would free about 3.0 GiB on the source.
     4.0 GiB  699 days old  ~/d
              to /mnt/small/d
              9 files, 3.0 GiB allocated. Because of d.

To usb at /mnt/usb: 1 folder, needs 6.0 GiB
  Warning: it is not connected. Not known: its free space, and whether something
  is already at a target. This plan can't be saved.
  Removing the originals later would free about 1.5 GiB on the source.
     6.0 GiB  759 days old  ~/c
              to /mnt/usb/c
              6 files, 1.5 GiB allocated. Because of c.

For you to decide: 12 folders
      20 MiB  400 days old  ~/u00
              Not in the plan: last use unknown: Spotlight has no date for some
              files.
      19 MiB  401 days old  ~/u01 (only the files directly in it)
              Not in the plan: no mirror in the config covers it.
      18 MiB  402 days old  ~/u02
              Not in the plan: no mirror in the config covers it.
      17 MiB  403 days old  ~/u03
              Not in the plan: no mirror in the config covers it.
      16 MiB  404 days old  ~/u04
              Not in the plan: no mirror in the config covers it.
      15 MiB  405 days old  ~/u05
              Not in the plan: no mirror in the config covers it.
      14 MiB  406 days old  ~/u06
              Not in the plan: no mirror in the config covers it.
      13 MiB  407 days old  ~/u07
              Not in the plan: no mirror in the config covers it.
      12 MiB  408 days old  ~/u08
              Not in the plan: no mirror in the config covers it.
      11 MiB  409 days old  ~/u09
              Not in the plan: no mirror in the config covers it.
  and 2 more, shown with --all

Undecided, because contents or usable file times are missing: 5 folders

Together: needs 17 GiB at the destinations, would free about 7.5 GiB on the
source.
Clones, snapshots and later changes can make that less.
Nothing was moved just now. diskmap apply can copy what is in a saved plan. The
originals stay until you approve their removal too, so a copy alone frees no
space.
`

// pruneCase is what a preview finds, and what is printed for it.
type pruneCase struct {
	name, text string
	budget     config.Size
	found      history.Pruning
}

const (
	pruneList = "Would delete 2 indexes, 9.0 KiB:\n  index-20260101-000000.000.db  2026-01-01  4.0 KiB\n    A saved plan reads this index: plan-1.json. It could not copy anything more.\n" +
		"    A saved plan reads this index: plan-0.json. It could not copy anything more.\n  index-20260102-000000.000.db  -  5.0 KiB\n"
	pruneRule     = "This deletes only diskmap's own index files, never scanned files. A summary of\neach stays in \"diskmap history\".\nNothing was deleted. To delete them, run:\n  diskmap prune --remove 0123456789ab\n"
	pruneLeftover = "Leftovers of unfinished scans use 3.0 KiB. prune leaves them alone. If no scan,\nimport or classification is running, you can delete them by hand. In data_dir,\ntheir names have \".db.partial\" in them.\n"
)

func pruneCases() []pruneCase {
	scan := func(name string, end time.Time, size int64) history.Scan {
		return history.Scan{Snapshot: index.Snapshot{Path: "/mnt/archive/" + name}, Summary: index.Summary{FinishedAt: end}, Size: size}
	}
	two := []history.Scan{scan("index-20260101-000000.000.db", time.Date(2026, 1, 1, 9, 30, 0, 0, east), 4<<10), scan("index-20260102-000000.000.db", time.Time{}, 5<<10)}
	return []pruneCase{
		{"no budget", "No budget is set in [history], so there is nothing to prune.\n", 0, history.Pruning{Used: 7 << 10, Leftovers: 3 << 10}},
		{"within", "Scan history uses 7.0 KiB, within the 9.0 KiB budget. Nothing to prune.\n", 9 << 10, history.Pruning{Used: 7 << 10}},
		{"to delete", "Scan history uses 30 KiB, 9.0 KiB over the 21 KiB budget.\n" + pruneList + pruneRule, 21 << 10, history.Pruning{Used: 30 << 10, Delete: two, Size: 9 << 10, Code: "0123456789ab"}},
		{"still over", "Scan history uses 30 KiB, 25 KiB over the 5.0 KiB budget.\n" + pruneList + "That leaves 16 KiB over the budget. Every other scan is current, pinned,\nrenamed, among the newest two of its folders, or can't be read.\n" + pruneLeftover + pruneRule, 5 << 10, history.Pruning{Used: 30 << 10, Leftovers: 3 << 10, Delete: two, Size: 9 << 10, Code: "0123456789ab"}},
		{"only leftovers", "Scan history uses 22 KiB, 2.0 KiB over the 20 KiB budget.\nThe scans fit the budget without the leftovers of unfinished ones. Nothing to\nprune.\n" + pruneLeftover, 20 << 10, history.Pruning{Used: 22 << 10, Leftovers: 3 << 10}},
		{"leftovers too", "Scan history uses 31 KiB, 11 KiB over the 20 KiB budget.\n" + pruneList + "The other scans fit the budget without the leftovers of unfinished ones.\n" + pruneLeftover + pruneRule, 20 << 10, history.Pruning{Used: 31 << 10, Leftovers: 3 << 10, Delete: two, Size: 9 << 10, Code: "0123456789ab"}},
		{"nothing to delete", "Scan history uses at least 30 KiB, at least 25 KiB over the 5.0 KiB budget.\nWarning: The total size is incomplete: open /mnt/archive: permission denied\nNothing can be deleted. Every scan is current, pinned, renamed, among the newest\ntwo of its folders, or can't be read.\n", 5 << 10, history.Pruning{Used: 30 << 10, Incomplete: errors.New("open /mnt/archive: permission denied")}},
	}
}

// withPlans has a data_dir with three saved plans, two of which read the first index of pruneCases.
func withPlans(t *testing.T) string {
	t.Helper()
	data := t.TempDir()
	if err := os.Mkdir(data+"/plans", 0o700); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"index-20260101-000000.000.db", "index-20260101-000000.000.db", "index-other.db"} {
		saved, err := json.Marshal(plan.Plan{Format: 2, Index: "/elsewhere/" + name, Entries: []plan.Entry{{ID: "a"}}})
		path, at := fmt.Sprintf("%s/plans/plan-%d.json", data, i), time.Unix(scanEnd+int64(i), 0)
		if err := errors.Join(err, os.WriteFile(path, saved, 0o600), os.Chtimes(path, at, at)); err != nil {
			t.Fatal(err)
		}
	}
	return data
}

func TestPrune_Text(t *testing.T) {
	data := withPlans(t)
	for _, tc := range pruneCases() {
		var p printer
		cfg := &config.Config{DataDir: data}
		cfg.History.Budget = tc.budget
		p.preview(cfg, tc.found)
		t.Run(tc.name, func(t *testing.T) { equal(t, p.String(), tc.text) })
	}
}

// halfDone has a plan with one entry that was copied and one whose copy was interrupted, and what is left of a copy of
// another plan. ids replaces the random names of the two staging folders.
func halfDone(t *testing.T) (a *archive, ids *strings.Replacer) {
	t.Helper()
	base, path, volume := copyable(t, "Documents/old", "Documents/mix/*")
	a = &archive{t, base, path, volume}
	file, err := plan.Read(t.Context(), path)
	a.must(err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := &after{text: "Copied and checked", cancel: cancel}
	if err := a.runTo(ctx, first, &first.Builder, "--approve", file.Code); !errors.Is(err, context.Canceled) || a.states() != "verified" {
		t.Fatalf("%v, the record has %s", err, a.states())
	}
	mine := interrupted(t, base, file.Hash, file.Entries()[1])
	other := file.Entries()[1]
	other.Source = "/home/me/other"
	theirs := interrupted(t, base, "another plan", other)
	return a, strings.NewReplacer(filepath.Base(mine), "MINE", filepath.Base(theirs), "THEIRS")
}

const (
	interruptedText = `Interrupted. A run finishes these, or cleans up if the originals pass its check:
         1 B  ~/Documents/mix (only the files directly in it)
              to /drive/Docs/mix

`
	theirsText = `Warning: an earlier copy of "/home/me/other" from another plan was interrupted, and what is left of it stays. Its staging folder is "/drive/.diskmap-staging/THEIRS". ` +
		"A new plan file doesn't use or remove it, even for the same folder. You can delete that staging folder by hand once you know that the originals exist. " +
		"Don't approve that other plan again after that, but make a new one with: diskmap plan --save\n"
	mineText = `Warning: the staged copy of "/home/Documents/mix" from an earlier run stays in "/drive/.diskmap-staging/MINE". It is unfinished, so files in it can be missing or incomplete. ` +
		"Keep it until you know that the originals exist and are intact. If you delete that staging folder by hand, don't approve this plan again, but make a new one with: diskmap plan --save\n"
	copiedText = `
Recorded as copied. A removal deletes the originals that still match their copy:
     200 MiB  ~/Documents/old
              to /drive/Docs/old

` + explained
)

func TestApply_Text(t *testing.T) {
	a, ids := halfDone(t)
	out, err := a.run()
	a.must(err)
	equal(t, ids.Replace(dates.ReplaceAllString(out, "DATE")), theirsText+interruptedText+`Index /data/index-DATE.db
Scanned DATE. Ages are counted up to then.

To nas at /drive: 1 folder, needs 200 MiB
  It has 100 GiB free now.
  Removing the originals later would free about 0 B on the source.
     200 MiB  800 days old  ~/Documents/mix (only the files directly in it)
              to /drive/Docs/mix
              1 file, 0 B allocated. Newest file DATE. Spotlight says now:
              newest last use DATE, for 1 of 1 files over 100 MB. Smaller
              files were not checked.

Together: needs 200 MiB at the destinations, would free about 0 B on the source.
Clones, snapshots and later changes can make that less.
Nothing was moved just now. diskmap apply can copy what is in a saved plan. The
originals stay until you approve their removal too, so a copy alone frees no
space.

`+toApprove+copiedText)

	a.write("home/Documents/mix/added", "x")
	out, err = a.run()
	if err == nil {
		t.Error("the changed entry passed")
	}
	equal(t, ids.Replace(dates.ReplaceAllString(out, "DATE")), theirsText+mineText+interruptedText+strings.TrimPrefix(copiedText, "\n")+`diskmap: the plan no longer holds:
  ~/Documents/mix (only the files directly in it): it is not in a plan made now: added was modified on DATE, which is too recent
  Make a new plan with: diskmap plan --save
`)
}

func written(t *testing.T, e envelope) string {
	t.Helper()
	var out strings.Builder
	if err := writeJSON(&out, e); err != nil {
		t.Fatal(err)
	}
	decoded(t, out.String())
	return out.String()
}

var nothingSeen = `"already_there":{"total_count":0,"compared_by":"size-and-time","message":"` + new(plan.Plan).SeenNote() + `","rows":[]}`

func TestJSON_Plan(t *testing.T) {
	rules := `{"code":"rules-changed","message":"` + report.RulesNote + ` diskmap classify '/mnt/archive/index-a.db'"}`
	const (
		room = "not enough room. It has 2.0 GiB free, and 1.0 GiB must stay free. Destinations of the same total size are counted together. This plan can't be saved."
		away = "it is not connected. Not known: its free space, and whether something is already at a target. This plan can't be saved."
	)
	const destinations = `{"name":"nas","path":"/mnt/nas","problem":null,"message":"It has 50 GiB free now.","free_bytes":53687091200,"needed_bytes":7516192768,"reclaimable_bytes":3221225472,"entries":[` +
		`{"kind":"copy","original":{"path":"/home/me/a"},"files_only":true,"copy":{"path":"/mnt/nas/a"},"length_bytes":1073741824,"allocated_bytes":2147483648,"file_count":2,"newest_file_at":"2023-12-31T23:00:00Z","age_days":790,"message":"Because.","warnings":[` +
		`{"code":"hard-linked-files","message":"some files are hard links to each other, which not every drive can store"},{"code":"links-left-out","message":"links and special files directly in this folder are not included"}]},` +
		`{"kind":"copy","original":{"path":"/home/me/b"},"files_only":false,"copy":{"path":"/mnt/nas/b"},"length_bytes":5368709120,"allocated_bytes":1073741824,"file_count":1,"newest_file_at":"2024-03-01T00:00:00Z","age_days":730,"message":"Because of b.","warnings":[]}]},` +
		`{"name":"small","path":"/mnt/small","problem":"not-enough-room","message":"` + room + `","free_bytes":2147483648,"needed_bytes":4294967296,"reclaimable_bytes":3221225472,"entries":[` +
		`{"kind":"copy","original":{"path":"/home/me/d"},"files_only":false,"copy":{"path":"/mnt/small/d"},"length_bytes":4294967296,"allocated_bytes":3221225472,"file_count":9,"newest_file_at":"2024-04-01T00:00:00Z","age_days":699,"message":"Because of d.","warnings":[]}]},` +
		`{"name":"usb","path":"/mnt/usb","problem":"not-connected","message":"` + away + `","free_bytes":null,"needed_bytes":6442450944,"reclaimable_bytes":1610612736,"entries":[` +
		`{"kind":"copy","original":{"path":"/home/me/c"},"files_only":false,"copy":{"path":"/mnt/usb/c"},"length_bytes":6442450944,"allocated_bytes":1610612736,"file_count":6,"newest_file_at":"2024-02-01T00:00:00Z","age_days":759,"message":"Because of c.","warnings":[]}]}`
	rows := []string{`{"path":"/home/me/u00","files_only":false,"allocated_bytes":20971520,"age_days":400,"reason":"last-use-unknown","last_use_unknown":"no-date","message":"Not in the plan: last use unknown: Spotlight has no date for some files.","at_target":null}`}
	for i := 1; i < 12; i++ {
		rows = append(rows, fmt.Sprintf(`{"path":"/home/me/u%02d","files_only":%t,"allocated_bytes":%d,"age_days":%d,"reason":"no-mirror","last_use_unknown":null,"message":"Not in the plan: no mirror in the config covers it.","at_target":null}`, i, i == 1, (20-i)<<20, 400+i))
	}
	for all, shown := range map[bool]int{false: 10, true: 12} {
		saved, path := "null", ""
		if all {
			saved, path = `{"path":"/mnt/archive/plans/plan-1.json"}`, "/mnt/archive/plans/plan-1.json"
		}
		equal(t, written(t, planJSON(everyPlan(), all, path)), `{"schema":1,"command":"plan","status":"ok","data":{"index":{"path":"/mnt/archive/index-a.db"},"finished_at":"2026-03-01T09:14:00Z","ages_until":"2026-03-01T09:14:00Z",`+
			`"needed_bytes":18253611008,"reclaimable_bytes":8053063680,"destinations":[`+destinations+`],`+nothingSeen+`,"not_planned":{"total_count":12,"truncated":`+fmt.Sprint(!all)+`,"rows":[`+strings.Join(rows[:shown], ",")+
			`]},"undecided_count":5,"saved_plan":`+saved+`},"warnings":[`+rules+`,{"code":"not-enough-room","message":"small at /mnt/small: `+room+`"},{"code":"drive-unavailable","message":"usb at /mnt/usb: `+away+`"}],"error":null}`+"\n")
	}
}

func TestJSON_PlanWithoutEntries(t *testing.T) {
	made := &plan.Plan{Index: "/mnt/archive/index-a.db", AsOf: time.Date(2026, 3, 1, 9, 14, 0, 0, east), About: "The end of the scan is unknown or in the future."}
	equal(t, written(t, planJSON(made, false, "")), `{"schema":1,"command":"plan","status":"ok","data":{"index":{"path":"/mnt/archive/index-a.db"},"finished_at":null,"ages_until":"2026-03-01T00:14:00Z",`+
		`"needed_bytes":0,"reclaimable_bytes":0,"destinations":[],`+nothingSeen+`,"not_planned":{"total_count":0,"truncated":false,"rows":[]},"undecided_count":0,"saved_plan":null},`+
		`"warnings":[{"code":"scan-end-unknown","message":"The end of the scan is unknown or in the future."}],"error":null}`+"\n")
}

// plannedJSONOutput runs plan like main does.
func plannedJSONOutput(ctx context.Context, t *testing.T, lastUsed report.LastUsed, volume volumeLookup, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	args = append([]string{"--json"}, args...)
	err := withJSONError(&out, "plan", args, printPlan(ctx, args, lastUsed, volume, &out))
	decoded(t, out.String())
	return out.String(), err
}

// Each problem and reason comes from a real check, so that a change of its text can't turn its value into "other".
func TestJSON_PlanProblems(t *testing.T) {
	base := planned(t, "Documents/old")
	conf := os.Getenv("DISKMAP_CONFIG")
	replace(t, conf, base+"/drive", drive)
	there, err := connected("")
	if err != nil {
		t.Fatal(err)
	}
	changed := func(change func(*mount.Volume)) volumeLookup {
		v := there
		change(&v)
		return func(string) (mount.Volume, error) { return v, nil }
	}
	lookups := 0
	swapped := func(string) (mount.Volume, error) {
		v := there
		if lookups++; lookups > 1 {
			v.Total++
		}
		return v, nil
	}
	for _, tc := range []struct {
		want, warning string
		volume        volumeLookup
	}{
		{`"not-connected"`, "drive-unavailable", missing},
		{`"check-failed"`, "drive-unavailable", func(string) (mount.Volume, error) { return mount.Volume{}, errors.New("timed out") }},
		{`"not-mounted"`, "drive-unavailable", changed(func(v *mount.Volume) { v.Mounted = false })},
		{`"uuids-not-supported"`, "drive-unavailable", changed(func(v *mount.Volume) { v.UUIDUnknown = true })},
		{`"no-size"`, "drive-unavailable", changed(func(v *mount.Volume) { v.Total = 0 })},
		{`"other-volume"`, "drive-unavailable", swapped},
		{`"not-enough-room"`, "not-enough-room", changed(func(v *mount.Volume) { v.Free = 1 << 30 })},
		{`null`, "", connected},
		{`"no-uuid"`, "drive-unavailable", connected}, // from here on the config has a UUID
		{`"other-volume"`, "drive-unavailable", changed(func(v *mount.Volume) { v.UUID = "U-2" })},
	} {
		if tc.want == `"no-uuid"` {
			replace(t, conf, "[destinations.nas]\n", "[destinations.nas]\nvolume_uuid = \"11111111-2222-3333-4444-555555555555\"\n")
		}
		out, err := plannedJSONOutput(t.Context(), t, longAgo, tc.volume)
		if err != nil {
			t.Fatal(err)
		}
		warnings := `"warnings":[]`
		if tc.warning != "" {
			warnings = `"warnings":[{"code":"` + tc.warning + `",`
		}
		has(t, out, `"status":"ok"`, `"problem":`+tc.want+`,`, warnings)
	}
}

func TestJSON_PlanReasons(t *testing.T) {
	base, _, volume := copyable(t, "Documents/fits", "Documents/taken", "Documents/kept", "Documents/skipped", "Documents/linked", "Documents/loose/*", "Music/a", "Pictures/b", "Movies/c")
	conf, home := os.Getenv("DISKMAP_CONFIG"), base+"/home"
	replace(t, conf, "[destinations.nas]\n", fmt.Sprintf("[protect]\npaths = [%q]\n[destinations.same]\nroot = %q\n[destinations.same.mirror]\n\"~/Pictures\" = %q\n\"~/Movies\" = %q\n[destinations.nas]\n",
		home+"/Documents/kept/x", base+"/same", base+"/same/Pictures", base+"/same/Movies"))
	replace(t, conf, "\"~/Documents\" = ", fmt.Sprintf("\"~/Pictures\" = %q\n\"~/Documents\" = ", base+"/drive/Pictures"))
	replace(t, conf, "[scan]\n", fmt.Sprintf("[scan]\nexclude = [%q]\n", home+"/Documents/skipped"))
	if err := errors.Join(os.MkdirAll(base+"/drive/Docs/taken", 0o755), os.Mkdir(base+"/same", 0o755), os.Link(home+"/Documents/linked/x", home+"/x"),
		os.Mkdir(base+"/drive/Docs/loose", 0o755), os.WriteFile(base+"/drive/Docs/loose/x", nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	reasons := func(lastUsed report.LastUsed) map[string]string {
		t.Helper()
		out, err := plannedJSONOutput(t.Context(), t, lastUsed, volume)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]string{}
		data := decoded(t, out)["data"].(map[string]any)
		for _, d := range data["destinations"].([]any) {
			for _, e := range d.(map[string]any)["entries"].([]any) {
				found[strings.TrimPrefix(e.(map[string]any)["original"].(map[string]any)["path"].(string), home+"/")] = "planned"
			}
		}
		for _, row := range data["not_planned"].(map[string]any)["rows"].([]any) {
			row := row.(map[string]any)
			found[strings.TrimPrefix(row["path"].(string), home+"/")] = fmt.Sprint(row["reason"], " ", row["last_use_unknown"])
		}
		return found
	}
	want := map[string]string{"Documents/fits": "planned", "Documents/taken": "target-taken <nil>", "Documents/loose": "target-taken <nil>", "Documents/kept": "protected <nil>", "Documents/skipped": "excluded <nil>",
		"Documents/linked": "other <nil>", "Music/a": "no-mirror <nil>", "Pictures": "several-mirrors <nil>", "Movies": "same-volume <nil>"}
	if got := reasons(longAgo); !maps.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	for folder := range want {
		want[folder] = "last-use-unknown not-supported"
	}
	if got := reasons(nil); !maps.Equal(got, want) { // as on Linux
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

func TestJSON_PlanSaves(t *testing.T) {
	base := planned(t, "Documents/old")
	replace(t, os.Getenv("DISKMAP_CONFIG"), base+"/drive", drive)
	before := tree(t, base)
	out, err := plannedJSONOutput(t.Context(), t, longAgo, connected)
	if after := tree(t, base); err != nil || !maps.Equal(before, after) {
		t.Errorf("%v\nbefore %v\nafter  %v", err, before, after)
	}
	has(t, out, `"entries":[{"kind":"copy","original":{"path":`+quoted(t, base+"/home/Documents/old")+`}`, `"saved_plan":null}`)

	out, err = plannedJSONOutput(t.Context(), t, longAgo, connected, "--save")
	files := list(t, base+"/data/plans")
	if err != nil || len(files) != 1 {
		t.Fatalf("%v, saved %q", err, files)
	}
	has(t, out, `"saved_plan":{"path":`+quoted(t, files[0])+`}}`)
	if err := printPlan(t.Context(), []string{"--save"}, longAgo, connected, io.Discard); err != nil {
		t.Fatal(err)
	}
	// Both files are the same, apart from what differs between any two plans.
	var saved []string
	for _, path := range list(t, base+"/data/plans") {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		saved = append(saved, regexp.MustCompile(`(?m)^  "(id|created)": .*$`).ReplaceAllString(string(data), ""))
	}
	if len(saved) != 2 || saved[0] != saved[1] || strings.Contains(saved[0], "schema") {
		t.Errorf("saved %q", saved)
	}

	// The output is not a plan file.
	if err := os.WriteFile(base+"/out.json", []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := checkedJSON(t.Context(), t, connected, base+"/out.json"); err == nil || !strings.Contains(out, `"error":{"code":"failed","message":`) {
		t.Errorf("%v, printed\n%s", err, out)
	}
}

func TestJSON_PlanNotSaved(t *testing.T) {
	base := planned(t, "Documents/old")
	fails := func(ctx context.Context, volume volumeLookup, code, message string) {
		t.Helper()
		out, err := plannedJSONOutput(ctx, t, longAgo, volume, "--save")
		if err == nil || err.Error() != message || len(list(t, base+"/data/plans*")) != 0 {
			t.Errorf("err = %v, want %q", err, message)
		}
		equal(t, out, failure(t, "plan", code, message))
	}
	fails(t.Context(), missing, "failed", "the plan was not saved: destination nas at "+base+"/drive: it is not connected")

	replace(t, os.Getenv("DISKMAP_CONFIG"), base+"/drive", drive)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lookups := 0
	fails(ctx, func(root string) (mount.Volume, error) {
		if lookups++; lookups == 3 { // the first one of the save
			cancel()
		}
		return connected(root)
	}, "interrupted", "the plan was not saved: context canceled")
	fails(ctx, connected, "interrupted", "plan stopped, and nothing was written: context canceled")
}

func failure(t *testing.T, command, code, message string) string {
	t.Helper()
	return `{"schema":1,"command":"` + command + `","status":"error","data":null,"warnings":[],"error":{"code":"` + code + `","message":` + strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(quoted(t, message)) + "}}\n"
}

// checkedJSON runs apply like main does.
func checkedJSON(ctx context.Context, t *testing.T, volume volumeLookup, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	args = append([]string{"--json"}, args...)
	err := withJSONError(&out, "apply", args, applyPlan(ctx, args, longAgo, volume, &out))
	decoded(t, out.String())
	return out.String(), err
}

func TestJSON_Apply(t *testing.T) {
	a, ids := halfDone(t)
	list, err := moves.Read(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	i := slices.IndexFunc(list.Moves, func(m moves.Move) bool { return m.State == moves.Verified })
	check := func() (string, error) {
		t.Helper()
		before := tree(t, a.base)
		out, err := checkedJSON(t.Context(), t, a.volume, a.path)
		if after := tree(t, a.base); !maps.Equal(before, after) {
			t.Errorf("before %v\nafter  %v", before, after)
		}
		out = strings.ReplaceAll(ids.Replace(strings.ReplaceAll(out, a.base, "")), list.Moves[i].ID, "COPIED")
		out = regexp.MustCompile(`"[-0-9]{10}T[0-9:]{8}Z"`).ReplaceAllString(out, `"TIME"`)
		return dates.ReplaceAllString(out, "DATE"), err
	}
	message := func(text string) string {
		return quoted(t, strings.TrimSuffix(strings.TrimPrefix(text, "Warning: "), "\n"))
	}
	theirs, mine := `{"code":"staged-copy","message":`+message(theirsText)+`}`, `{"code":"staged-copy","message":`+message(mineText)+`}`
	const (
		interrupted = `"interrupted":[{"id":"MINE","state":"copying","original":{"path":"/home/Documents/mix"},"files_only":true,"copy":{"path":"/drive/Docs/mix"},"size_bytes":1,"adopted":false}]`
		removable   = `"removable":[{"id":"COPIED","state":"verified","original":{"path":"/home/Documents/old"},"files_only":false,"copy":{"path":"/drive/Docs/old"},"size_bytes":209715200,"adopted":false,"drive_available":true,"message":""}]`
	)
	out, err := check()
	if err != nil {
		t.Error(err)
	}
	equal(t, out, `{"schema":1,"command":"apply","status":"ok","data":{"outcome":"holds","refusals":[],"plan":{"index":{"path":"/data/index-DATE.db"},"finished_at":"TIME","ages_until":"TIME","needed_bytes":209715200,"reclaimable_bytes":0,`+
		`"destinations":[{"name":"nas","path":"/drive","problem":null,"message":"It has 100 GiB free now.","free_bytes":107374182400,"needed_bytes":209715200,"reclaimable_bytes":0,"entries":[`+
		`{"kind":"copy","original":{"path":"/home/Documents/mix"},"files_only":true,"copy":{"path":"/drive/Docs/mix"},"length_bytes":209715200,"allocated_bytes":0,"file_count":1,"newest_file_at":"TIME","age_days":800,`+
		`"message":"Newest file DATE. Spotlight says now: newest last use DATE, for 1 of 1 files over 100 MB. Smaller files were not checked.","warnings":[]}]}],`+nothingSeen+`},`+
		interrupted+`,`+removable+`},"warnings":[`+theirs+`],"error":null}`+"\n")

	a.write("home/Documents/mix/added", "x")
	out, err = check()
	if err == nil || !strings.HasPrefix(err.Error(), "the plan no longer holds:\n  ~/Documents/mix (only the files directly in it): it is not in a plan made now: ") {
		t.Errorf("err = %v", err)
	}
	equal(t, out, `{"schema":1,"command":"apply","status":"problems","data":{"outcome":"no-longer-holds","refusals":[`+
		`{"message":"~/Documents/mix (only the files directly in it): it is not in a plan made now: added was modified on DATE, which is too recent"},{"message":"Make a new plan with: diskmap plan --save"}],"plan":null,`+
		interrupted+`,`+removable+`},"warnings":[`+theirs+`,`+mine+`],"error":null}`+"\n")
}

// The rows and outcome show that a removal awaits approval, as the text does.
func TestJSON_ApplyShowsWhatAwaitsApproval(t *testing.T) {
	a := archived(t, "first", "second/*", "third", "fourth")
	a.begun("second", "/a")
	a.finished("third")
	same := func(outcome string, code int, removal bool) map[string]any {
		t.Helper()
		text, err := a.run()
		out, failed := checkedJSON(t.Context(), t, a.volume, a.path)
		if (err != nil) != (code != 0) || fmt.Sprint(err) != fmt.Sprint(failed) {
			t.Errorf("text: %v, JSON: %v", err, failed)
		}
		data := decoded(t, out)["data"].(map[string]any)
		if data["outcome"] != outcome || strings.Contains(text, "--remove REMOVAL") != removal {
			t.Errorf("text\n%s\nJSON\n%s", text, out)
		}
		return data
	}
	data := same("copied-before", 0, true)
	var rows []string
	for _, row := range data["removable"].([]any) {
		row := row.(map[string]any)
		rows = append(rows, fmt.Sprint(strings.TrimPrefix(row["original"].(map[string]any)["path"].(string), a.base+"/home/"), " ", row["state"], " ", row["drive_available"], " ", row["message"]))
	}
	if want := []string{"first verified true ", "fourth verified true ", "second removing true ", "third done <nil> "}; !slices.Equal(rows, want) {
		t.Errorf("got %q, want %q", rows, want)
	}

	there := a.volume
	a.volume = missing
	data = same("no-longer-holds", 1, true)
	row := data["removable"].([]any)[0].(map[string]any)
	if row["drive_available"] != false || !strings.HasPrefix(row["message"].(string), "The drive with this copy isn't at its recorded place now. ") {
		t.Errorf("got %v", row)
	}
	a.volume = there

	for _, folder := range []string{"first", "second", "fourth"} {
		a.finished(folder)
	}
	if data := same("copied-before", 0, false); len(data["removable"].([]any)) != 4 {
		t.Errorf("got %v", data)
	}
}

func TestJSON_ApplyHalfRemovedCopyIsIncomplete(t *testing.T) {
	a := archived(t, "old")
	a.begun("old", "/a")
	a.must(os.Remove(a.base + "/drive/old/a"))
	out, err := checkedJSON(t.Context(), t, a.volume, a.path)
	a.must(err, os.Remove(a.base+"/data/moves.db"))
	has(t, out, `"warnings":[{"code":"copy-incomplete","message":"the removal of the originals in `, `"state":"removing"`)
	out, err = checkedJSON(t.Context(), t, a.volume, a.path)
	a.must(err)
	has(t, out, `"warnings":[{"code":"record-problem","message":"Only `, `{"code":"copy-incomplete",`)
}

func TestJSON_ApplyOnlyInterrupted(t *testing.T) {
	a := archived(t, "old")
	file, err := plan.Read(t.Context(), a.path)
	a.must(err)
	m := moves.Move{ID: "A", Source: "/home/me/caf\xe9", Destination: "/mnt/archive/caf\xe8", State: moves.Verified, Bytes: 3, Root: "/mnt/archive"}
	result, err := checkJSON(t.Context(), apply.Request{File: file, Volume: missing}, apply.Checked{Interrupted: []moves.Move{m}, Removable: []moves.Move{m}, RemovalCode: "0123456789ab"}, nil)
	a.must(err)
	const move = `{"id":"A","state":"verified","original":{"path":"/home/me/caf` + "\ufffd" + `","path_base64":"L2hvbWUvbWUvY2Fm6Q=="},"files_only":false,"copy":{"path":"/mnt/archive/caf` + "\ufffd" + `","path_base64":"L21udC9hcmNoaXZlL2NhZug="},"size_bytes":3,"adopted":false`
	equal(t, written(t, result), `{"schema":1,"command":"apply","status":"ok","data":{"outcome":"only-interrupted","refusals":[],"plan":null,"interrupted":[`+move+`}],"removable":[`+move+
		`,"drive_available":false,"message":"The drive with this copy isn't at its recorded place now. Without it, a removal leaves this entry as it is."}]},"warnings":[],"error":null}`+"\n")
}

func TestJSON_ApplyErrors(t *testing.T) {
	base, path := savedPlan(t, "Documents/old")
	// lastUsed gets a function that stops the check.
	same := func(lastUsed func(cancel func()) report.LastUsed, path, code string) {
		t.Helper()
		try := func(args []string, out io.Writer) error {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			return applyPlan(ctx, args, lastUsed(cancel), connected, out)
		}
		var text, out strings.Builder
		want := try([]string{path}, &text)
		for _, args := range [][]string{{"--json", path}, {path, "--json"}} {
			out.Reset()
			err := withJSONError(&out, "apply", args, try(args, &out))
			if err == nil || want == nil || err.Error() != want.Error() {
				t.Fatalf("text: %v, JSON: %v", want, err)
			}
			equal(t, out.String(), failure(t, "apply", code, want.Error()))
			decoded(t, out.String())
		}
	}
	works := func(func()) report.LastUsed { return longAgo }
	same(func(func()) report.LastUsed { return nil }, path, "failed") // as on Linux
	same(works, base+"/none.json", "failed")
	same(func(cancel func()) report.LastUsed {
		return func(context.Context, []string) ([]time.Time, error) { cancel(); return nil, nil }
	}, path, "interrupted")
	if err := withJSONError(broken{}, "apply", []string{"--json"}, applyPlan(t.Context(), []string{"--json", path}, longAgo, connected, broken{})); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("err = %v", err)
	}
	if err := errors.Join(os.WriteFile(base+"/data/moves.db", []byte("garbage"), 0o600), os.WriteFile(base+"/conf/moves.db", []byte("garbage"), 0o600)); err != nil {
		t.Fatal(err)
	}
	same(works, path, "failed")
}

// Each code here is the right one, so without the refusal, these would copy or remove something.
func TestJSON_NeverCopiesOrRemoves(t *testing.T) {
	refuse := func(base, message string, args []string, run func(args []string, out io.Writer) error) {
		t.Helper()
		before := tree(t, base)
		want := failure(t, args[0], "usage", message)
		var printed strings.Builder
		if err := withJSONError(&printed, args[0], args[1:], run(args[1:], &printed)); err == nil || err.Error() != message {
			t.Errorf("%q: err = %v", args, err)
		}
		equal(t, printed.String(), want)
		out, stderr, code := diskmap(t, args...)
		if out != want || stderr != "diskmap: "+message+"\n" || code != 1 {
			t.Errorf("%q: exit code %d, stderr %q, printed\n%s", args, code, stderr, out)
		}
		decoded(t, out)
		if after := tree(t, base); !maps.Equal(before, after) {
			t.Errorf("%q\nbefore %v\nafter  %v", args, before, after)
		}
	}
	const applying = "--json is only for the check, not for --approve or --remove. Nothing was copied or removed"
	const pruning = "--json is only for the preview, not for --remove. Nothing was deleted"

	base, path, volume := copyable(t, "Documents/old")
	file, err := plan.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	try := func(args []string, out io.Writer) error { return applyPlan(t.Context(), args, longAgo, volume, out) }
	for _, args := range [][]string{{"--json", "--approve", file.Code, path}, {"--json", path, "--approve", file.Code}, {path, "--approve", file.Code, "--json"}, {path, "--approve", "--json"}} {
		refuse(base, applying, append([]string{"apply"}, args...), try)
	}

	if err := applyPlan(t.Context(), []string{path, "--approve", file.Code}, longAgo, volume, io.Discard); err != nil {
		t.Errorf("the code was not the right one: %v", err)
	}

	a := archived(t, "old")
	try = func(args []string, out io.Writer) error { return applyPlan(t.Context(), args, longAgo, a.volume, out) }
	for _, args := range [][]string{{"--json", "--remove", a.code(), a.path}, {a.path, "--remove", a.code(), "--json=true"}, {a.path, "--remove=" + a.code(), "-json"}, {a.path, "--remove", "--json"}, {"--json", "--remove", ""}} {
		refuse(a.base, applying, append([]string{"apply"}, args...), try)
	}

	if _, err := a.run("--remove", a.code()); err != nil {
		t.Errorf("the code was not the right one: %v", err)
	}

	data := t.TempDir()
	budgeted(t, data, "budget = '1 B'")
	pastScans(t, data, 4)
	_, code := previewed(t, data)
	try = func(args []string, out io.Writer) error { return pruneHistory(t.Context(), args, out) }
	for _, args := range [][]string{{"--json", "--remove", code}, {"--remove", code, "--json"}, {"--remove", "--json"}} {
		refuse(data, pruning, append([]string{"prune"}, args...), try)
	}
	if _, err := pruneOutput(t, "--remove", code); err != nil {
		t.Errorf("the code was not the right one: %v", err)
	}
}

func TestJSON_Prune(t *testing.T) {
	data := withPlans(t)
	readBy := `"saved_plans":[{"path":` + quoted(t, data+"/plans/plan-1.json") + `},{"path":` + quoted(t, data+"/plans/plan-0.json") + `}]`
	deletes := `"would_delete_bytes":9216,"would_delete":[{"path":"/mnt/archive/index-20260101-000000.000.db","finished_at":"2026-01-01T00:30:00Z","index_bytes":4096,` + readBy +
		`},{"path":"/mnt/archive/index-20260102-000000.000.db","finished_at":null,"index_bytes":5120,"saved_plans":[]}]}`
	const (
		nothing   = `"would_delete_bytes":0,"would_delete":[]}`
		leftovers = `{"code":"scan-leftovers","message":"Leftovers of unfinished scans use 3.0 KiB. prune leaves them alone. If no scan, import or classification is running, you can delete them by hand. In data_dir, their names have \".db.partial\" in them."}`
		kept      = `is current, pinned, renamed, among the newest two of its folders, or can't be read."}`
	)
	want := map[string][2]string{
		"no budget":      {`{"used_bytes":7168,"used_complete":true,"leftover_bytes":3072,"budget_bytes":null,"over_budget_bytes":null,"still_over_bytes":null,` + nothing},
		"within":         {`{"used_bytes":7168,"used_complete":true,"leftover_bytes":0,"budget_bytes":9216,"over_budget_bytes":0,"still_over_bytes":0,` + nothing},
		"to delete":      {`{"used_bytes":30720,"used_complete":true,"leftover_bytes":0,"budget_bytes":21504,"over_budget_bytes":9216,"still_over_bytes":0,` + deletes},
		"only leftovers": {`{"used_bytes":22528,"used_complete":true,"leftover_bytes":3072,"budget_bytes":20480,"over_budget_bytes":2048,"still_over_bytes":2048,` + nothing, leftovers},
		"leftovers too":  {`{"used_bytes":31744,"used_complete":true,"leftover_bytes":3072,"budget_bytes":20480,"over_budget_bytes":11264,"still_over_bytes":2048,` + deletes, leftovers},
		"still over": {`{"used_bytes":30720,"used_complete":true,"leftover_bytes":3072,"budget_bytes":5120,"over_budget_bytes":25600,"still_over_bytes":16384,` + deletes,
			`{"code":"over-budget","message":"That leaves 16 KiB over the budget. Every other scan ` + kept + `,` + leftovers},
		"nothing to delete": {`{"used_bytes":30720,"used_complete":false,"leftover_bytes":0,"budget_bytes":5120,"over_budget_bytes":25600,"still_over_bytes":25600,` + nothing,
			`{"code":"note","message":"The total size is incomplete: open /mnt/archive: permission denied"},{"code":"over-budget","message":"Nothing can be deleted. Every scan ` + kept},
	}
	for _, tc := range pruneCases() {
		t.Run(tc.name, func(t *testing.T) {
			equal(t, written(t, pruneJSON(data, int64(tc.budget), tc.found)), `{"schema":1,"command":"prune","status":"ok","data":`+want[tc.name][0]+`,"warnings":[`+want[tc.name][1]+`],"error":null}`+"\n")
		})
	}
	bad := history.Scan{Snapshot: index.Snapshot{Path: "/mnt/archive/caf\xe9"}}
	out := written(t, pruneJSON("/nowhere", 1, history.Pruning{Used: 5, Delete: []history.Scan{bad}, Size: 4, Code: "c"}))
	has(t, out, `"would_delete":[{"path":"/mnt/archive/caf`+"\ufffd"+`","path_base64":"L21udC9hcmNoaXZlL2NhZuk=","finished_at":null,`,
		`"warnings":[{"code":"plans-unchecked","message":"Saved plans that read these are not listed: `)
}

func TestJSON_PruneCommand(t *testing.T) {
	t.Setenv("TZ", "Asia/Tokyo") // for the program that diskmap starts
	data := t.TempDir()
	budgeted(t, data, "")
	paths := pastScans(t, data, 4)
	size := sizeOf(t, paths[0])
	budgeted(t, data, fmt.Sprintf("budget = '%d B'", 3*size-1))
	_, code := previewed(t, data)
	before := tree(t, data)
	out, stderr, exit := diskmap(t, "prune", "--json")
	want := fmt.Sprintf(`{"schema":1,"command":"prune","status":"ok","data":{"used_bytes":%d,"used_complete":true,"leftover_bytes":0,"budget_bytes":%d,"over_budget_bytes":%d,"still_over_bytes":0,"would_delete_bytes":%d,"would_delete":[`, 4*size, 3*size-1, size+1, 2*size) +
		fmt.Sprintf(`{"path":%s,"finished_at":"2023-11-14T22:13:20Z","index_bytes":%d,"saved_plans":[]},{"path":%s,"finished_at":"2023-11-15T22:13:20Z","index_bytes":%d,"saved_plans":[]}`, quoted(t, paths[0]), size, quoted(t, paths[1]), size) +
		`]},"warnings":[],"error":null}` + "\n"
	if out != want || code == "" || stderr != "" || exit != 0 {
		t.Errorf("exit code %d, stderr %q, printed\n%swant\n%s", exit, stderr, out, want)
	}
	decoded(t, out)
	if after := tree(t, data); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

func TestJSON_PlanApplyAndPruneErrors(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir()) // a path in the arguments is resolved
	if err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(base, "archive")
	budgeted(t, missing, "")
	const gone = " does not exist; drive not mounted?"
	for _, tc := range []struct{ args, code, message string }{
		{"plan --json", "failed", "data_dir " + missing + gone},
		{"plan --json " + missing, "failed", "lstat " + missing + ": no such file or directory"},
		{"plan --save --json a b", "usage", "usage: " + usagePlan},
		{"plan --wrong --json", "usage", "flag provided but not defined: -wrong"},
		{"apply --json", "usage", "usage: " + usageApply},
		{"apply --json a b", "usage", "usage: " + usageApply},
		{"apply a --json b", "usage", "usage: " + usageApply},
		{"apply a --wrong --json", "usage", "flag provided but not defined: -wrong"},
		{"prune --json", "failed", "data_dir " + missing + gone},
		{"prune --json a", "usage", "usage: " + usagePrune},
		{"prune --wrong --json", "usage", "flag provided but not defined: -wrong"},
	} {
		args := strings.Fields(tc.args)
		want := failure(t, args[0], tc.code, tc.message)
		out, stderr, code := diskmap(t, args...)
		if out != want || code != 1 || !strings.HasSuffix(stderr, "diskmap: "+tc.message+"\n") {
			t.Errorf("%s: exit code %d, stderr %q, printed\n%swant\n%s", tc.args, code, stderr, out, want)
		}
		decoded(t, out)
		args = strings.Fields(strings.ReplaceAll(tc.args, "--json", ""))
		if out, text, code := diskmap(t, args...); out != "" || code != 1 || text != stderr {
			t.Errorf("%v: exit code %d, printed %q, stderr %q, and with --json %q", args, code, out, text, stderr)
		}
	}
}

func TestJSON_PlannedNamesThatAreNotUTF8(t *testing.T) {
	made := &plan.Plan{Index: "/mnt/caf\xe9", Destinations: []*plan.Destination{{Name: "nas", Root: "/mnt/\xe8"}},
		Entries:   []plan.Entry{{Source: "/home/me/\xe7", Destination: "/mnt/\xe6", DestinationName: "nas"}},
		Undecided: []plan.Candidate{{Row: report.Row{Path: "/home/me/\xe5"}, Why: "\xe4 is a symlink"}}}
	out := written(t, planJSON(made, false, "/mnt/\xe3"))
	for _, raw := range []string{made.Index, "/mnt/\xe8", "/home/me/\xe7", "/mnt/\xe6", "/home/me/\xe5", "/mnt/\xe3"} {
		has(t, out, `"path":"`+strings.ToValidUTF8(raw, "\ufffd")+`","path_base64":"`+base64.StdEncoding.EncodeToString([]byte(raw))+`"`)
	}
}

// finished records that the originals of a move were removed, and leaves them.
func (a *archive) finished(folder string) {
	a.t.Helper()
	record, err := moves.Open(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	all, err := record.All()
	a.must(err)
	for _, m := range all {
		if m.Source != a.base+"/home/"+folder {
			continue
		}
		if m.State == moves.Verified {
			a.must(record.Change(m.ID, moves.Removing))
		}
		a.must(record.Change(m.ID, moves.Done))
	}
	a.must(record.Close())
}

// A code is for a person who has read the list, so the text has it and the JSON doesn't.
func TestJSON_HasNoCodes(t *testing.T) {
	without := func(out string, codes ...string) {
		t.Helper()
		decoded(t, out)
		for _, code := range codes {
			if len(code) != 12 || strings.Contains(out, code) {
				t.Errorf("%q is a wrong code or in\n%s", code, out)
			}
		}
	}
	text := func(a *archive) (codes []string) {
		t.Helper()
		var out strings.Builder
		a.must(applyPlan(t.Context(), []string{a.path}, longAgo, a.volume, &out))
		for _, m := range regexp.MustCompile(`--(?:approve|remove) ([0-9a-f]{12})\n`).FindAllStringSubmatch(out.String(), -1) {
			codes = append(codes, m[1])
		}
		return codes
	}

	base := planned(t, "Documents/old")
	replace(t, os.Getenv("DISKMAP_CONFIG"), base+"/drive", drive)
	out, err := plannedJSONOutput(t.Context(), t, longAgo, connected, "--save")
	if err != nil {
		t.Fatal(err)
	}
	codes := text(&archive{t, base, list(t, base+"/data/plans")[0], connected})
	if len(codes) != 1 {
		t.Errorf("the text has the codes %q", codes)
	}
	without(out, codes...)

	a, _ := halfDone(t)
	if codes = text(a); len(codes) != 2 || codes[1] != a.code() {
		t.Errorf("the text has the codes %q", codes)
	}
	out, err = checkedJSON(t.Context(), t, a.volume, a.path)
	a.must(err)
	without(out, codes...)

	data := t.TempDir()
	budgeted(t, data, "budget = '1 B'")
	pastScans(t, data, 4)
	_, code := previewed(t, data)
	out, err = pruneOutput(t, "--json")
	a.must(err)
	without(out, code)
}

func TestJSON_ApplyErrorKeepsWarnings(t *testing.T) {
	a := archived(t, "first", "second")
	a.begun("first", "/a")
	a.must(os.Remove(a.base+"/drive/first/a"), os.Remove(a.base+"/drive/second/a"))
	out, err := checkedJSON(t.Context(), t, a.volume, a.path)
	if err == nil || !strings.HasPrefix(err.Error(), "an earlier copy of ") {
		t.Errorf("err = %v", err)
	}
	has(t, out, `"status":"error","data":null,"warnings":[{"code":"copy-incomplete","message":"the removal of the originals in `, `"error":{"code":"failed","message":"an earlier copy of `)
}

func TestPrune_TextWithoutThePlans(t *testing.T) {
	var p printer
	cfg := &config.Config{DataDir: "/nowhere"}
	cfg.History.Budget = 1 << 10
	p.preview(cfg, history.Pruning{Used: 3 << 10, Size: 2 << 10, Delete: []history.Scan{{Snapshot: index.Snapshot{Path: "/mnt/archive/a.db"}, Size: 2 << 10}}, Code: "0123456789ab"})
	equal(t, p.String(), "Scan history uses 3.0 KiB, 2.0 KiB over the 1.0 KiB budget.\nWould delete 1 index, 2.0 KiB:\n  a.db  -  2.0 KiB\n"+
		"Warning: Saved plans that read these are not listed: data_dir /nowhere does not exist; drive not mounted?\n"+pruneRule)
}
