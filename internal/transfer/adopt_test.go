package transfer

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// there returns a job whose source is at its target already, and what Copy recorded for that. Both sides seem to be on
// different local drives.
func there(t *testing.T, kind plan.Kind) (Job, []moves.File) {
	t.Helper()
	j := newJob(t, kind)
	replace(t, &sameVolume, func(uint64, uint64) bool { return false })
	replace(t, &lookup, func(string) (mount.Volume, error) { return mount.Volume{Free: 1 << 50, Local: true}, nil })
	j.small(t)
	if kind == plan.Files {
		must(t, os.Remove(j.Source+"/dir/hard"))
		j.age(t)
	}
	files, err := Copy(t.Context(), j)
	must(t, err, Publish(j), Discard(j), os.RemoveAll(j.Root+"/"+stagingName))
	return j, files
}

// adopts runs Adopt and makes sure that it changed nothing on either side.
func (j Job) adopts(ctx context.Context, t *testing.T) ([]moves.File, error) {
	t.Helper()
	source, root := snapshot(t, j.Source, true), snapshot(t, j.Root, true)
	files, err := Adopt(ctx, j)
	equal(t, "original", source, snapshot(t, j.Source, true))
	equal(t, "destination", root, snapshot(t, j.Root, true))
	return files, err
}

func TestAdopt_ReturnsWhatCopyDoes(t *testing.T) {
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		t.Run(string(kind), func(t *testing.T) {
			j, want := there(t, kind)
			var read, reread int
			j.Progress = func(back bool, n int) {
				if back {
					reread += n
				} else {
					read += n
				}
			}
			files, err := j.adopts(t.Context(), t)
			must(t, err)
			if !reflect.DeepEqual(files, want) {
				t.Errorf("files\n%+v, want\n%+v", files, want)
			}
			size := len("first" + "last")
			if kind == plan.Folder {
				size += len("second")
			}
			if read != size || reread != size {
				t.Errorf("read %d and %d bytes, want %d", read, reread, size)
			}
		})
	}
}

func TestAdopt_NotesLoss(t *testing.T) {
	j, _ := there(t, plan.Folder)
	must(t, os.Chmod(j.Target+"/z", 0o600))
	files, err := j.adopts(t.Context(), t)
	must(t, err)
	if got := entry(t, files, "z").Lost; got != "permissions" {
		t.Errorf("lost %q", got)
	}
}

func TestAdopt_ReadOnlyFolders(t *testing.T) {
	j, _ := there(t, plan.Folder)
	for _, side := range []string{j.Source, j.Target} {
		must(t, os.Chmod(side+"/dir", 0o500), os.Chmod(side, 0o500), tick())
	}
	_, err := j.adopts(t.Context(), t)
	must(t, err)
}

// swap gives a file other contents of the same size, with the same time.
func swap(path string) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	b[len(b)-1] ^= 1
	return errors.Join(os.WriteFile(path, b, 0o644), retime(path, st.Mtim.Nano()))
}

// keeping does something in a folder and then gives it its time back.
func keeping(dir string, do func() error) error {
	var st unix.Stat_t
	return errors.Join(unix.Lstat(dir, &st), do(), retime(dir, st.Mtim.Nano()))
}

