package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

// archive is a plan with a home folder and a drive, on which diskmap apply is run.
type archive struct {
	t          *testing.T
	base, path string
	volume     volumeLookup
}

// archived has a copy of each folder in the home folder on the drive. Without a scan it is fast, but nothing is
// left that the check of a plan accepts. With "/*", only the files directly in the folder are copied.
func archived(t *testing.T, folders ...string) *archive {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &archive{t, base, base + "/plan.json", func(string) (mount.Volume, error) { return mount.Volume{Mounted: true, UUID: "U-1"}, nil }}
	conf := base + "/conf/config.toml"
	t.Setenv("DISKMAP_CONFIG", conf)
	t.Setenv("HOME", base+"/home")
	a.must(os.Mkdir(base+"/drive", 0o755))
	a.write("data/index", "x")
	a.write("conf/config.toml", fmt.Sprintf("data_dir = %q\n[destinations.nas]\nroot = %q\n", base+"/data", base+"/drive"))
	saved := plan.Plan{Format: 2}
	for i, folder := range folders {
		e := plan.Entry{ID: fmt.Sprint("e", i), DestinationName: "nas", Kind: plan.Folder}
		if name, files := strings.CutSuffix(folder, "/*"); files {
			folder, e.Kind = name, plan.Files
		}
		e.Source, e.Destination = base+"/home/"+folder, base+"/drive/"+folder
		for _, name := range []string{"/.DS_Store", "/a", "/sub/b"} {
			a.write("home/"+folder+name, strings.Repeat("x", 1<<10))
		}
		saved.Entries = append(saved.Entries, e)
	}
	data, err := json.Marshal(saved)
	a.must(err, os.WriteFile(a.path, data, 0o600))
	file, err := plan.Read(t.Context(), a.path)
	a.must(err)
	record, err := moves.Open(base+"/data", conf)
	a.must(err)
	var st unix.Stat_t
	a.must(unix.Lstat(base+"/drive", &st))
	for _, e := range file.Entries() {
		m := moves.Move{Plan: file.Hash, Entry: e.ID, Source: e.Source, DestinationName: "nas", Root: base + "/drive", Destination: e.Destination,
			VolumeUUID: "U-1", Kind: e.Kind, Files: 3, Bytes: 3 << 10}
		if e.Kind == plan.Files {
			m.Files, m.Bytes = 2, 2<<10
		}
		m.ID, err = record.Begin(m)
		a.must(err)
		job := transfer.Job{ID: m.ID, Source: m.Source, Kind: m.Kind, Root: m.Root, Dev: uint64(st.Dev), Ino: st.Ino, Target: m.Destination}
		files, err := transfer.Copy(t.Context(), job)
		a.must(err, record.Verify(m.ID, files), transfer.Publish(job), transfer.Discard(job))
	}
	a.must(record.Close())
	return a
}

func (a *archive) must(errs ...error) {
	a.t.Helper()
	if err := errors.Join(errs...); err != nil {
		a.t.Fatal(err)
	}
}

func (a *archive) write(path, content string) {
	a.t.Helper()
	path = filepath.Join(a.base, path)
	a.must(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(content), 0o600))
}

