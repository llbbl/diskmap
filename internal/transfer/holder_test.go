package transfer

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/plan"
)

// killed runs do until a step comes, and stops it there.
func killed(t *testing.T, step string, do func() error) {
	t.Helper()
	hook = func(s, _ string) {
		if s == step {
			panic("killed")
		}
	}
	defer func() {
		hook = func(string, string) {}
		if recover() == nil {
			t.Fatalf("step %q never came", step)
		}
	}()
	must(t, do())
}

// limitedCopy returns a job with a staged copy that Publish worked on until step.
func limitedCopy(t *testing.T, step string) Job {
	t.Helper()
	j := limitedJob(t)
	_, err := Copy(t.Context(), j)
	must(t, err)
	if step != "" {
		killed(t, step, func() error { return Publish(j) })
	}
	return j
}

// leavesFolder discards the staged copy and checks what Discard says about a folder that it leaves at the target.
func (j Job) leavesFolder(t *testing.T, want error) {
	t.Helper()
	var left []error
	j.Left = func(reason error) { left = append(left, reason) }
	j.discarded(t)
	switch {
	case want == nil && len(left) > 0:
		t.Errorf("Discard left %v", left)
	case want != nil && (len(left) != 1 || !errors.Is(left[0], want) || !strings.Contains(left[0].Error(), j.Target)):
		t.Errorf("Discard left %v, want %v", left, want)
	}
}

func (j Job) inspected(t *testing.T, want Place) {
	t.Helper()
	before := snapshot(t, j.Root, true)
	where, err := Inspect(j)
	must(t, err)
	for _, path := range []string{".", "a", "dir", "dir/b", "link", "z"} {
		if where[path] != want {
			t.Errorf("%q is at %d, want %d", path, where[path], want)
		}
	}
	equal(t, "destination after Inspect", before, snapshot(t, j.Root, true))
}

func TestHolder_SameResult(t *testing.T) {
	var want map[string]string
	for _, limited := range []bool{false, true} {
		j := limitedJob(t)
		if !limited {
			j.Limits = Limits{}
			replace(t, &rename, strictRename)
		}
		must(t, os.Chmod(j.Source, 0o555))
		before := snapshot(t, j.Source, true)
		_, err := Copy(t.Context(), j)
		must(t, err, Publish(j), Publish(j))
		j.inspected(t, Published)
		j.leavesFolder(t, nil)
		got := snapshot(t, j.Target, false)
		equal(t, "original", before, snapshot(t, j.Source, true))
		equal(t, "target and original", snapshot(t, j.Source, false), got)
		if limited {
			equal(t, "target with and without limits", want, got)
		}
		want = got
	}
}

func TestHolder_Order(t *testing.T) {
	j := limitedCopy(t, "")
	log := j.trace(t)
	replace(t, &renameOver, func(from int, name string, to int, newName string) error {
		hook("rename over", newName)
		return unix.Renameat(from, name, to, newName)
	})
	inOrder(t, "Publish", log(Publish(j)),
		"flush .", "flush archive", "publish source", "holding source", "drive @/marker", "held source", "rename over source", "published source",
		"flush archive/old/source", "flush @", "drive archive/old")
	inOrder(t, "second Publish", log(Publish(j)),
		"flush .", "flush archive", "flush archive/old/source", "flush @", "drive archive/old")
}

