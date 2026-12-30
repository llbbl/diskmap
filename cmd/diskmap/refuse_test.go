package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

const (
	tooMany    = " at once are too many for memory.limit in the config: "
	moreMemory = "Raise memory.limit in the config"
)

// With 16 MiB and 4 KiB for each file, "16388 KiB" is enough for one of them.
func TestMemory_CopyRefusesTheWholePlan(t *testing.T) {
	base, _, volume := copyable(t, "Documents/old", "Documents/other")
	extra, plans := base+"/home/Documents/other/y", base+"/data/plans"
	st, err := os.Stat(base + "/home/Documents/other/x")
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(extra, []byte("y"), 0o600), os.Chtimes(extra, st.ModTime(), st.ModTime()), os.RemoveAll(plans),
		scanFolders(t.Context(), nil, &strings.Builder{}), printPlan(t.Context(), []string{"--save"}, longAgo, volume, &strings.Builder{})); err != nil {
		t.Fatal(err)
	}
	path := list(t, plans)[0]
	file, err := plan.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	try := func(args ...string) (string, error) {
		t.Helper()
		var out strings.Builder
		err := applyPlan(t.Context(), append([]string{path}, args...), longAgo, volume, &out)
		return out.String(), err
	}
	want, err := try()
	if err != nil {
		t.Fatal(err)
	}
	limited(t, "limit = '1 GiB'")
	if out, err := try(); err != nil || out != want {
		t.Errorf("err = %v, printed\n%swant\n%s", err, out, want)
	}

	limited(t, "limit = '16388 KiB'")
	const other = "~/Documents/other: 2 files" + tooMany + "16 MiB allows 1 file"
	const newPlan = moreMemory + ", or make a new plan without that. In the plan of the viewer, Space leaves an entry out"
	const refusal = "the plan no longer holds:\n  " + other + "\n  " + newPlan
	if out, err := try(); err == nil || err.Error() != refusal || out != "" {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
	out, err := try("--json")
	if err == nil || err.Error() != refusal {
		t.Errorf("err = %v", err)
	}
	says(t, out, `"status":"problems","data":{"outcome":"no-longer-holds","refusals":[{"message":"`+other+`"},{"message":"`+newPlan+`"}],"plan":null`)
	out, err = try("--approve", file.Code)
	if err == nil || err.Error() != refusal {
		t.Errorf("err = %v", err)
	}
	says(t, out, "Nothing was copied.\nNot copied:\n", "  ~/Documents/old\n", "  ~/Documents/other\n", apply.Untouched)
	if left := list(t, base+"/drive"); len(left) != 0 {
		t.Errorf("the drive has %q", left)
	}

	// One entry was interrupted, so there is a code that finishes only that one.
	old := file.Entries()[slices.IndexFunc(file.Entries(), func(e plan.Entry) bool { return strings.HasSuffix(e.Source, "/old") })]
	interrupted(t, base, file.Hash, old)
	limited(t, "limit = '1 B'")
	const none = "~/Documents/other: 2 files" + tooMany + "1 B allows 0 files"
	out, err = try()
	if err == nil || !strings.Contains(err.Error(), none) || strings.Contains(err.Error(), "~/Documents/old") {
		t.Errorf("err = %v", err)
	}
	says(t, strings.Join(strings.Fields(out), " "), "Interrupted. A run finishes these", "Under the memory limit, a run finishes only what was interrupted. "+
		"What is too large for the limit isn't copied, nor is anything else that is new. Approval code: "+file.Code+". If the limit is raised first, it approves copying the rest too. "+
		"To finish only what was interrupted, run: diskmap apply '"+path+"' --approve "+file.Code)
	if out, err := try("--json"); err == nil || strings.Contains(out, file.Code) {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
	out, err = try("--approve", file.Code)
	if err == nil || !strings.Contains(err.Error(), none) {
		t.Errorf("err = %v", err)
	}
	says(t, out, "Copied and checked 1 folder", "Not copied:\n", "  ~/Documents/other\n")

	limited(t, "limit = '16392 KiB'")
	if out, err := try("--approve", file.Code); err != nil || !strings.Contains(out, "Copied and checked 1 folder") {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
}

func TestMemory_RemovalAndCopyBackAreRefused(t *testing.T) {
	a := archived(t, "old")
	const reason = "3 files" + tooMany + "1 B allows 0 files"
	limited(t, "limit = '1 B'")
	before := maps.Clone(tree(t, a.base+"/home"))

	const note = "A removal leaves this entry as it is: " + reason + ". " + moreMemory + "."
	out, _ := a.run() // nothing is left that the check of a plan accepts, but that is only about copies
	says(t, strings.Join(strings.Fields(out), " "), note, "To delete the originals, run:")
	out, err := checkedJSON(t.Context(), t, a.volume, a.path)
	says(t, out+fmt.Sprint(err), `"drive_available":true,"message":"`+note+`"`)
	out, err = a.run("--remove", a.code())
	if err == nil {
		t.Error("the removal was not refused")
	}
	says(t, out, "Not finished:\n", `Reason: the originals in "/home/old" stay: `+reason+". "+moreMemory+"\n", "This run removed no file.\n")
	if after := tree(t, a.base+"/home"); !maps.Equal(before, after) || a.states() != "verified" {
		t.Errorf("states %s, before %v\nafter  %v", a.states(), before, after)
	}

	a.volume = roomy
	a.change(moves.Removing, moves.Done)
	a.must(os.RemoveAll(a.base + "/home/old"))
	const why = `/home/old\" can't be copied back under the memory limit: ` + reason + ". Raise memory.limit in the config and check again."
	out, err = a.back()
	if err == nil {
		t.Error("the copy back was not refused")
	}
	says(t, strings.Join(strings.Fields(out), " "), "This can't be copied back now:", strings.ReplaceAll(why, `\"`, `"`))
	if out, err = a.back("--json"); err == nil {
		t.Error("the copy back was not refused")
	}
	says(t, out, `"status":"problems"`, `"next":null`, `"refusals":[{"code":"memory-limit","message":"\"BASE`+why+`"}]`)

	limited(t, "")
	said, err := a.moveBack(a.newest().ID)
	a.must(err)
	_, code, _ := strings.Cut(strings.TrimSpace(said), "  diskmap back ID --approve ")
	limited(t, "limit = '1 B'")
	if out, err = a.moveBack(a.newest().ID, "--approve", code); err == nil || a.states() != "done" {
		t.Errorf("err = %v, state %s", err, a.states())
	}
	says(t, out, "This run copied nothing back.")
	if left := tree(t, a.base+"/home"); len(left) != 1 {
		t.Errorf("the home folder has %v", left)
	}
	limited(t, "limit = '1 GiB'")
	if out, err := a.approved(); err != nil || a.states() != "returned" {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
}

// A config that can't be read must not hide what that means for the run.
func TestMemory_BrokenConfigSaysWhatWasNotDone(t *testing.T) {
	a := archived(t, "old")
	file, err := plan.Read(t.Context(), a.path)
	a.must(err)
	codes := map[string]string{"--approve": file.Code, "--remove": a.code()}
	limited(t, "limit = '4 big'")
	for flag, want := range map[string]string{"--approve": "nothing was copied: ", "--remove": "nothing was removed: "} {
		if _, err := a.run(flag, codes[flag]); err == nil || !strings.HasPrefix(err.Error(), want) || !strings.Contains(err.Error(), `"4 big" is not a size`) {
			t.Errorf("%s: err = %v", flag, err)
		}
	}
	if _, err := a.run(); err == nil || !strings.Contains(err.Error(), `"4 big" is not a size`) {
		t.Errorf("err = %v", err)
	}
}