// begun records that a removal of the originals of a move began, and removes some, like a run that was killed.
func (a *archive) begun(folder string, gone ...string) {
	a.t.Helper()
	record, err := moves.Open(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	all, err := record.All()
	a.must(err)
	for _, m := range all {
		if m.Source == a.base+"/home/"+folder {
			a.must(record.Change(m.ID, moves.Removing))
		}
	}
	a.must(record.Close())
	for _, name := range gone {
		a.must(os.Remove(a.base + "/home/" + folder + name))
	}
}

func (a *archive) states() string {
	a.t.Helper()
	list, err := moves.Read(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	var states []string
	for _, m := range list.Moves {
		states = append([]string{m.State.String()}, states...) // the oldest first
	}
	return strings.Join(states, " ")
}

func (a *archive) code() string {
	a.t.Helper()
	file, err := plan.Read(a.t.Context(), a.path)
	a.must(err)
	checked, _ := apply.Check(a.t.Context(), apply.Request{File: file, Home: a.base + "/home", LastUsed: longAgo, Volume: a.volume})
	return checked.RemovalCode
}

func (a *archive) run(args ...string) (string, error) {
	a.t.Helper()
	var out strings.Builder
	err := a.runTo(a.t.Context(), &out, &out, args...)
	return out.String(), err
}

// dates are in the name of an index, and in what a plan says about the files.
var dates = regexp.MustCompile(`\d{8}-\d{6}\.\d{3}|\d{4}-\d\d-\d\d( \d\d:\d\d)?`)

var took = regexp.MustCompile(`(?m) in [0-9ms]+$`)

// runTo runs the command and gives shown all that a user sees, without what differs between two runs of the test.
func (a *archive) runTo(ctx context.Context, out io.Writer, shown *strings.Builder, args ...string) error {
	a.t.Helper()
	code := a.code()
	err := applyPlan(ctx, append([]string{a.path}, args...), longAgo, a.volume, out)
	all := shown.String()
	if err != nil {
		all += "diskmap: " + err.Error() + "\n"
	}
	if code != "" {
		all = strings.ReplaceAll(all, code, "REMOVAL")
	}
	file, failed := plan.Read(a.t.Context(), a.path)
	a.must(failed)
	all = strings.ReplaceAll(strings.ReplaceAll(all, file.Code, "APPROVAL"), a.path, "PLAN")
	shown.Reset()
	shown.WriteString(took.ReplaceAllString(strings.ReplaceAll(all, a.base, ""), " in 0s"))
	return err
}

func equal(t *testing.T, got, want string) {
	t.Helper()
	if want = strings.TrimPrefix(want, "\n"); got != want {
		t.Errorf("printed\n%s\nwant\n%s", got, want)
	}
}

// after cancels when text was written, so that a run stops at a place that it only prints.
type after struct {
	strings.Builder
	text   string
	cancel context.CancelFunc
}

func (a *after) Write(b []byte) (int, error) {
	if strings.Contains(string(b), a.text) {
		a.cancel()
	}
	return a.Builder.Write(b)
}

const (
	explained = `For each entry, a removal reads all of the copy again first, and each original
right before it deletes it. That takes about as long as the copy did. What
doesn't match stays.
After removal the archive has the only copy. Local Time Machine snapshots can
hold the space for about a day.

Removal code: REMOVAL
The code changes when another entry is copied. To delete the originals, run:
  diskmap apply 'PLAN' --remove REMOVAL
`
	toApprove = `The plan still holds. Approval code: APPROVAL
The code changes when the file changes. To copy the entries and keep the
originals, run:
  diskmap apply 'PLAN' --approve APPROVAL
`
	noneThere = `              Reason: an earlier run began to remove the originals in "/home/mix", and none of them is there now. Either they are all removed, or their drive isn't mounted. The record keeps them as removing
              If its originals are on a drive that isn't connected, connect it
              and run the same command again. If not, nothing is left to remove
              there, and no rerun can finish this entry. Nothing is lost as long
              as the copy is intact: all of it was read and compared before the
              first original was removed.

`
)

// From the copy to the removal, only through the command.
func TestRemove_CopiedByTheCommand(t *testing.T) {
	base, path, volume := copyable(t, "Documents/old", "Documents/mix/*")
	a := &archive{t, base, path, volume}
	file, err := plan.Read(t.Context(), path)
	a.must(err)
	if e := file.Entries(); len(e) != 2 || e[0].Kind != plan.Folder || e[1].Kind != plan.Files {
		t.Fatalf("%+v", e)
	}
	mix, old := base+"/home/Documents/mix", base+"/home/Documents/old"

	ctx, cancel := context.WithCancel(t.Context())
	first := &after{text: "Copied and checked", cancel: cancel}
	if err := a.runTo(ctx, first, &first.Builder, "--approve", file.Code); !errors.Is(err, context.Canceled) || a.states() != "verified" {
		t.Fatalf("%v, the record has %s", err, a.states())
	}
	one := a.code()

	const covered = `
Recorded as copied. A removal deletes the originals that still match their copy:
     200 MiB  ~/Documents/old
              to /drive/Docs/old

` + explained
	out, err := a.run()
	if err != nil {
		t.Error(err)
	}
	equal(t, dates.ReplaceAllString(out, "DATE"), `
Index /data/index-DATE.db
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

`+toApprove+covered)

	// An entry that can't be copied now has nothing to do with the originals of the other.
	a.write("home/Documents/mix/added", "x")
	out, err = a.run()
	if err == nil {
		t.Error("the changed entry passed")
	}
	list, why, _ := strings.Cut(out, "diskmap: ")
	equal(t, list, covered)
	equal(t, dates.ReplaceAllString(why, "DATE"), `the plan no longer holds:
  ~/Documents/mix (only the files directly in it): it is not in a plan made now: added was modified on DATE, which is too recent
  Make a new plan with: diskmap plan --save
`)
	a.must(os.Remove(mix + "/added"))

	out, err = a.run("--remove", one)
	equal(t, out, `
Comparing the originals and the copy of ~/Documents/old, 200 MiB
  copied to /drive/Docs/old
  Removed in 0s
Originals removed:
     200 MiB  ~/Documents/old
              to /drive/Docs/old
              Removed 1 file with 200 MiB.

This run removed 1 file with 200 MiB.
`)
	if _, gone := os.Lstat(old); err != nil || !errors.Is(gone, os.ErrNotExist) || a.states() != "done" {
		t.Errorf("%v, %v, the record has %s", err, gone, a.states())
	}

	out, err = a.run("--approve", file.Code)
	equal(t, out, `
Copying ~/Documents/mix (only the files directly in it), 200 MiB
  to /drive/Docs/mix
  Copied and checked 200 MiB in 0s
Originals removed before:
     200 MiB  ~/Documents/old
              to /drive/Docs/old

Copied and checked 1 folder with 200 MiB.
This run didn't change or delete any original.
`)
	if err != nil || a.states() != "done verified" || a.code() == one {
		t.Fatalf("%v, the record has %s", err, a.states())
	}

	out, err = a.run()
	equal(t, out, `
Everything in this plan was copied before.
This run didn't change or delete any original.

Recorded as copied. A removal deletes the originals that still match their copy:
     200 MiB  ~/Documents/mix (only the files directly in it)
              to /drive/Docs/mix

Originals removed before:
     200 MiB  ~/Documents/old
              to /drive/Docs/old

`+explained)
	if err != nil {
		t.Error(err)
	}

	before := tree(t, base)
	for _, code := range []string{one, "", file.Code} {
		out, err = a.run("--remove", code)
		equal(t, out, "diskmap: nothing was removed: the code doesn't approve removing the originals of what is copied now\n")
		if err == nil {
			t.Errorf("%q was accepted", code)
		}
	}
	if after := tree(t, base); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}

	out, err = a.run("--remove", a.code())
	equal(t, out, `
Comparing the originals and the copy of ~/Documents/mix (only the files directly in it), 200 MiB
  copied to /drive/Docs/mix
  Removed in 0s
Originals removed before:
     200 MiB  ~/Documents/old
              to /drive/Docs/old

Originals removed:
     200 MiB  ~/Documents/mix (only the files directly in it)
              to /drive/Docs/mix
              Removed 1 file with 200 MiB.

This run removed 1 file with 200 MiB.
`)
	if left := below(t, mix); err != nil || left != "app app/go.mod" || a.states() != "done done" {
		t.Errorf("%v, left %q, the record has %s", err, left, a.states())
	}

	const both = `Originals removed before:
     200 MiB  ~/Documents/old
              to /drive/Docs/old
     200 MiB  ~/Documents/mix (only the files directly in it)
              to /drive/Docs/mix

`
	before = tree(t, base)
	out, err = a.run()
	equal(t, out, "Everything in this plan was copied before.\n"+originalsUntouched+"\n\n"+both)
	again, failed := a.run("--approve", file.Code)
	equal(t, again, both+"Everything in this plan was copied before.\n"+originalsUntouched+"\n")
	if after := tree(t, base); err != nil || failed != nil || !maps.Equal(before, after) {
		t.Errorf("%v, %v\nbefore %v\nafter  %v", err, failed, before, after)
	}
}

// below has the paths of all that is below a folder.
func below(t *testing.T, root string) string {
	t.Helper()
	var found []string
	a := &archive{t: t}
	a.must(filepath.WalkDir(root, func(path string, _ os.DirEntry, err error) error {
		if path != root {
			found = append(found, strings.TrimPrefix(path, root+"/"))
		}
		return err
	}))
	return strings.Join(found, " ")
}

func TestRemove_RefusedBesideOneThatGoes(t *testing.T) {
	a := archived(t, "bad", "good", "mix/*")
	a.write("home/bad/a", "changed")
	a.write("home/good/.DS_Store", "changed")
	a.write("home/good/sub/new", "x")
	out, err := a.run("--remove", a.code())
	equal(t, out, `
Comparing the originals and the copy of ~/bad, 3.0 KiB
  copied to /drive/bad
Comparing the originals and the copy of ~/good, 3.0 KiB
  copied to /drive/good
  Removed in 0s
Comparing the originals and the copy of ~/mix (only the files directly in it), 2.0 KiB
  copied to /drive/mix
  Removed in 0s
Originals removed:
     3.0 KiB  ~/good
              to /drive/good
              Removed 2 files with 2.0 KiB.
              Stays, because it isn't empty: ~/good
              Stays, because Finder probably changed it or its copy: ~/good/.DS_Store
              Stays, because it isn't empty: ~/good/sub
     2.0 KiB  ~/mix (only the files directly in it)
              to /drive/mix
              Removed 2 files with 2.0 KiB.

Not finished:
     3.0 KiB  ~/bad
              to /drive/bad
              This run removed no file of it.
              Reason: remove the originals in "/home/bad": nothing was removed: the original "/home/bad/a": it has another size than when it was copied

This run removed 4 files with 4.0 KiB.
diskmap: the removal isn't finished for 1 folder
`)
	if left := below(t, a.base+"/home"); err == nil || left != "bad bad/.DS_Store bad/a bad/sub bad/sub/b good good/.DS_Store good/sub good/sub/new mix mix/sub mix/sub/b" || a.states() != "verified done done" {
		t.Errorf("%v, left %q, the record has %s", err, left, a.states())
	}
}

func TestRemove_Interrupted(t *testing.T) {
	a := archived(t, "old", "mix/*")
	a.begun("old", "/a")
	a.begun("mix", "/.DS_Store", "/a")
	const lists = `
Removal of the originals was interrupted:
     3.0 KiB  ~/old
              to /drive/old
     2.0 KiB  ~/mix (only the files directly in it)
              to /drive/mix

`
	out, err := a.run()
	equal(t, out, "Everything in this plan was copied before.\n"+originalsUntouched+"\n"+lists+explained)
	copied, failed := a.run("--approve", "APPROVAL")
	equal(t, copied, "diskmap: nothing was copied: the code doesn't approve this file as it is now\n")
	if err != nil || failed == nil || a.states() != "removing removing" {
		t.Errorf("%v, %v, the record has %s", err, failed, a.states())
	}

	out, err = a.run("--remove", a.code())
	const stuck = `Not finished:
     2.0 KiB  ~/mix (only the files directly in it)
              to /drive/mix
              This run removed no file of it. Already gone before: 2 files.
` + noneThere
	equal(t, out, `
Comparing the originals and the copy of ~/old, 3.0 KiB
  copied to /drive/old
  Removed in 0s
Comparing the originals and the copy of ~/mix (only the files directly in it), 2.0 KiB
  copied to /drive/mix
Originals removed:
     3.0 KiB  ~/old
              to /drive/old
              Removed 2 files with 2.0 KiB. Already gone before: 1 file.

`+stuck+`This run removed 2 files with 2.0 KiB.
diskmap: the removal isn't finished for 1 folder
`)
	if err == nil || a.states() != "done removing" {
		t.Errorf("%v, the record has %s", err, a.states())
	}

	out, err = a.run("--remove", a.code())
	equal(t, out, `
Comparing the originals and the copy of ~/mix (only the files directly in it), 2.0 KiB
  copied to /drive/mix
Originals removed before:
     3.0 KiB  ~/old
              to /drive/old

`+stuck+`This run removed no file.
diskmap: the removal isn't finished for 1 folder
`)
	if err == nil {
		t.Error("a stuck entry passed")
	}
}

// Only a folder entry has a recorded folder, which still shows that the drive of the originals is there.
func TestRemove_InterruptedWithoutAFileLeft(t *testing.T) {
	a := archived(t, "old", "mix/*")
	a.begun("old", "/.DS_Store", "/a", "/sub/b")
	a.begun("mix", "/.DS_Store", "/a")
	a.write("home/mix/.DS_Store", "new")
	out, err := a.run("--remove", a.code())
	equal(t, out, `
Comparing the originals and the copy of ~/old, 3.0 KiB
  copied to /drive/old
  Removed in 0s
Comparing the originals and the copy of ~/mix (only the files directly in it), 2.0 KiB
  copied to /drive/mix
Originals removed:
     3.0 KiB  ~/old
              to /drive/old
              This run removed no file of it. Already gone before: 3 files.

Not finished:
     2.0 KiB  ~/mix (only the files directly in it)
              to /drive/mix
              This run removed no file of it. Already gone before: 1 file.
              Stays, because Finder probably changed it or its copy: ~/mix/.DS_Store
`+noneThere+`This run removed no file.
diskmap: the removal isn't finished for 1 folder
`)
	if left := below(t, a.base+"/home"); err == nil || left != "mix mix/.DS_Store mix/sub mix/sub/b" || a.states() != "done removing" {
		t.Errorf("%v, left %q, the record has %s", err, left, a.states())
	}
}

type broken struct{}

func (broken) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestRemove_OutputFails(t *testing.T) {
	a := archived(t, "old")
	if err := applyPlan(t.Context(), []string{a.path}, longAgo, a.volume, broken{}); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("check: %v", err)
	}
	if err := applyPlan(t.Context(), []string{a.path, "--remove", a.code()}, longAgo, a.volume, broken{}); !errors.Is(err, io.ErrClosedPipe) || a.states() != "done" {
		t.Errorf("removal: %v, the record has %s", err, a.states())
	}
}