// Publish is stopped at each step and right before and after each rename and flush. Then it is either repeated
// or the copy is discarded.
func TestHolder_KilledAtEveryStep(t *testing.T) {
	j := limitedJob(t)
	must(t, write(j.Root+"/other", "stays"))
	original, plain := snapshot(t, j.Source, true), snapshot(t, j.Source, false)
	step, last, unknown, held := 0, 0, 0, 0
	tick := func() {
		if step++; step == last {
			panic("killed")
		}
	}
	replace(t, &hook, func(string, string) { tick() })
	replace(t, &flushOne, func(*os.File, bool) error { tick(); return nil })
	replace(t, &renameOver, func(from int, name string, to int, newName string) error {
		tick()
		err := unix.Renameat(from, name, to, newName)
		tick()
		return err
	})
	for i, stopped := 1, true; stopped; i++ {
		for _, again := range []bool{true, false} {
			last = 0
			must(t, os.RemoveAll(j.Target))
			_, err := Copy(t.Context(), j)
			must(t, err)
			step, last = 0, i
			func() {
				defer func() { stopped = recover() != nil }()
				must(t, Publish(j))
			}()
			last = 0
			staged := exists(j.entry() + "/data")
			j.inspected(t, map[bool]Place{true: Staged, false: Published}[staged])
			marked, err := os.ReadFile(j.entry() + "/marker")
			must(t, err)

			if staged && exists(j.Target) && !strings.Contains(string(marked), "\nholder ") {
				unknown++
				root := snapshot(t, j.Root, true)
				if err := Publish(j); !errors.Is(err, errUnknownFolder) {
					t.Errorf("step %d: Publish: %v", i, err)
				}
				equal(t, "destination", root, snapshot(t, j.Root, true))
				if !again {
					folder := snapshot(t, j.Target, true)
					j.leavesFolder(t, errUnknownFolder)
					equal(t, "folder at the target", folder, snapshot(t, j.Target, true))
					continue
				}
				must(t, os.Remove(j.Target))
			} else if staged && exists(j.Target) {
				held++
			}
			if again {
				must(t, Publish(j))
				staged = false
			}
			j.leavesFolder(t, nil)
			if !staged {
				equal(t, "target", plain, snapshot(t, j.Target, false))
			} else if exists(j.Target) {
				t.Errorf("step %d: Discard left the empty folder", i)
			}
		}
	}
	if unknown < 2 || held < 4 {
		t.Errorf("stopped %d times before and %d times after the folder was in the marker", unknown, held)
	}
	equal(t, "original", original, snapshot(t, j.Source, true))
	if !exists(j.Root + "/other") {
		t.Error("something else in the root is gone")
	}
}

func noBirth(int, string, *unix.Stat_t) (unix.Timespec, uint32, error) {
	return unix.Timespec{}, 0, nil
}

// reborn gives the holder in the marker another birth time, as if its number was used again for the folder at the target.
func reborn(j Job, born func(int64) int64) error {
	text, err := os.ReadFile(j.entry() + "/marker")
	if err != nil {
		return err
	}
	start := strings.LastIndex(string(text), "holder ")
	var id identity
	if _, err := fmt.Sscanf(string(text[start:]), "holder %d %d\n", &id.ino, &id.born); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Lstat(j.Target, &st); err != nil {
		return err
	} else if st.Ino != id.ino || id.born <= 0 {
		return fmt.Errorf("the marker has %+v for number %d", id, st.Ino)
	}
	id.born = born(id.born)
	return os.WriteFile(j.entry()+"/marker", append(text[:start], holderLine(id)...), 0o600)
}

