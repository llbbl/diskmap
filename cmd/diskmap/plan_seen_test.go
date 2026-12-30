package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/moves"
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
  In a run of a saved plan, these folders will be read and recorded, not copied.
  This check did not compare the contents, so keep the originals. If diskmap
  made the copy itself, diskmap moves says whether it was verified.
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
			`{"kind":"adopt","original":{"path":"/home/me/a"},"files_only":false,"target":{"path":"/mnt/nas/a"},"destination":"nas","length_bytes":2147483648,"allocated_bytes":1073741824,"file_count":1200,"age_days":800,"warnings":[]},`+
			`{"kind":"adopt","original":{"path":"/home/me/b"},"files_only":true,"target":{"path":"/mnt/archive/b"},"destination":"external","length_bytes":1073741824,"allocated_bytes":1073741824,"file_count":1,"age_days":700,"warnings":[{"code":"links-left-out","message":"links and special files directly in this folder are not included"}]}]},"not_planned":`,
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

// thereToo saves a plan in which Documents/there is at its target already, with this content, and Documents/other isn't.
func thereToo(t *testing.T, content string) (base, path string, volume volumeLookup) {
	t.Helper()
	base, _, volume = copyable(t, "Documents/there", "Documents/other")
	from, to := base+"/home/Documents/there", base+"/drive/Docs/there"
	st, err := os.Stat(from + "/x")
	folder, failed := os.Stat(from)
	if err = errors.Join(err, failed, os.MkdirAll(to, 0o755), os.WriteFile(to+"/x", []byte(content), 0o600)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Truncate(to+"/x", st.Size()), os.Chtimes(to+"/x", st.ModTime(), st.ModTime()), os.Chtimes(to, folder.ModTime(), folder.ModTime()),
		os.RemoveAll(base+"/data/plans"), printPlan(t.Context(), []string{"--save"}, longAgo, volume, io.Discard)); err != nil {
		t.Fatal(err)
	}
	return base, list(t, base+"/data/plans")[0], volume
}

func TestApply_WhatIsAlreadyThere(t *testing.T) {
	for name, tc := range map[string]struct{ content, end, err string }{
		"same contents": {"x", "  Compared and recorded 200 MiB in 0s\n" +
			"Copied and checked 1 folder with 200 MiB.\n" +
			"Read and recorded 1 folder with 200 MiB, not copied. Both sides have the same\ncontents.\n" +
			originalsUntouched + "\n", ""},
		"other contents": {"y", "Copied and checked 1 folder with 200 MiB.\n" +
			"Not recorded, and diskmap changed nothing on either side:\n  ~/Documents/there\n" +
			"              Reason: compare \"BASE/home/Documents/there\" with what is at \"BASE/drive/Docs/there\": at the destination, \"x\" has another content\n" +
			originalsUntouched + "\n", "1 folder could not be recorded as a copy"},
	} {
		t.Run(name, func(t *testing.T) {
			base, path, volume := thereToo(t, tc.content)
			try := func(args ...string) (string, error) {
				var out strings.Builder
				err := applyPlan(t.Context(), append([]string{path}, args...), longAgo, volume, &out)
				return regexp.MustCompile(` in \d+s\n`).ReplaceAllString(strings.ReplaceAll(out.String(), base, "BASE"), " in 0s\n"), err
			}
			file, err := plan.Read(t.Context(), path)
			if err != nil || len(file.Entries()) != 2 {
				t.Fatalf("%v, %d entries", err, len(file.Entries()))
			}
			out, err := try()
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"\nTo nas at BASE/drive: 1 folder, needs 200 MiB\n",
				"\nAlready at the destination, not verified: 1 folder\n  In a run of a saved plan, this folder will be read and recorded, not copied.\n",
				"~/Documents/there\n              at BASE/drive/Docs/there on nas, 1 file\n",
				"The originals stay. To copy the entries,\nand to read and record what is already there, run:\n  diskmap apply 'BASE", "' --approve " + file.Code + "\n"} {
				if !strings.Contains(out, want) {
					t.Errorf("%q is not in\n%s", want, out)
				}
			}

			before, originals := tree(t, base+"/drive/Docs/there"), tree(t, base+"/home")
			out, err = try("--approve", file.Code)
			if tc.err == "" && err != nil || tc.err != "" && !strings.Contains(fmt.Sprint(err), tc.err) || !strings.HasSuffix(out, tc.end) ||
				!strings.Contains(out, "Comparing ~/Documents/there, 200 MiB\n  with what is at BASE/drive/Docs/there\n") {
				t.Errorf("%v, printed\n%s", err, out)
			}
			if after := tree(t, base+"/drive/Docs/there"); !maps.Equal(before, after) {
				t.Errorf("before %v\nafter  %v", before, after)
			}
			if !maps.Equal(originals, tree(t, base+"/home")) {
				t.Error("the originals changed")
			}
			var moved strings.Builder
			if err := listMoves(nil, &moved); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(moved.String(), "  adopted  ~/Documents/there at "+base+"/drive/Docs/there\n"); got != (tc.err == "") ||
				!strings.Contains(moved.String(), "  ~/Documents/other to "+base+"/drive/Docs/other\n") {
				t.Errorf("moves\n%s", moved.String())
			}
			if tc.err != "" {
				return
			}

			var audited strings.Builder
			if err := auditMoves(t.Context(), nil, volume, &audited); err != nil || strings.Count(audited.String(), "\n              "+apply.Adopted[:40]) != 1 {
				t.Errorf("%v, audit\n%s", err, audited.String())
			}
			var again strings.Builder
			if err := printPlan(t.Context(), nil, longAgo, volume, &again); err != nil || strings.Contains(again.String(), "Already at the destination") ||
				!strings.Contains(again.String(), "\nLeft out, because the record of moves already has a verified copy there: 2\nfolders.\n") {
				t.Errorf("%v, planned again\n%s", err, again.String())
			}
			out, err = try()
			_, command, found := strings.Cut(out, " --remove ")
			if err != nil || !found || !strings.Contains(out, "Everything in this plan was copied or recorded before.\n") {
				t.Fatalf("%v, printed\n%s", err, out)
			}
			if out, err = try("--remove", strings.TrimSpace(command)); err != nil {
				t.Errorf("%v, printed\n%s", err, out)
			}
			for _, gone := range []string{"there/x", "other/x"} {
				if _, err := os.Lstat(base + "/home/Documents/" + gone); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s: %v", gone, err)
				}
			}
			if after := tree(t, base+"/drive/Docs/there"); !maps.Equal(before, after) {
				t.Errorf("after the removal, before %v\nafter  %v", before, after)
			}
		})
	}
}