func TestRemove_DriveAway(t *testing.T) {
	a := archived(t, "first", "second")
	code := a.code()
	for why, volume := range map[string]volumeLookup{
		"file does not exist":             func(string) (mount.Volume, error) { return mount.Volume{}, os.ErrNotExist },
		`no drive is mounted at "/drive"`: func(string) (mount.Volume, error) { return mount.Volume{UUID: "U-1"}, nil },
		`their copy is on the volume with the UUID "U-1", but the one at "/drive" has "U-2"`: func(string) (mount.Volume, error) {
			return mount.Volume{Mounted: true, UUID: "U-2"}, nil
		},
	} {
		a.volume = volume
		out, err := a.run()
		if err == nil || a.code() != code {
			t.Errorf("%s: %v, code %q", why, err, a.code())
		}
		list, _, _ := strings.Cut(out, "diskmap: ")
		const note = `
              The drive with this copy isn't at its recorded place now. Without
              it, a removal leaves this entry as it is.
`
		equal(t, list, `
Recorded as copied. A removal deletes the originals that still match their copy:
     3.0 KiB  ~/first
              to /drive/first`+note+`     3.0 KiB  ~/second
              to /drive/second`+note+"\n"+explained)
		out, err = a.run("--remove", code)
		equal(t, out, `
Comparing the originals and the copy of ~/first, 3.0 KiB
  copied to /drive/first
Comparing the originals and the copy of ~/second, 3.0 KiB
  copied to /drive/second
Not finished:
     3.0 KiB  ~/first
              to /drive/first
              This run removed no file of it.
              Reason: the originals in "/home/first" stay: `+why+`
     3.0 KiB  ~/second
              to /drive/second
              This run removed no file of it.
              Reason: the originals in "/home/second" stay: `+why+`

This run removed no file.
diskmap: the removal isn't finished for 2 folders
`)
		if err == nil {
			t.Errorf("%s: the removal passed", why)
		}
	}
	if a.states() != "verified verified" {
		t.Error(a.states())
	}
}