// Someone changes the target between two runs.
func TestHolder_ChangedBetweenRuns(t *testing.T) {
	put := func(name, content string) func(Job) error {
		return func(j Job) error { return write(j.Target+"/"+name, content) }
	}
	swap := func(with func(string) error) func(Job) error {
		return func(j Job) error { return errors.Join(os.Rename(j.Target, j.Root+"/away"), with(j.Target)) }
	}
	folder := func(path string) error { return os.Mkdir(path, 0o755) }
	for name, c := range map[string]struct {
		step   string
		change func(Job) error
		want   error // from Publish, or nil if it succeeds
		left   error // from Discard
	}{
		"nothing":                       {"held", func(Job) error { return nil }, nil, nil},
		"holder removed":                {"held", func(j Job) error { return os.Remove(j.Target) }, nil, nil},
		"file with content":             {"held", put("new", "mine"), errFolderInUse, errFolderInUse},
		"empty file":                    {"held", put("new", ""), errFolderInUse, errFolderInUse},
		"._ file":                       {"held", put("._new", double), errFolderInUse, errFolderInUse},
		"Finder file":                   {"held", put(".DS_Store", "x"), errFolderInUse, errFolderInUse},
		"other empty folder":            {"held", swap(folder), errUnknownFolder, errUnknownFolder},
		"same number, other birth time": {"held", func(j Job) error { return reborn(j, func(at int64) int64 { return at - 1 }) }, errUnknownFolder, errUnknownFolder},
		"same number, no birth time":    {"held", func(j Job) error { return reborn(j, func(int64) int64 { return 0 }) }, errUnknownFolder, errUnknownFolder},
		"other full folder":             {"held", swap(func(path string) error { return errors.Join(folder(path), write(path+"/a", "mine")) }), fs.ErrExist, nil},
		"file for the folder":           {"held", swap(func(path string) error { return write(path, "mine") }), fs.ErrExist, nil},
		"link to the folder":            {"held", swap(func(path string) error { return os.Symlink("../../away", path) }), fs.ErrExist, nil},
		"unknown folder":                {"holding", func(Job) error { return nil }, errUnknownFolder, errUnknownFolder},
		"unknown folder, full by then":  {"holding", put("new", "mine"), fs.ErrExist, nil},
		"unknown folder, removed":       {"holding", func(j Job) error { return os.Remove(j.Target) }, nil, nil},
		"empty folder before the first": {"publish", func(j Job) error { return folder(j.Target) }, errUnknownFolder, errUnknownFolder},
	} {
		t.Run(name, func(t *testing.T) {
			j := limitedCopy(t, c.step)
			plain := snapshot(t, j.Source, false)
			must(t, c.change(j))
			root := snapshot(t, j.Root, true)
			j.inspected(t, Staged)
			err := Publish(j)
			if !errors.Is(err, c.want) {
				t.Fatalf("Publish: %v, want %v", err, c.want)
			}
			if c.want == nil {
				equal(t, "target", plain, snapshot(t, j.Target, false))
				j.discarded(t)
				must(t, os.RemoveAll(j.Target), os.RemoveAll(filepath.Dir(j.Target)))
				_, err := Copy(t.Context(), j)
				must(t, err)
				killed(t, c.step, func() error { return Publish(j) })
				must(t, c.change(j))
				j.leavesFolder(t, nil)
				if exists(j.Target) {
					t.Error("Discard left the empty folder")
				}
				return
			}
			equal(t, "destination after Publish", root, snapshot(t, j.Root, true))
			theirs := snapshot(t, filepath.Dir(j.Target), true)
			j.leavesFolder(t, c.left)
			equal(t, "folder of the target", theirs, snapshot(t, filepath.Dir(j.Target), true))
		})
	}
}

// Without a birth time, the number alone must not do, neither for a new holder nor for an earlier one.
func TestHolder_BirthTimeUnknown(t *testing.T) {
	for name, c := range map[string]struct {
		step string
		want error
	}{"new": {"", errNoBirth}, "earlier": {"held", errUnknownFolder}} {
		t.Run(name, func(t *testing.T) {
			j := limitedCopy(t, c.step)
			replace(t, &birth, noBirth)
			replace(t, &renameOver, func(int, string, int, string) error {
				t.Error("it tried to rename")
				return unix.EIO
			})
			if err := Publish(j); !errors.Is(err, c.want) {
				t.Errorf("Publish: %v, want %v", err, c.want)
			}
			if empty, ours, err := AtTarget(j); !empty || ours || err != nil {
				t.Errorf("empty %v, ours %v, %v", empty, ours, err)
			}
			replace(t, &renameOver, unix.Renameat)
			j.leavesFolder(t, errUnknownFolder)
			if !exists(j.Target) {
				t.Error("the folder at the target is gone")
			}
		})
	}
}

