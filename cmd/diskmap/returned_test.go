package main

import (
	"os"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/moves"
)

// returns records that a copy back of the newest move began, and with finished also that it ended.
func (a *archive) returns(finished bool) {
	a.t.Helper()
	record, err := moves.Open(a.base+"/data", os.Getenv("DISKMAP_CONFIG"))
	a.must(err)
	id := a.newest().ID
	a.must(record.BeginReturn(id))
	if finished {
		a.must(record.Change(id, moves.Returned))
	}
	a.must(record.Close())
}

func TestAudit_CopiedBack(t *testing.T) {
	const (
		about = "     3.0 KiB  ~/old\n              to BASE/drive/old\n"
		rest  = "              2 files are" + auditQuick + "              Missing: BASE/drive/old/a\n\nThis audit changed nothing.\n"
	)
	a := archived(t, "old")
	a.change(moves.Removing)
	a.must(os.RemoveAll(a.base+"/home/old"), os.Remove(a.base+"/drive/old/a"))
	a.returns(false)
	id := a.newest().ID
	a.must(os.MkdirAll(a.base+"/home/.diskmap-staging/"+id, 0o700))
	out, err := a.audit()
	if err == nil {
		t.Error("no error")
	}
	equal(t, out, about+"              move ID, removing\n"+
		"              Copy back interrupted, unless it is still running. Files can\n              already be at the original place or in its staging folder, so keep\n              both and the archived copy. To see how to finish it, run: diskmap\n              back ID\n"+
		"              Leftover: BASE/home/.diskmap-staging/ID\n"+
		"              Removal of the originals was interrupted before the copy back\n              began, and it can't go on now. Some originals may be gone; keep\n              both places.\n"+
		"              None of the originals is at its source now. They can be gone,\n              behind a link, or on a drive that isn't connected.\n"+
		"              2 files are"+auditQuick+auditLost+"              Missing: BASE/drive/old/a\n\nThis audit changed nothing.\n")
	out, err = a.auditJSON(t.Context())
	if err == nil {
		t.Error("no error")
	}
	has(t, out, `"status":"problems"`, `{"kind":"copy-back-interrupted","level":"fail","message":"Copy back interrupted, `, `"rows":[{"path":"`+a.base+`/home/.diskmap-staging/`+id+`"`,
		`{"kind":"removal-interrupted","level":"fail","message":"Removal of the originals was interrupted before the copy back began, `)

	a.returns(true)
	out, err = a.audit()
	if err != nil {
		t.Error(err)
	}
	equal(t, out, about+"              move ID, returned\n"+
		"              The copy back is finished, but its staging folder is still there.\n              Leftover: BASE/home/.diskmap-staging/ID\n"+
		"              Copied back to the original place, where diskmap doesn't look at\n              the files now. A difference in the archived copy is only a\n              warning.\n"+rest)
	out, err = a.auditJSON(t.Context())
	if err != nil || strings.Contains(out, `"level":"fail"`) || strings.Contains(out, "original-") {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
	has(t, out, `"status":"ok"`, `"state":"returned"`, `{"kind":"copy-back-interrupted","level":"warn"`, `{"kind":"missing","level":"warn"`)
}

func TestAudit_CopyBackWithoutLeftovers(t *testing.T) {
	a := archived(t, "old")
	a.change(moves.Removing, moves.Done)
	a.must(os.RemoveAll(a.base + "/home/old"))
	a.returns(false)
	out, err := a.audit()
	if err == nil || err.Error() != "the audit found problems" {
		t.Errorf("err = %v", err)
	}
	equal(t, out, "     3.0 KiB  ~/old\n              to BASE/drive/old\n              move ID, done\n"+
		"              Copy back interrupted, unless it is still running. Files can\n              already be at the original place, so keep them and the archived\n              copy. To see how to finish it, run: diskmap back\n              ID\n"+
		"              3 files are"+auditQuick+"\nThis audit changed nothing.\n")
	out, err = a.auditJSON(t.Context())
	if err == nil {
		t.Error("no error")
	}
	has(t, out, `"status":"problems"`, `"findings":[{"kind":"copy-back-interrupted","level":"fail","message":"Copy back interrupted, `, `"total_count":0,"original_count":null,"truncated":false,"rows":[]}]`)

	a.volume = missing // it is also listed without the drive, unlike other finished moves
	if out, err := a.audit(); err == nil || !strings.Contains(out, "move ID, done\n              Copy back interrupted, ") {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
	a.returns(true)
	if out, err := a.audit(); err != nil || strings.Contains(out, "move ID") {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
}

func TestBack_AfterACopyBack(t *testing.T) {
	a := archived(t, "old")
	a.volume = roomy
	a.must(os.RemoveAll(a.base + "/home/old"))
	a.returns(false)
	out, err := a.back()
	a.must(err)
	says(t, out, "An earlier copy back was interrupted, unless it is still running. A run removes\nwhat is left of it in its staging folder, and copies everything again.\n",
		"To copy this back, run:\n")
	out, err = a.back("--json")
	a.must(err)
	has(t, out, `"status":"ok"`, `"state":"verified"`, `"next":"copy"`)

	a.write("home/.diskmap-staging/"+a.newest().ID+"/mine", "x")
	out, err = a.back("--json")
	if err == nil {
		t.Error("no error")
	}
	has(t, out, `"status":"problems"`, `"next":null`, `"refusals":[{"code":"copy-back-interrupted","message":"An earlier copy back left something that a run can't remove: `)
	a.must(os.RemoveAll(a.base + "/home/.diskmap-staging"))

	a.returns(true)
	out, err = a.back()
	if err == nil {
		t.Error("no error")
	}
	says(t, out, "  This was already copied back to \"BASE/home/old\".\n    To move it to the archive again, make a new plan with: diskmap plan --save\n")
	out, err = a.back("--json")
	if err == nil {
		t.Error("no error")
	}
	has(t, out, `"status":"problems"`, `"state":"returned"`, `"next":null`, `"refusals":[{"code":"already-copied-back",`)
	decoded(t, out)
}

func TestBack_DamagedRecordFile(t *testing.T) {
	a := archived(t, "old")
	a.volume = roomy
	a.must(os.RemoveAll(a.base+"/home/old"), os.WriteFile(a.base+"/data/moves.db", []byte("x"), 0o600))
	out, err := a.back("--json")
	if err == nil {
		t.Error("no error")
	}
	has(t, out, `"status":"problems"`, `"refusals":[{"code":"record-unusable","message":"The two files of the record contradict each other, or one of them can't be used, `, `"warnings":[{"code":"record-problem",`)
}
