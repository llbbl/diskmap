package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/transfer"
)

// back runs the command like main does, with BASE and ID as in audit. It also checks that nothing changes.
func (a *archive) back(args ...string) (string, error) {
	a.t.Helper()
	id := a.newest().ID
	for _, dir := range []string{"/data", "/conf"} { // or else it wouldn't show if the check made them
		if err := os.Remove(a.base + dir + "/moves.lock"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			a.t.Fatal(err)
		}
	}
	before := everything(a.t, a.base)
	out, err := a.moveBack(append(args, id)...)
	if after := everything(a.t, a.base); !maps.Equal(before, after) {
		a.t.Errorf("before %v\nafter  %v", before, after)
	}
	return approvalCode.ReplaceAllString(out, "${1}CODE"), err
}

var approvalCode = regexp.MustCompile(`(Approval code: |--approve )[0-9a-f]{12}\b`)

func (a *archive) moveBack(args ...string) (string, error) {
	a.t.Helper()
	var out strings.Builder
	err := withJSONError(&out, "back", args, moveBack(a.t.Context(), args, a.volume, &out))
	if all := out.String() + fmt.Sprint(err); !wantsJSON(args) && strings.ContainsAny(all, "\x1b\u202e") {
		a.t.Errorf("printed %q", all)
	}
	return strings.NewReplacer(a.base, "BASE", a.newest().ID, "ID").Replace(out.String()), err
}

func says(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(out, want) {
			t.Errorf("%q is not in\n%s", want, out)
		}
	}
}

// approved copies the newest move back with the code of a check.
func (a *archive) approved() (string, error) {
	a.t.Helper()
	id := a.newest().ID
	said, err := a.moveBack(id)
	a.must(err)
	_, code, _ := strings.Cut(strings.TrimSpace(said), "  diskmap back ID --approve ")
	return a.moveBack(id, "--approve", code)
}