func TestHolder_AtTarget(t *testing.T) {
	for name, c := range map[string]struct {
		step        string
		change      func(Job) error
		empty, ours bool
		fails       bool
	}{
		"nothing":                   {"publish", func(Job) error { return nil }, false, false, false},
		"holder":                    {"held", func(Job) error { return nil }, true, true, false},
		"unknown":                   {"holding", func(Job) error { return nil }, true, false, false},
		"same number":               {"held", func(j Job) error { return reborn(j, func(at int64) int64 { return at + 1 }) }, true, false, false},
		"in use":                    {"held", func(j Job) error { return write(j.Target+"/new", "mine") }, false, false, false},
		"way is a link":             {"publish", linkWay, false, false, false},
		"way of a holder is a link": {"held", linkWay, false, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			j := limitedCopy(t, c.step)
			must(t, c.change(j))
			before := snapshot(t, j.Root, true)
			empty, ours, err := AtTarget(j)
			if empty != c.empty || ours != c.ours || (err != nil) != c.fails {
				t.Errorf("empty %v, ours %v, %v", empty, ours, err)
			}
			equal(t, "destination", before, snapshot(t, j.Root, true))
		})
	}
}

func linkWay(j Job) error {
	return errors.Join(os.Rename(j.Root+"/archive", j.Root+"/away"), os.Symlink("away", j.Root+"/archive"))
}