func TestRemove_Stopped(t *testing.T) {
	a := archived(t, "first", "second")
	ctx, cancel := context.WithCancel(t.Context())
	out := &after{text: "Removed in", cancel: cancel}
	err := a.runTo(ctx, out, &out.Builder, "--remove", a.code())
	equal(t, out.String(), `
Comparing the originals and the copy of ~/first, 3.0 KiB
  copied to /drive/first
  Removed in 0s
Comparing the originals and the copy of ~/second, 3.0 KiB
  copied to /drive/second
Originals removed:
     3.0 KiB  ~/first
              to /drive/first
              Removed 3 files with 3.0 KiB.

Not finished:
     3.0 KiB  ~/second
              to /drive/second
              This run removed no file of it.
              Reason: remove the originals in "/home/second": nothing was removed: context canceled

This run removed 3 files with 3.0 KiB.
diskmap: stopped before the removal was finished: context canceled
`)
	if !errors.Is(err, context.Canceled) || a.states() != "done verified" {
		t.Errorf("%v, the record has %s", err, a.states())
	}
}

// These need a failure in the middle of an entry, which the command has no way to cause.
func TestRemoval_StoppedInAnEntry(t *testing.T) {
	m := moves.Move{Source: "/homes/me/old\x1b", Destination: "/mnt/archive/old", Kind: plan.Folder, Bytes: 4 << 20, State: moves.Verified}
	next := m
	next.Source, next.Destination = "/homes/me/next", "/mnt/archive/next"
	for _, tc := range []struct {
		removed transfer.Removed
		want    string
	}{
		{transfer.Removed{Files: 1, Bytes: 1 << 20, Stayed: []string{"sub"}}, `
              Removed 1 file with 1.0 MiB.
              Stays, because it isn't empty: ~/old\x1b/sub
`},
		{transfer.Removed{Stayed: []string{".DS_Store"}}, `
              This run removed no file of it.
`},
	} {
		p := printer{home: "/homes/me"}
		res := apply.Removal{Left: []apply.Originals{{Move: m, Removed: tc.removed, Begun: true, Err: errors.New("why\x1b")}, {Move: next}}}
		lines, _ := res.Lines(t.Context(), p.home, res.Left[0].Err)
		p.lines(lines)
		total := "no file"
		if tc.removed.Files > 0 {
			total = "1 file with 1.0 MiB"
		}
		equal(t, p.String(), `
Not finished:
     4.0 MiB  ~/old\x1b
              to /mnt/archive/old`+tc.want+`              Reason: why\x1b
              The removal of this entry has begun. Once the reason is dealt
              with, run the same command again. It goes on with what is left, if
              anything.
     4.0 MiB  ~/next
              to /mnt/archive/next
              This run removed no file of it.
              Reason: the run stopped before it.

This run removed `+total+`.
`)
	}
}

func TestCopying_LiveLineOfARemoval(t *testing.T) {
	e := plan.Entry{Source: "/homes/me/a", Destination: "/drive/a", Kind: plan.Folder, Logical: 4 << 20}
	var out strings.Builder
	c := copying{out: &out, home: "/homes/me", live: true, removing: true}
	for _, p := range []apply.Progress{{Phase: apply.Started}, {Phase: apply.Reading, Bytes: 1 << 20}, {Phase: apply.Started}, {Phase: apply.Removing, Bytes: 2 << 20}, {Phase: apply.Removed}} {
		p.Entry = e
		c.last = time.Time{}
		c.progress(p)
	}
	const started = "\r\x1b[KComparing the originals and the copy of ~/a, 4.0 MiB\n  copied to /drive/a\n"
	if want := started + "\r\x1b[K  1.0 MiB of 4.0 MiB read back" + started +
		"\r\x1b[K  2.0 MiB of 4.0 MiB read again while removing\r\x1b[K  Removed in 0s\n"; out.String() != want {
		t.Errorf("printed %q, want %q", out.String(), want)
	}
}