// everything has all but the last access, which reading can change.
func everything(t *testing.T, root string) map[string]string {
	t.Helper()
	found := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		var st unix.Stat_t
		if err = errors.Join(err, unix.Lstat(path, &st)); err != nil {
			return err
		}
		var content []byte
		if d.Type().IsRegular() {
			content, err = os.ReadFile(path)
		}
		found[path] = fmt.Sprintf("%d %d %o %d %d %d %v %v %x", st.Ino, st.Nlink, st.Mode, st.Uid, st.Gid, st.Size, st.Mtim, st.Ctim, sha256.Sum256(content))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

func roomy(string) (mount.Volume, error) {
	return mount.Volume{Mounted: true, UUID: "U-1", MountPoint: "/mnt/home", Free: 5 << 30}, nil
}

const backLimits = `
A run compares the contents with the record before it puts anything in place.
The archived copy stays where it is.
The record has no extended attributes, which include resource forks on macOS.
They come from the archived copy, and nothing can show whether they are still
complete. Access control lists and file flags don't come back.

Approval code: CODE
This check changed nothing. To copy this back, run:
  diskmap back ID --approve CODE
`

func TestBack_Folder(t *testing.T) {
	a := archived(t, "old")
	a.volume = roomy
	a.change(moves.Removing, moves.Done)
	a.must(os.RemoveAll(a.base + "/home/old"))
	out, err := a.back()
	if err != nil {
		t.Error(err)
	}
	equal(t, out, `
     3.0 KiB  ~/old
              to BASE/drive/old
              move ID, done

Nothing is in the way of copying this back. The archived copy has the recorded
names, kinds, sizes and times. Contents were not read.
  To copy: 3 files with 3.0 KiB
  From: BASE/drive/old
  To: BASE/home/old
  Free there: 5.0 GiB, on the volume mounted at /mnt/home
`+backLimits)
	out, err = a.back("--json")
	if err != nil {
		t.Error(err)
	}
	equal(t, out, `{"schema":1,"command":"back","status":"ok","data":{"id":"ID","state":"done","original":{"path":"BASE/home/old"},"files_only":false,`+
		`"copy":{"path":"BASE/drive/old"},"size_bytes":3072,"adopted":false,"next":"copy","file_count":3,"refusals":[],"mount_point":"/mnt/home","free_bytes":5368709120,"not_kept":[]},`+
		`"warnings":[],"error":null}`+"\n")
	decoded(t, out)
}

func TestBack_Approved(t *testing.T) {
	a := archived(t, "x\x1b[2J\u202e")
	a.volume = roomy
	source := a.base + "/home/x\x1b[2J\u202e"
	a.must(os.RemoveAll(source))
	copies := everything(t, a.base+"/drive")
	out, err := a.approved()
	a.must(err)
	equal(t, out, `Copying BASE/drive/x\x1b[2J\u202e, 3.0 KiB
  to BASE/home/x\x1b[2J\u202e
  Copied and checked 3.0 KiB in 0s
Copied back 3 files with 3.0 KiB:
  From: BASE/drive/x\x1b[2J\u202e
  To: BASE/home/x\x1b[2J\u202e

The archived copy stays where it is. A new plan can offer this folder again. To
keep it here, add it to [protect] in the config.
`)
	if b, err := os.ReadFile(source + "/sub/b"); err != nil || len(b) != 1<<10 || a.newest().State != moves.Returned {
		t.Errorf("%d bytes, %v, state %v", len(b), err, a.newest().State)
	}
	if !maps.Equal(copies, everything(t, a.base+"/drive")) {
		t.Error("the archive changed")
	}
}

func TestBack_FinishAndCleanUp(t *testing.T) {
	a := archived(t, "old")
	a.volume = roomy
	a.must(os.RemoveAll(a.base + "/home/old"))
	id := a.newest().ID
	at := a.base + "/home/.diskmap-staging/" + id
	var st unix.Stat_t
	a.must(unix.Lstat(a.base+"/home", &st))
	job := transfer.Job{ID: id, Source: a.base + "/drive/old", Kind: plan.Folder, Root: a.base + "/home", Dev: uint64(st.Dev), Ino: st.Ino, Target: a.base + "/home/old"}
	_, err := transfer.Copy(t.Context(), job)
	a.must(err, transfer.Publish(job))
	a.returns(false)

	out, err := a.back()
	a.must(err)
	says(t, out, "\nAn earlier copy back was interrupted, unless it is still running. Files of it\nare at the original place already. ", "\n  To: BASE/home/old\n\nApproval code: CODE\n"+
		"This check changed nothing. To finish it, run:\n  diskmap back ID --approve CODE\n")
	out, err = a.back("--json")
	a.must(err)
	has(t, out, `"status":"ok"`, `"next":"finish"`)
	if strings.Contains(out, "approv") {
		t.Errorf("printed\n%s", out)
	}
	out, err = a.approved()
	a.must(err)
	equal(t, out, "Finished the copy back that was interrupted:\n  From: BASE/drive/old\n  To: BASE/home/old\n\n"+
		"The archived copy stays where it is. A new plan can offer this folder again. To\nkeep it here, add it to [protect] in the config.\n")

	a.must(os.MkdirAll(at, 0o700))
	out, err = a.back()
	a.must(err)
	says(t, out, "\nThis was already copied back. Only its staging folder is left, and a run removes\nthat:\n  BASE/home/.diskmap-staging/ID\n\nApproval code: CODE\n"+
		"This check changed nothing. To remove it, run:\n  diskmap back ID --approve CODE\n")
	out, err = a.approved()
	a.must(err)
	equal(t, out, "Removed what was left of the staging folder. The files were copied back before.\n")
	if _, err := os.Lstat(a.base + "/home/.diskmap-staging"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("staging folder: %v", err)
	}
}

func TestBack_NotApproved(t *testing.T) {
	a := archived(t, "old")
	a.volume = roomy
	a.must(os.RemoveAll(a.base + "/home/old"))
	id := a.newest().ID
	before := everything(t, a.base)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{id, "--approve", ""}, "the code doesn't approve copying this back as it is now. To check it again, run: diskmap back " + id},
		{[]string{"--approve", "000000000000", id}, "the code doesn't approve copying this back as it is now. To check it again, run: diskmap back " + id},
		{[]string{id, "--approve", "x", "--json"}, "--json is only for the check, not for --approve. Nothing was copied"},
		{[]string{"--json", id, "--approve", "x"}, "--json is only for the check, not for --approve. Nothing was copied"},
		{[]string{id, "--approve", "--json"}, "--json is only for the check, not for --approve. Nothing was copied"},
		{[]string{id, "--approve"}, "flag needs an argument: -approve"},
		{[]string{id, "--approve", "x", "more"}, "usage: " + usageBack},
	} {
		if _, err := a.moveBack(tc.args...); err == nil || err.Error() != tc.want {
			t.Errorf("%q: err = %v", tc.args, err)
		}
	}
	if !maps.Equal(before, everything(t, a.base)) {
		t.Error("something changed")
	}

	out, err := a.moveBack(id)
	a.must(err)
	a.write("home/old/mine", "x")
	_, code, _ := strings.Cut(strings.TrimSpace(out), " --approve ")
	out, err = a.moveBack(id, "--approve", code)
	if err == nil || err.Error() != "this move can't be copied back now" {
		t.Errorf("err = %v", err)
	}
	equal(t, out, `This can't be copied back now:
  "BASE/home/old" is there already, and diskmap never merges folders or replaces anything.
    Rename or move what is there, and check again.

This run copied nothing back.
`)
}