func TestJSON_Adopted(t *testing.T) {
	base, path, volume := thereToo(t, "x")
	file, err := plan.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	try := func(args ...string) string {
		t.Helper()
		var out strings.Builder
		if err := applyPlan(t.Context(), append([]string{path}, args...), longAgo, volume, &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	has(t, try("--json"), `"entries":[{"kind":"copy","original":{"path":`+quoted(t, base+"/home/Documents/other")+`}`,
		`"already_there":{"total_count":1,`, `"rows":[{"kind":"adopt","original":{"path":`+quoted(t, base+"/home/Documents/there")+`}`)
	try("--approve", file.Code)
	has(t, try("--json"), `"outcome":"copied-before"`, `"copy":{"path":`+quoted(t, base+"/drive/Docs/there")+`},"size_bytes":209715200,"adopted":true,"drive_available":true`,
		`"copy":{"path":`+quoted(t, base+"/drive/Docs/other")+`},"size_bytes":209715200,"adopted":false,"drive_available":true`)
	var out strings.Builder
	if err := listMoves([]string{"--json"}, &out); err != nil {
		t.Fatal(err)
	}
	has(t, out.String(), `"adopted":true,"started_at":`, `"adopted":false,"started_at":`)
}

func TestAudit_AdoptionText(t *testing.T) {
	for state, want := range map[moves.State]string{
		moves.Copying: "Recording interrupted (state copying), unless it is still running.",
		moves.Failed:  "This is no longer recorded as a copy. diskmap changed nothing there.",
	} {
		p := printer{home: "/home/me"}
		p.audited(apply.Audited{Move: moves.Move{ID: "A", Source: "/home/me/a", Destination: "/mnt/nas/a", Kind: plan.Folder, State: state, Adopted: true}}, false)
		for _, line := range []string{want, "at /mnt/nas/a ", "Adopted: diskmap did not make this copy, but read and compared both sides."} {
			if !strings.Contains(strings.Join(strings.Fields(p.String()), " "), line) {
				t.Errorf("%q is not in\n%s", line, p.String())
			}
		}
		if strings.Contains(p.String(), "cleans up") || strings.Contains(p.String(), "given up") {
			t.Errorf("printed\n%s", p.String())
		}
	}
}