// Someone changes the target while Publish works.
func TestHolder_ChangedMeanwhile(t *testing.T) {
	for name, c := range map[string]struct {
		step   string // or "" for right before the rename
		change func(Job) error
	}{
		"filled before the marker": {"holding", func(j Job) error { return write(j.Target+"/new", "") }},
		"link before the marker": {"holding", func(j Job) error {
			return errors.Join(os.Rename(j.Target, j.Root+"/away"), os.Symlink("../../away", j.Target))
		}},
		"marker replaced": {"holding", func(j Job) error {
			return errors.Join(os.Rename(j.entry()+"/marker", j.Root+"/away"), write(j.entry()+"/marker", "mine"))
		}},
		"marker longer": {"holding", func(j Job) error {
			f, err := os.OpenFile(j.entry()+"/marker", os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			_, err = f.WriteString("mine")
			return errors.Join(err, f.Close())
		}},
		"file with content": {"held", func(j Job) error { return write(j.Target+"/new", "mine") }},
		"empty file":        {"held", func(j Job) error { return write(j.Target+"/new", "") }},
		"._ file":           {"held", func(j Job) error { return write(j.Target+"/._new", double) }},
		"other folder": {"held", func(j Job) error {
			return errors.Join(os.Rename(j.Target, j.Root+"/away"), os.Mkdir(j.Target, 0o755))
		}},
		"copy replaced": {"held", func(j Job) error {
			return errors.Join(os.Rename(j.entry()+"/data", j.Root+"/away"), os.Mkdir(j.entry()+"/data", 0o755))
		}},
		"way moved":                       {"held", func(j Job) error { return os.Rename(j.Root+"/archive", j.Root+"/away") }},
		"file right before the rename":    {"", func(j Job) error { return write(j.Target+"/new", "") }},
		"._ file right before the rename": {"", func(j Job) error { return write(j.Target+"/._new", double) }},
	} {
		t.Run(name, func(t *testing.T) {
			j := limitedCopy(t, "")
			var after map[string]string
			change := func() {
				must(t, c.change(j))
				after = snapshot(t, j.Root, true)
			}
			replace(t, &renameOver, func(from int, name string, to int, newName string) error {
				if c.step != "" {
					t.Error("it tried to rename")
				} else {
					change()
				}
				return unix.Renameat(from, name, to, newName)
			})
			if c.step != "" {
				onStep(t, c.step, "", change)
			}
			if err := Publish(j); err == nil {
				t.Error("Publish returned nil")
			}
			equal(t, "destination", after, snapshot(t, j.Root, true))
		})
	}
}

// Discard asks before it removes the folder, and looks at it again afterwards.
func TestHolder_DiscardAsksFirst(t *testing.T) {
	for name, c := range map[string]struct {
		change func(Job) error
		left   error
	}{
		"filled": {func(j Job) error { return write(j.Target+"/._new", double) }, errFolderInUse},
		"swapped": {func(j Job) error {
			return errors.Join(os.Rename(j.Target, j.Root+"/away"), os.Mkdir(j.Target, 0o755))
		}, errUnknownFolder},
	} {
		t.Run(name, func(t *testing.T) {
			j := limitedCopy(t, "held")
			root := snapshot(t, j.Root, true)
			refuse := errors.New("refused")
			j.Discarding = func() error { return refuse }
			j.Left = func(reason error) { t.Errorf("left before it was asked: %v", reason) }
			if err := Discard(j); !errors.Is(err, refuse) {
				t.Errorf("err = %v", err)
			}
			equal(t, "destination", root, snapshot(t, j.Root, true))

			var theirs map[string]string
			j.Discarding = func() error {
				if theirs == nil {
					must(t, c.change(j))
					theirs = snapshot(t, j.Target, true)
				}
				return nil
			}
			j.leavesFolder(t, c.left)
			equal(t, "folder at the target", theirs, snapshot(t, j.Target, true))
		})
	}
}

func TestHolder_DiscardKilled(t *testing.T) {
	for _, step := range []string{"dropped", "removed"} {
		j := limitedCopy(t, "held")
		killed(t, step, func() error { return Discard(j) })
		if exists(j.Target) || !exists(j.entry()+"/marker") {
			t.Errorf("%s: the empty folder must go first, and the marker last", step)
		}
		j.leavesFolder(t, nil)
	}
}

// A holder behind something else on the way would be forgotten with the marker.
func TestHolder_WayUnknown(t *testing.T) {
	for step, refuses := range map[string]bool{"held": true, "publish": false} {
		t.Run(step, func(t *testing.T) {
			j := limitedCopy(t, step)
			must(t, os.Rename(j.Root+"/archive", j.Root+"/away"), os.Symlink("away", j.Root+"/archive"))
			root := snapshot(t, j.Root, true)
			if err := Publish(j); err == nil {
				t.Error("Publish returned nil")
			}
			if !refuses {
				j.discarded(t)
				return
			}
			j.Discarding = func() error { t.Error("Discard asked although it can't go on"); return nil }
			if err := Discard(j); err == nil {
				t.Error("Discard returned nil")
			}
			equal(t, "destination", root, snapshot(t, j.Root, true))
			j.Discarding = nil
			must(t, os.Remove(j.Root+"/archive"), os.Rename(j.Root+"/away", j.Root+"/archive"))
			j.leavesFolder(t, nil)
			if exists(j.Target) {
				t.Error("Discard left the empty folder")
			}
		})
	}
}

// A part of a line must not count, nor spoil the line of the next try.
func TestHolder_LineCutOff(t *testing.T) {
	j := limitedCopy(t, "held")
	text, err := os.ReadFile(j.entry() + "/marker")
	must(t, err)
	start := strings.LastIndex(string(text), "holder ")
	if start < 0 || torn(string(text)) {
		t.Fatalf("the marker is\n%s", text)
	}
	for length := start; length < len(text); length++ {
		must(t, os.MkdirAll(j.Target, 0o700), os.Truncate(j.entry()+"/marker", int64(length)))
		j.inspected(t, Staged)
		if err := Publish(j); !errors.Is(err, errUnknownFolder) {
			t.Fatalf("%d bytes: %v", length-start, err)
		}
		must(t, os.Remove(j.Target))
		killed(t, "held", func() error { return Publish(j) })
		now, err := os.ReadFile(j.entry() + "/marker")
		must(t, err)
		if rest, ok := strings.CutPrefix(string(now), string(text[:start])); !ok || strings.Count(rest, "\n") != 1 || !strings.HasPrefix(rest, "holder ") {
			t.Fatalf("%d bytes: the marker ends with %q", length-start, rest)
		}
		text = now
	}
	must(t, Publish(j))
	j.leavesFolder(t, nil)

	j = limitedCopy(t, "")
	text, err = os.ReadFile(j.entry() + "/marker")
	must(t, err)
	for _, line := range []string{"holder\n", "holder 1\n", "holder 1 2 3\n", "holder a 2\n", "holder  1 2\n"} {
		must(t, os.WriteFile(j.entry()+"/marker", append(text[:len(text):len(text)], line...), 0o600))
		if err := Discard(j); err == nil || !strings.Contains(err.Error(), "the marker is damaged at") {
			t.Errorf("%q: %v", line, err)
		}
	}
}

// A share can lose the connection after the rename.
func TestHolder_RenameReportsError(t *testing.T) {
	for _, happened := range []bool{true, false} {
		j := limitedCopy(t, "")
		plain := snapshot(t, j.Source, false)
		replace(t, &renameOver, func(from int, name string, to int, newName string) error {
			if happened {
				must(t, unix.Renameat(from, name, to, newName))
			}
			return unix.EIO
		})
		if err := Publish(j); !errors.Is(err, unix.EIO) {
			t.Errorf("err = %v", err)
		}
		j.inspected(t, map[bool]Place{true: Published, false: Staged}[happened])
		replace(t, &renameOver, unix.Renameat)
		must(t, Publish(j))
		equal(t, "target", plain, snapshot(t, j.Target, false))
		j.leavesFolder(t, nil)
		equal(t, "target", plain, snapshot(t, j.Target, false))
	}
}

// If the copy has left the staging folder, only its own identity counts at the target.
func TestHolder_OtherFolderAfterPublish(t *testing.T) {
	j := limitedCopy(t, "published")
	must(t, os.Rename(j.Target, j.Root+"/away"), os.Mkdir(j.Target, 0o755))
	target := snapshot(t, j.Target, true)
	if err := Publish(j); err == nil || !strings.Contains(err.Error(), "the folder at the target is not the copy") {
		t.Errorf("err = %v", err)
	}
	j.inspected(t, Nowhere)
	j.leavesFolder(t, nil)
	equal(t, "target", target, snapshot(t, j.Target, true))
}

func TestHolder_NotWithoutLimits(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	_, err := Copy(t.Context(), j)
	must(t, err, os.MkdirAll(j.Target, 0o755))
	if err := Publish(j); !errors.Is(err, fs.ErrExist) {
		t.Errorf("err = %v", err)
	}
	j.leavesFolder(t, nil)
	if !exists(j.Target) {
		t.Error("the folder at the target is gone")
	}
}

// A folder that can't be opened is still known by its identity.
func TestHolder_NotReadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open every folder")
	}
	for name, c := range map[string]struct {
		step string
		mode os.FileMode
		swap bool
	}{
		"no line":                {"publish", 0, true},
		"no line, only listable": {"publish", 0o400, true},
		"other than in the line": {"held", 0, true},
		"the holder itself":      {"held", 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			j := limitedCopy(t, c.step)
			if c.swap {
				if exists(j.Target) {
					must(t, os.Rename(j.Target, j.Root+"/away"))
				}
				must(t, os.Mkdir(j.Target, 0o700))
			}
			must(t, os.Chmod(j.Target, c.mode))
			var before, after unix.Stat_t
			must(t, unix.Lstat(j.Target, &before))
			want := fs.ErrExist
			if !c.swap {
				want = fs.ErrPermission
			}
			if err := Publish(j); !errors.Is(err, want) {
				t.Errorf("Publish: %v, want %v", err, want)
			}
			if c.swap {
				j.leavesFolder(t, nil)
			} else if err := Discard(j); !errors.Is(err, fs.ErrPermission) || !exists(j.entry()+"/data") {
				t.Errorf("Discard: %v", err)
			}
			must(t, unix.Lstat(j.Target, &after))
			if before != after {
				t.Errorf("the folder at the target was %+v and is %+v", before, after)
			}
		})
	}
}