func TestBack_SingleFiles(t *testing.T) {
	a := archived(t, "photos/*")
	a.volume = roomy
	a.must(os.Remove(a.base+"/home/photos/a"), os.Remove(a.base+"/home/photos/.DS_Store"))
	out, err := a.back()
	if err != nil {
		t.Error(err)
	}
	for _, want := range []string{"~/photos (only the files directly in it)\n", "  To copy: 2 files with 2.0 KiB\n", backLimits} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is not in\n%s", want, out)
		}
	}
}

func TestBack_FinderFileThere(t *testing.T) {
	a := archived(t, "photos/*")
	a.volume = roomy
	a.must(os.Remove(a.base + "/home/photos/a"))
	out, err := a.back()
	if want := "Warning: \"BASE/home/photos/.DS_Store\" is there already, so the archived one would not be copied back.\n" +
		"  Finder makes and changes that file as it likes.\n\nNothing is in the way of copying this back."; err != nil || !strings.Contains(out, want) {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
	if out, err := a.back("--json"); err != nil || !strings.Contains(out, `"status":"ok"`) || !strings.Contains(out, `"warnings":[{"code":"finder-file-stays","message":"`) {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
}

func TestBack_Refused(t *testing.T) {
	a := archived(t, "x\x1b[2J\u202e")
	a.volume = func(root string) (mount.Volume, error) {
		if root == a.base+"/drive" {
			return missing(root)
		}
		return roomy(root)
	}
	out, err := a.back()
	if err == nil || err.Error() != "this move can't be copied back now" {
		t.Errorf("err = %v", err)
	}
	equal(t, out, `
     3.0 KiB  ~/x\x1b[2J\u202e
              to BASE/drive/x\x1b[2J\u202e
              move ID, verified

This can't be copied back now:
  The archived copy can't be checked, because its drive isn't there or isn't known to be the recorded one: file does not exist.
    Connect the recorded drive and check again.
  "BASE/home/x\x1b[2J\u202e" is there already, and diskmap never merges folders or replaces anything.
    diskmap hasn't removed the originals of this move, and at least some are
    still there as they were copied. To copy back anyway, rename what is there
    first.

This check changed nothing.
`)
	out, err = a.back("--json")
	if err == nil {
		t.Error("no error")
	}
	has(t, out, `{"schema":1,"command":"back","status":"problems","data":{"id":"ID","state":"verified",`, `"refusals":[{"code":"drive-unavailable","message":"The archived copy can't be checked, `,
		`Connect the recorded drive and check again."},{"code":"original-place-taken","message":"`, `"warnings":[],"error":null}`)
	decoded(t, out)
}

func TestBack_NothingFoundAboutTheOriginalPlace(t *testing.T) {
	a := archived(t, "old")
	a.volume = roomy
	a.must(os.RemoveAll(a.base + "/home"))
	out, err := a.back("--json")
	if err == nil {
		t.Error("no error")
	}
	has(t, out, `"refusals":[{"code":"parent-missing",`, `"mount_point":null,"free_bytes":null`)
}

func TestBack_RecordWarning(t *testing.T) {
	a := archived(t, "old")
	a.volume = roomy
	a.must(os.RemoveAll(a.base+"/home/old"), os.Remove(a.base+"/conf/moves.db"))
	if out, err := a.back(); err != nil || !strings.HasPrefix(out, "Warning: Only BASE/data/moves.db could be read") {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
	if out, err := a.back("--json"); err != nil || !strings.Contains(out, `"warnings":[{"code":"record-problem",`) {
		t.Errorf("err = %v, printed\n%s", err, out)
	}
}

// In the program itself, no drive is mounted at the made-up one.
func TestBack_ExitCodes(t *testing.T) {
	a := archived(t, "old")
	id := a.newest().ID
	if out, stderr, code := diskmap(t, "back", id); code != 1 || stderr != "diskmap: this move can't be copied back now\n" || !strings.Contains(out, "This can't be copied back now:\n") {
		t.Errorf("exit code %d, stderr %q, printed\n%s", code, stderr, out)
	}
	for _, tc := range []struct{ args, code, message string }{
		{"--json OTHER", "failed", `the record has no move "OTHER". To list the moves with their IDs, run: diskmap moves`},
		{"--json", "usage", "usage: " + usageBack},
		{"--json a b", "usage", "usage: " + usageBack},
		{"--wrong --json", "usage", "flag provided but not defined: -wrong"},
	} {
		want := `{"schema":1,"command":"back","status":"error","data":null,"warnings":[],"error":{"code":"` + tc.code + `","message":` + strconv.Quote(tc.message) + "}}\n"
		out, stderr, code := diskmap(t, append([]string{"back"}, strings.Fields(tc.args)...)...)
		if out != want || code != 1 || !strings.HasSuffix(stderr, "diskmap: "+tc.message+"\n") {
			t.Errorf("%s: exit code %d, stderr %q, printed\n%swant\n%s", tc.args, code, stderr, out, want)
		}
	}
}
