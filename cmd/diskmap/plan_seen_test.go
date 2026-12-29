package main

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
)

// seenPlan has a folder and the files of another one at their targets already, and a third one in part.
func seenPlan() *plan.Plan {
	return &plan.Plan{Index: "/mnt/archive/index-a.db", About: "Scanned.",
		Seen: []plan.Entry{
			{Source: "/home/me/a", DestinationName: "nas", Destination: "/mnt/nas/a", Kind: plan.Folder, Files: 1200, Logical: 2 << 30, Allocated: 1 << 30, IdleDays: 800},
			{Source: "/home/me/b", DestinationName: "external", Destination: "/mnt/archive/b", Kind: plan.Files, Files: 1, Logical: 1 << 30, Allocated: 1 << 30, IdleDays: 700,
				Warnings: []string{plan.WarnLeftOut}},
		},
		Undecided: []plan.Candidate{{Row: report.Row{Section: report.Unused, Path: "/home/me/c", Allocated: 3 << 30, IdleDays: 600},
			Why:   plan.WhyTargetTaken + "/mnt/nas/c. By size and time, 412 of 500 files are already there, 3 differ, 85 are new",
			Found: &plan.Comparison{There: 412, Differing: 3, New: 85, Links: 1, Others: 2, Extra: 1}}}}
}

const seenText = `
Index /mnt/archive/index-a.db
Scanned.

Could be moved: nothing

Already at the destination, not verified: 2 folders
  This check did not compare the contents, so these folders are left out of the
  plan. Keep the originals. If diskmap made the copy itself, diskmap moves says
  whether it was verified.
     2.0 GiB  800 days old  ~/a
              at /mnt/nas/a on nas, 1,200 files
     1.0 GiB  700 days old  ~/b (only the files directly in it)
              at /mnt/archive/b on external, 1 file
              Warning: links and special files directly in this folder are not
              included.

For you to decide: 1 folder
     3.0 GiB  600 days old  ~/c
              Not in the plan: something is already at its target /mnt/nas/c. By
              size and time, 412 of 500 files are already there, 3 differ, 85
              are new.

Nothing was moved just now. diskmap apply can copy what is in a saved plan. The
originals stay until you approve their removal too, so a copy alone frees no
space.
`

func TestPlan_SeenText(t *testing.T) {
	p := printer{home: "/home/me"}
	p.plan(seenPlan())
	equal(t, p.String(), seenText)
}

func TestJSON_PlanSeen(t *testing.T) {
	has(t, written(t, planJSON(seenPlan(), false, "")),
		`"needed_bytes":0,"reclaimable_bytes":0,"destinations":[],"already_there":{"total_count":2,"compared_by":"size-and-time","message":"`+seenPlan().SeenNote()+`","rows":[`+
			`{"original":{"path":"/home/me/a"},"files_only":false,"target":{"path":"/mnt/nas/a"},"destination":"nas","length_bytes":2147483648,"allocated_bytes":1073741824,"file_count":1200,"age_days":800,"warnings":[]},`+
			`{"original":{"path":"/home/me/b"},"files_only":true,"target":{"path":"/mnt/archive/b"},"destination":"external","length_bytes":1073741824,"allocated_bytes":1073741824,"file_count":1,"age_days":700,"warnings":[{"code":"links-left-out","message":"links and special files directly in this folder are not included"}]}]},"not_planned":`,
		`"reason":"target-taken","last_use_unknown":null,"message":"Not in the plan: something is already at its target /mnt/nas/c. By size and time, 412 of 500 files are already there, 3 differ, 85 are new.",`+
			`"at_target":{"compared_by":"size-and-time","file_count":500,"there_count":412,"differing_count":3,"new_count":85,"differing_link_count":1,"missing_link_or_folder_count":2,"only_there_count":1}}`)
}

// The section must never read as if an original could go. The rest of a plan says "Removing the originals" for its entries.
func TestPlan_SeenSuggestsNoRemoval(t *testing.T) {
	_, section, _ := strings.Cut(seenText, "\nAlready at ")
	section, _, _ = strings.Cut(section, "\nNothing was moved")
	out := written(t, planJSON(seenPlan(), false, ""))
	_, fields, _ := strings.Cut(out, `"already_there":`)
	for _, said := range []string{section, fields} {
		if said == "" {
			t.Error("found nothing to check")
		}
		for _, word := range []string{"safe", "delete", "remove", "removal", "backed up", "backup"} {
			if strings.Contains(strings.ToLower(said), word) {
				t.Errorf("%q is in\n%s", word, said)
			}
		}
	}
}

func TestApply_NextToWhatIsAlreadyThere(t *testing.T) {
	base, _, volume := copyable(t, "Documents/there", "Documents/other")
	from, to := base+"/home/Documents/there/x", base+"/drive/Docs/there/x"
	st, err := os.Stat(from)
	if err = errors.Join(err, os.MkdirAll(filepath.Dir(to), 0o755), os.WriteFile(to, []byte("y"), 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Truncate(to, st.Size()), os.Chtimes(to, st.ModTime(), st.ModTime()), os.RemoveAll(base+"/data/plans")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := printPlan(t.Context(), []string{"--save"}, longAgo, volume, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "not verified: 1 folder\n") || !strings.Contains(out.String(), "~/Documents/there\n              at "+base+"/drive/Docs/there on nas, 1 file\n") {
		t.Errorf("printed\n%s", out.String())
	}
	path := list(t, base+"/data/plans")[0]
	saved, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(saved), "Documents/there") {
		t.Errorf("%v, saved\n%s", err, saved)
	}
	file, err := plan.Read(t.Context(), path)
	if err != nil || len(file.Entries()) != 1 {
		t.Fatalf("%v, %d entries", err, len(file.Entries()))
	}
	before, originals := tree(t, base+"/drive/Docs/there"), tree(t, base+"/home")
	if err := applyPlan(t.Context(), []string{path, "--approve", file.Code}, longAgo, volume, io.Discard); err != nil {
		t.Fatal(err)
	}
	if after := tree(t, base+"/drive/Docs/there"); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	if !maps.Equal(originals, tree(t, base+"/home")) {
		t.Error("the originals changed")
	}
	if got := list(t, base+"/drive/Docs"); len(got) != 2 {
		t.Errorf("the drive has %q", got)
	}
}