func TestAdopt_Refuses(t *testing.T) {
	const old = 1_400_000_000_987_654_321
	for name, tc := range map[string]struct {
		change func(j Job) error
		want   string
	}{
		"one byte":         {func(j Job) error { return swap(j.Target + "/z") }, `"z" has another content`},
		"one byte below":   {func(j Job) error { return swap(j.Target + "/dir/b") }, `"dir/b" has another content`},
		"size":             {func(j Job) error { return errors.Join(write(j.Target+"/z", "longer"), retime(j.Target+"/z", old)) }, `"z" has another size`},
		"time":             {func(j Job) error { return retime(j.Target+"/z", old+3_000_000_000) }, `"z" has another modification time`},
		"time of a folder": {func(j Job) error { return retime(j.Target+"/dir", old+3_000_000_000) }, `"dir" has another modification time`},
		"time of the top":  {func(j Job) error { return retime(j.Target, old+3_000_000_000) }, `"." has another modification time`},
		"time of a link":   {func(j Job) error { return retime(j.Target+"/link", old+3_000_000_000) }, `"link" has another modification time`},
		"missing":          {func(j Job) error { return keeping(j.Target, func() error { return os.Remove(j.Target + "/z") }) }, `"z" is missing`},
		"missing below": {func(j Job) error {
			return keeping(j.Target+"/dir", func() error { return os.Remove(j.Target + "/dir/b") })
		}, `"dir/b" is missing`},
		"extra": {func(j Job) error { return keeping(j.Target, func() error { return write(j.Target+"/x", "") }) }, `"x" is there, but the original doesn't have it`},
		"extra below": {func(j Job) error {
			return keeping(j.Target+"/dir", func() error { return os.Mkdir(j.Target+"/dir/x", 0o755) })
		}, `"dir/x" is there, but`},
		"extra Finder file": {func(j Job) error { return keeping(j.Target, func() error { return write(j.Target+"/.DS_Store", "x") }) }, `".DS_Store" is there, but`},
		"link elsewhere": {func(j Job) error {
			return keeping(j.Target, func() error {
				return errors.Join(os.Remove(j.Target+"/link"), os.Symlink("z", j.Target+"/link"), retime(j.Target+"/link", old))
			})
		}, `"link" has another link target`},
		"link for a file": {func(j Job) error {
			return keeping(j.Target, func() error {
				return errors.Join(os.Rename(j.Target+"/z", j.Root+"/z"), os.Symlink(j.Root+"/z", j.Target+"/z"))
			})
		}, `"z" has another kind`},
		"link for a folder": {func(j Job) error {
			return keeping(j.Target, func() error {
				return errors.Join(os.Rename(j.Target+"/dir", j.Root+"/dir"), os.Symlink(j.Root+"/dir", j.Target+"/dir"))
			})
		}, `"dir" has another kind`},
		"link for the target": {func(j Job) error {
			return errors.Join(os.Rename(j.Target, j.Root+"/moved"), os.Symlink(j.Root+"/moved", j.Target))
		}, "the way to "},
		"link on the way": {func(j Job) error {
			return errors.Join(os.Rename(j.Root+"/archive", j.Root+"/moved"), os.Symlink("moved", j.Root+"/archive"))
		}, "the way to "},
		"no hard link": {func(j Job) error {
			return keeping(j.Target+"/dir", func() error {
				return errors.Join(os.Remove(j.Target+"/dir/hard"), write(j.Target+"/dir/hard", "first"), retime(j.Target+"/dir/hard", old))
			})
		}, `"dir/hard" is no longer a hard link`},
		"another name outside": {func(j Job) error { return os.Link(j.Target+"/z", j.Root+"/z") }, `"z" has another hard link outside`},
		"tag":                  {func(j Job) error { return unix.Lsetxattr(j.Target+"/z", attr, []byte("other"), 0) }, `"z" has another extended attribute`},
		"no tag":               {func(j Job) error { return unix.Lremovexattr(j.Target+"/z", attr) }, `"z" has another extended attribute`},
		"another case": {func(j Job) error {
			return keeping(j.Target, func() error { return os.Rename(j.Target+"/z", j.Target+"/Z") })
		}, `"z" has a name there that differs in case or Unicode form`},
		"another case below": {func(j Job) error {
			return keeping(j.Target+"/dir", func() error { return os.Rename(j.Target+"/dir/b", j.Target+"/dir/B") })
		}, `"dir/b" has a name there that differs`},
		"another Unicode form": {func(j Job) error {
			return errors.Join(keeping(j.Source, func() error { return errors.Join(write(j.Source+"/\u00e9", "x"), retime(j.Source+"/\u00e9", old)) }), tick(),
				keeping(j.Target, func() error { return errors.Join(write(j.Target+"/e\u0301", "x"), retime(j.Target+"/e\u0301", old)) }))
		}, `"é" has a name there that differs`},
		"gone": {func(j Job) error { return os.RemoveAll(j.Target) }, "no such file"},
		"empty source": {func(j Job) error {
			return errors.Join(os.RemoveAll(j.Source), os.RemoveAll(j.Target), os.Mkdir(j.Source, 0o755), os.Mkdir(j.Target, 0o755))
		}, "it has no files"},
		"another root": {func(j Job) error { return errors.Join(os.Rename(j.Root, j.Root+"2"), os.Mkdir(j.Root, 0o755)) }, "is not the folder it was before"},
	} {
		t.Run(name, func(t *testing.T) {
			j, _ := there(t, plan.Folder)
			must(t, tc.change(j))
			files, err := j.adopts(t.Context(), t)
			if err == nil || files != nil || !strings.Contains(err.Error(), tc.want) || !strings.HasPrefix(err.Error(), `compare "`+j.Source+`" with what is at "`+j.Target) {
				t.Errorf("%d files, err = %v, want %s", len(files), err, tc.want)
			}
		})
	}
}