// If the user moves the first holder away, the next one gets its own line, and only that one counts.
func TestHolder_LastLineWins(t *testing.T) {
	for _, publish := range []bool{true, false} {
		j := limitedCopy(t, "held")
		plain := snapshot(t, j.Source, false)
		must(t, os.Rename(j.Target, j.Root+"/first"))
		killed(t, "held", func() error { return Publish(j) })
		text, err := os.ReadFile(j.entry() + "/marker")
		must(t, err)
		if n := strings.Count(string(text), "\nholder "); n != 2 {
			t.Fatalf("the marker has %d lines for a holder", n)
		}
		must(t, os.Rename(j.Target, j.Root+"/second"), os.Rename(j.Root+"/first", j.Target))
		if err := Publish(j); !errors.Is(err, errUnknownFolder) {
			t.Errorf("Publish with the first holder: %v", err)
		}
		must(t, os.Rename(j.Target, j.Root+"/first"), os.Rename(j.Root+"/second", j.Target))
		if publish {
			must(t, Publish(j))
			equal(t, "target", plain, snapshot(t, j.Target, false))
		}
		j.leavesFolder(t, nil)
		if exists(j.Target) != publish || !exists(j.Root+"/first") {
			t.Errorf("publish %v: the target or the first holder is wrong", publish)
		}
	}
}

