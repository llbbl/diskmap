package main

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/index"
)

func pinOutput(t *testing.T, arg string, pin bool) string {
	t.Helper()
	var out strings.Builder
	if err := pinScan([]string{arg}, pin, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// refused checks that neither pin nor unpin accepts arg or changes anything in dir.
func refused(t *testing.T, dir, arg, want string) {
	t.Helper()
	before := tree(t, dir)
	for _, pin := range []bool{true, false} {
		var out strings.Builder
		if err := pinScan([]string{arg}, pin, &out); err == nil || !strings.Contains(err.Error(), want) || out.Len() != 0 {
			t.Errorf("%s, pin %v: err = %v, want %q, printed %q", arg, pin, err, want, out.String())
		}
	}
	if after := tree(t, dir); !maps.Equal(before, after) {
		t.Errorf("%s: before %v\nafter  %v", arg, before, after)
	}
}

func TestPin_MarksAScanUntilUnpin(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	older, latest := indexed(t, data, scanEnd, nil), indexed(t, data, scanEnd+1, nil)
	t.Chdir(t.TempDir())
	name := filepath.Base(older)
	files, unpinned := contents(t, data), historyOf(t, data)

	if out := pinOutput(t, name, true); out != "Pinned "+name+".\n" {
		t.Errorf("printed %q", out)
	}
	pinned := tree(t, data)
	if out := pinOutput(t, older, true); out != name+" is already pinned.\n" {
		t.Errorf("printed %q", out)
	}
	if again := tree(t, data); !maps.Equal(pinned, again) {
		t.Errorf("before %v\nafter  %v", pinned, again)
	}
	if out := historyOf(t, data); !strings.Contains(out, name+"  pinned\n") || strings.Count(out, "pinned") != 1 {
		t.Errorf("printed\n%s", out)
	}
	marked := contents(t, data)
	if empty, ok := marked[older+".pin"]; !ok || empty != "" {
		t.Errorf("marker = %q, %v", empty, ok)
	}
	delete(marked, older+".pin")
	if !maps.Equal(files, marked) {
		t.Error("pinning changed another file")
	}

	// A path that leaves data_dir and comes back is fine, and so is the link to the latest scan.
	if out := pinOutput(t, data+"/../"+filepath.Base(data)+"/"+name, false); out != "Unpinned "+name+".\n" {
		t.Errorf("printed %q", out)
	}
	if out := pinOutput(t, name, false); out != name+" is not pinned.\n" {
		t.Errorf("printed %q", out)
	}
	if now := contents(t, data); !maps.Equal(files, now) {
		t.Error("unpinning left a change")
	}
	if out := historyOf(t, data); out != unpinned {
		t.Errorf("printed\n%swant\n%s", out, unpinned)
	}
	pinOutput(t, "current.db", true)
	if out := historyOf(t, data); !strings.Contains(out, filepath.Base(latest)+"  current, pinned\n") {
		t.Errorf("printed\n%s", out)
	}
}

func TestPin_SurvivesClassify(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	path := indexed(t, data, scanEnd, nil)
	pinOutput(t, path, true)
	r, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(r.Classify(t.Context(), index.Classification{}, nil, nil), r.Close()); err != nil {
		t.Fatal(err)
	}
	if out := historyOf(t, data); !strings.Contains(out, "  current, pinned\n") {
		t.Errorf("printed\n%s", out)
	}
}

func TestPin_OnlyTakesScansInDataDir(t *testing.T) {
	base := t.TempDir()
	data, other, third := filepath.Join(base, "data"), filepath.Join(base, "other"), filepath.Join(base, "third")
	if err := errors.Join(os.Mkdir(data, 0o700), os.Mkdir(other, 0o700), os.Mkdir(third, 0o700)); err != nil {
		t.Fatal(err)
	}
	budgeted(t, data, "")
	inside := indexed(t, data, scanEnd, nil)
	name := filepath.Base(inside)
	outside := indexed(t, other, scanEnd, nil)
	if err := errors.Join(
		os.Link(inside, filepath.Join(third, name)),
		os.Symlink(outside, filepath.Join(data, "index-link.db")),
		os.Mkdir(filepath.Join(data, "index-folder.db"), 0o700),
		os.Mkdir(filepath.Join(data, "deeper"), 0o700),
		os.Link(outside, filepath.Join(data, "deeper", "index-1.db")),
		os.WriteFile(filepath.Join(data, "moves.db"), nil, 0o600),
		os.WriteFile(filepath.Join(data, "index-1.db.partial"), nil, 0o600),
	); err != nil {
		t.Fatal(err)
	}
	t.Chdir(third)
	const no = " is not a scan in data_dir"
	for arg, want := range map[string]string{
		outside: filepath.Base(outside) + no,
		data + "/../other/" + filepath.Base(outside): filepath.Base(outside) + no,
		filepath.Join(third, name):                   "/third/" + name + no,
		name:                                         filepath.Join(third, name) + no, // the working folder comes first
		"index-link.db":                              filepath.Base(outside) + no,
		"index-folder.db":                            "index-folder.db" + no,
		filepath.Join(data, "deeper/index-1.db"):     "index-1.db" + no,
		"moves.db":                                   "moves.db" + no,
		"index-1.db.partial":                         "index-1.db.partial" + no,
		data:                                         "data" + no,
		"index-gone.db":                              "index-gone.db: no such file",
	} {
		refused(t, base, arg, want)
	}
	for _, args := range [][]string{nil, {"a", "b"}} {
		if err := pinScan(args, false, nil); err == nil || err.Error() != "usage: "+usageUnpin {
			t.Errorf("%q: err = %v", args, err)
		}
	}
}

func TestPin_LeavesAStrangeMarker(t *testing.T) {
	for kind, place := range map[string]func(target, path string) error{
		"link":               os.Symlink,
		"broken link":        func(target, path string) error { return os.Symlink(target+"-gone", path) },
		"folder":             func(_, path string) error { return os.Mkdir(path, 0o700) },
		"file with contents": func(_, path string) error { return os.WriteFile(path, []byte("mine"), 0o600) },
	} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			data, target := filepath.Join(base, "data"), filepath.Join(base, "target")
			if err := errors.Join(os.Mkdir(data, 0o700), os.WriteFile(target, []byte("mine"), 0o600)); err != nil {
				t.Fatal(err)
			}
			budgeted(t, data, "")
			path := indexed(t, data, scanEnd, nil)
			if err := place(target, path+".pin"); err != nil {
				t.Fatal(err)
			}
			refused(t, base, path, ".pin is not a file that diskmap made; move it away first")
			// A folder and a broken link have nothing to read.
			if got, err := os.ReadFile(path + ".pin"); err == nil && string(got) != "mine" {
				t.Errorf("the marker has %q now", got)
			}
			out := historyOf(t, data)
			if warning := "\n\nWarning: " + path + ".pin is not a file that diskmap made; move it away first\n"; !strings.HasSuffix(out, "  current, pinned"+warning) {
				t.Errorf("not kept in case of doubt, printed\n%s", out)
			}
		})
	}
}