func TestAdopt_SingleFiles(t *testing.T) {
	j, want := there(t, plan.Files)
	must(t, write(j.Target+"/other", "x"), os.Mkdir(j.Target+"/dir2", 0o755), os.Symlink("a", j.Target+"/link2"))
	files, err := j.adopts(t.Context(), t)
	if err != nil || !reflect.DeepEqual(files, want) {
		t.Errorf("%+v, %v, want %+v", files, err, want)
	}
	must(t, swap(j.Target+"/a"))
	if _, err := j.adopts(t.Context(), t); err == nil || !strings.Contains(err.Error(), `"a" has another content`) {
		t.Errorf("err = %v", err)
	}
	must(t, os.Remove(j.Target+"/a"))
	if _, err := j.adopts(t.Context(), t); err == nil || !strings.Contains(err.Error(), `"a" is missing`) {
		t.Errorf("err = %v", err)
	}
}

func TestAdopt_ChangesMeanwhile(t *testing.T) {
	type changes map[string]struct {
		step, path string
		change     func(j Job) error
	}
	for name, tc := range (changes{
		"original read":           {"read", "z", func(j Job) error { return write(j.Source+"/z", "lasT") }},
		"original grows":          {"read", "z", func(j Job) error { return write(j.Source+"/z", "last and more") }},
		"original after its read": {"read", "z", func(j Job) error { return swap(j.Source + "/a") }},
		"original at the end":     {"checked", "", func(j Job) error { return swap(j.Source + "/dir/b") }},
		"original added":          {"checked", "", func(j Job) error { return write(j.Source+"/dir/x", "") }},
		"copy read":               {"reread", "z", func(j Job) error { return write(j.Target+"/z", "lasT") }},
		"copy before its read":    {"listed", "", func(j Job) error { return swap(j.Target + "/a") }},
		"copy after its read":     {"reread", "z", func(j Job) error { return swap(j.Target + "/a") }},
		"copy at the end":         {"checked", "", func(j Job) error { return swap(j.Target + "/dir/b") }},
		"copy gone":               {"checked", "", func(j Job) error { return os.Remove(j.Target + "/dir/b") }},
		"copy added":              {"checked", "", func(j Job) error { return write(j.Target+"/dir/x", "") }},
		"copy replaced": {"listed", "", func(j Job) error {
			return keeping(j.Target, func() error {
				return errors.Join(os.Remove(j.Target+"/z"), write(j.Target+"/z", "last"), unix.Lsetxattr(j.Target+"/z", attr, []byte("tag"), 0), retime(j.Target+"/z", 1_400_000_000_987_654_321))
			})
		}},
		"target moved": {"checked", "", func(j Job) error {
			return errors.Join(os.Rename(j.Target, j.Root+"/moved"), os.Mkdir(j.Target, 0o755))
		}},
		"root moved": {"checked", "", func(j Job) error { return errors.Join(os.Rename(j.Root, j.Root+"2"), os.Mkdir(j.Root, 0o755)) }},
	}) {
		t.Run(name, func(t *testing.T) {
			j, _ := there(t, plan.Folder)
			onStep(t, tc.step, tc.path, func() { must(t, tc.change(j)) })
			files, err := Adopt(t.Context(), j)
			if err == nil || files != nil {
				t.Errorf("%d files, %v", len(files), err)
			}
		})
	}
}

func TestAdopt_CancelledAtEveryStep(t *testing.T) {
	for at := 0; ; at++ {
		j, _ := there(t, plan.Folder)
		ctx, cancel := context.WithCancel(t.Context())
		steps := 0
		hook = func(string, string) {
			if steps == at {
				cancel()
			}
			steps++
		}
		files, err := j.adopts(ctx, t)
		hook = func(string, string) {}
		cancel()
		if steps <= at { // it ended before this step
			must(t, err)
			if at < 5 {
				t.Errorf("only %d steps", at)
			}
			return
		}
		if !errors.Is(err, context.Canceled) || files != nil {
			t.Errorf("step %d: %d files, %v", at, len(files), err)
		}
	}
}

func TestAdopt_SameVolume(t *testing.T) {
	j, _ := there(t, plan.Folder)
	sameVolume = func(a, b uint64) bool { return a == b } // as it is without a test
	if _, err := j.adopts(t.Context(), t); err == nil || !strings.Contains(err.Error(), "both are on the same volume") {
		t.Errorf("err = %v", err)
	}
}