// The line in the marker counts even if the destination can do more by now.
func TestHolder_LineWithoutLimits(t *testing.T) {
	for _, used := range []bool{false, true} {
		j := limitedCopy(t, "held")
		j.Limits = Limits{}
		replace(t, &rename, strictRename)
		var want error
		if used {
			must(t, write(j.Target+"/.DS_Store", "x"))
			want = errFolderInUse
		}
		j.leavesFolder(t, want)
		if exists(j.Target) != used {
			t.Errorf("used %v: the folder at the target is wrong", used)
		}
	}
}

func TestHolder_NamesWhatIsInIt(t *testing.T) {
	j := limitedCopy(t, "held")
	must(t, write(j.Target+"/.DS_Store", "x"))
	if err := Publish(j); err == nil || !strings.HasSuffix(err.Error(), `it has ".DS_Store"`) {
		t.Errorf("err = %v", err)
	}
}

// The line may or may not be on the disk then.
func TestHolder_MarkerFlushFails(t *testing.T) {
	for name, line := range map[string]bool{"line kept": true, "line lost": false} {
		t.Run(name, func(t *testing.T) {
			j := limitedCopy(t, "")
			before, err := os.ReadFile(j.entry() + "/marker")
			must(t, err)
			real := flushOne
			replace(t, &flushOne, func(f *os.File, drive bool) error {
				if f.Name() == marker {
					return unix.EIO
				}
				return real(f, drive)
			})
			replace(t, &renameOver, func(int, string, int, string) error {
				t.Error("it renamed although the marker wasn't flushed")
				return unix.EIO
			})
			if err := Publish(j); !errors.Is(err, unix.EIO) || !strings.Contains(err.Error(), "write to the marker") {
				t.Errorf("err = %v", err)
			}
			replace(t, &flushOne, real)
			replace(t, &renameOver, unix.Renameat)
			var want error
			if !line {
				must(t, os.Truncate(j.entry()+"/marker", int64(len(before))))
				want = errUnknownFolder
			}
			j.leavesFolder(t, want)
			if exists(j.Target) == line {
				t.Error("the folder at the target is wrong")
			}
		})
	}
}