func TestPin_WithoutDataDir(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "archive")
	budgeted(t, missing, "")
	for _, arg := range []string{"index-1.db", filepath.Join(missing, "index-1.db")} {
		refused(t, base, arg, "data_dir "+missing+" does not exist; drive not mounted?")
	}
}

func TestPin_ReadOnlyDataDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to every folder")
	}
	data := t.TempDir()
	budgeted(t, data, "")
	free, kept := indexed(t, data, scanEnd, nil), indexed(t, data, scanEnd+1, nil)
	pinOutput(t, kept, true)
	if err := os.Chmod(data, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0o700) }) // TempDir has to remove it
	before := tree(t, data)
	for path, want := range map[string]string{free: "not pinned: open ", kept: "not unpinned: remove "} {
		if err := pinScan([]string{path}, path == free, nil); err == nil || !strings.HasPrefix(err.Error(), want) || !strings.HasSuffix(err.Error(), ": permission denied") {
			t.Errorf("err = %v, want %q", err, want)
		}
	}
	if after := tree(t, data); !maps.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
}

func TestPin_EscapesOddNames(t *testing.T) {
	data := t.TempDir()
	budgeted(t, data, "")
	odd := filepath.Join(data, "index-\x1b[2J.db")
	if err := os.Rename(indexed(t, data, scanEnd, nil), odd); err != nil {
		t.Fatal(err)
	}
	if out := pinOutput(t, odd, true); out != `Pinned index-\x1b[2J.db.`+"\n" {
		t.Errorf("printed %q", out)
	}
	if err := os.WriteFile(odd+".pin", []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(t, data, odd, `/index-\x1b[2J.db.pin is not a file that diskmap made`)
}