func TestAdopt_InTheCloud(t *testing.T) {
	j, _ := there(t, plan.Folder)
	z := status(t, j.Target+"/z").Ino
	replace(t, &placeholder, func(st *unix.Stat_t) bool { return st.Ino == z })
	if _, err := j.adopts(t.Context(), t); err == nil || !strings.Contains(err.Error(), `"z": it is in the cloud`) {
		t.Errorf("err = %v", err)
	}
}

// A share can lead back to the originals, so on two devices.
func TestCounterpart_TheOriginalItself(t *testing.T) {
	const at = 1_700_000_000_123_456_789
	for name, tc := range map[string]struct {
		ino                    uint64
		original, there, mtime int64 // the first two are change times
		same                   bool
	}{
		"same inode":                           {7, at, at, at, true},
		"same inode, rounded time":             {7, at, at - at%1_000_000_000, at, true},
		"same inode by chance":                 {7, at, at + int64(time.Minute), at, false},
		"other inode":                          {8, at, at, at - int64(time.Hour), true},
		"other inode, rounded time":            {8, at, at - at%100, at - int64(time.Hour), true},
		"a copy made right after":              {8, at, at + int64(time.Millisecond), at - int64(time.Hour), false},
		"change time is the modification time": {8, at, at, at, false},
	} {
		t.Run(name, func(t *testing.T) {
			st := func(ino uint64, ctime int64) unix.Stat_t {
				return unix.Stat_t{Mode: unix.S_IFREG, Ino: ino, Mtim: unix.NsecToTimespec(tc.mtime), Ctim: unix.NsecToTimespec(ctime)}
			}
			err := counterpart(&node{path: "a", st: st(7, tc.original)}, &node{path: "a", st: st(tc.ino, tc.there)}, shares{})
			if tc.same != (err != nil) || err != nil && err.Error() != `"a" is the original itself` {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestCounterpart_OnAShare(t *testing.T) {
	const at, hour = 1_700_000_000_123_456_789, int64(time.Hour)
	nas, home := shares{target: "/mnt/nas"}, shares{source: "/mnt/home"}
	for name, tc := range map[string]struct {
		from                   shares
		ino                    uint64
		original, there, mtime int64 // the first two are change times
		refused                bool
	}{
		"change time given as modification time":             {nas, 8, at, at - hour, at - hour, true},
		"change time given as modification time, same inode": {nas, 7, at, at - hour, at - hour, true},
		"no change time":                        {nas, 8, at, 0, at - hour, true},
		"rounded to seconds":                    {nas, 8, at, at - at%1_000_000_000, at - hour, true},
		"never touched since it was written":    {nas, 8, at, at, at, true},
		"a copy by hand":                        {nas, 8, at, at + hour, at - hour, false},
		"a copy by hand, never touched":         {nas, 8, at, at + hour, at, false},
		"a copy made right after":               {nas, 8, at, at + 1_999_999_999, at - hour, true},
		"the original is on a share":            {home, 8, at, at + hour, at - hour, false},
		"the original has a made-up time there": {home, 8, at, at + hour, at, true},
		"both on a share, a made-up time":       {shares{"/mnt/home", "/mnt/nas"}, 8, at, at + hour, at, true},
		"local drives":                          {shares{}, 8, at, at, at, false},
	} {
		t.Run(name, func(t *testing.T) {
			st := func(ino uint64, ctime int64) unix.Stat_t {
				return unix.Stat_t{Mode: unix.S_IFREG, Ino: ino, Mtim: unix.NsecToTimespec(tc.mtime), Ctim: unix.NsecToTimespec(ctime)}
			}
			err := counterpart(&node{path: "a", st: st(7, tc.original)}, &node{path: "a", st: st(tc.ino, tc.there)}, tc.from)
			if tc.refused != (err != nil) {
				t.Errorf("err = %v", err)
			}
		})
	}
}

func TestAdopt_OnAShare(t *testing.T) {
	const could = `could be the original itself: /mnt/nas is a share, and diskmap can't rule out that it leads back to the originals`
	for name, tc := range map[string]struct {
		share func(j Job) string // the side that is one, by its path
		fails error
		want  string
	}{
		"destination": {func(j Job) string { return j.Root }, nil, could},
		"source":      {func(j Job) string { return j.Source }, nil, could},
		"unknown":     {func(j Job) string { return j.Root }, unix.EIO, "input/output error"},
	} {
		t.Run(name, func(t *testing.T) {
			j, _ := there(t, plan.Folder) // with change times that are less than 2 seconds apart
			replace(t, &lookup, func(path string) (mount.Volume, error) {
				if path == tc.share(j) {
					return mount.Volume{MountPoint: "/mnt/nas"}, tc.fails
				}
				return mount.Volume{Local: true}, nil
			})
			if files, err := j.adopts(t.Context(), t); err == nil || files != nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%d files, %v", len(files), err)
			}
		})
	}
}

// The top folder isn't listed itself, so its name is checked on the way.
func TestAdopt_TopInAnotherCase(t *testing.T) {
	j, _ := there(t, plan.Folder)
	must(t, os.Rename(j.Target, j.Root+"/archive/old/SOURCE"))
	want := `"archive/old/source" has a name there that differs`
	if !exists(j.Target) { // case matters here
		want = "no such file"
	}
	if _, err := j.adopts(t.Context(), t); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v", err)
	}
}

func TestAdopt_ReadsWhatIsOnTheDrive(t *testing.T) {
	for kind, want := range map[plan.Kind][]string{
		plan.Folder: {"flush .", "flush archive", "flush archive/old", "listed",
			"flush archive/old/source/a", "forget a", "back a", "flush archive/old/source/dir/b", "forget b", "back dir/b",
			"flush archive/old/source/dir", "flush archive/old/source/z", "forget z", "back z", "drive archive/old/source", "checked"},
		plan.Files: {"flush .", "flush archive", "flush archive/old", "listed",
			"flush archive/old/source/a", "forget a", "back a", "flush archive/old/source/z", "forget z", "back z", "drive archive/old/source", "checked"},
	} {
		t.Run(string(kind), func(t *testing.T) {
			j, _ := there(t, kind)
			log, traced, last := j.trace(t), hook, ""
			hook = func(step, path string) {
				if step == "reread" {
					step = "back"
				}
				if step+path != last { // a file takes several reads
					traced(step, path)
				}
				last = step + path
			}
			real := forget
			replace(t, &forget, func(f *os.File, size int64) error {
				hook("forget", f.Name())
				return real(f, size)
			})
			_, err := Adopt(t.Context(), j)
			inOrder(t, "Adopt", log(err), want...)
		})
	}
}

func TestAdopt_FlushFails(t *testing.T) {
	j, _ := there(t, plan.Folder)
	at := 0
	fails := func() error {
		if at--; at == 0 {
			return unix.EIO
		}
		return nil
	}
	replace(t, &flushOne, func(*os.File, bool) error { return fails() })
	replace(t, &forget, func(*os.File, int64) error { return fails() })
	for i := 1; ; i++ {
		at = i
		files, err := j.adopts(t.Context(), t)
		if at > 0 { // it has fewer
			must(t, err)
			if i != 12 {
				t.Errorf("%d flushes", i-1)
			}
			return
		}
		if !errors.Is(err, unix.EIO) || files != nil {
			t.Errorf("flush %d failing: %d files, %v", i, len(files), err)
		}
	}
}

func TestStore(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "full": strings.Repeat("x", 100_000)} {
		t.Run(name, func(t *testing.T) {
			path := t.TempDir() + "/f"
			must(t, write(path, content))
			f, err := os.Open(path)
			must(t, err, store(f, int64(len(content))), f.Close())
			if got, err := os.ReadFile(path); err != nil || string(got) != content {
				t.Errorf("%d bytes, %v", len(got), err)
			}
		})
	}
}

// What a copy lost at its top folder is recorded like for a copy that diskmap makes.
func TestAdopt_TopFolder(t *testing.T) {
	j, want := there(t, plan.Folder)
	must(t, os.Chmod(j.Target, 0o700), unix.Lsetxattr(j.Source, attr, []byte("tag"), 0), tick(), unix.Lsetxattr(j.Target, attr, []byte("tag"), 0))
	files, err := j.adopts(t.Context(), t)
	must(t, err)
	top, before := entry(t, files, "."), entry(t, want, ".")
	if top.Lost != "permissions" {
		t.Errorf("lost %q", top.Lost)
	}
	if top.Lost, top.Ctime = before.Lost, before.Ctime; *top != *before {
		t.Errorf("%+v, want %+v", top, before)
	}
	must(t, unix.Lsetxattr(j.Target, attr, []byte("other"), 0))
	if _, err := j.adopts(t.Context(), t); err == nil || !strings.Contains(err.Error(), `"." has another extended attribute`) {
		t.Errorf("err = %v", err)
	}
}

// tick waits until a change gets another change time than the one before. Linux only keeps these to a few milliseconds,
// and the same one on both sides looks like one file.
func tick() error {
	time.Sleep(20 * time.Millisecond)
	return nil
}
