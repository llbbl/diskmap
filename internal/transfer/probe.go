package transfer

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/walk"
)

// Limits is what a destination can't do. The zero value is for one that can do everything.
type Limits struct {
	NoExclusiveRename bool // without replacing what has the new name
	NoHardLinks       bool
}

// Probe finds out what the destination of j can do, with empty files and folders in a new folder in the
// staging folder. It returns an error if the destination breaks a rule that keeps a copy from replacing
// something. All of j must be valid except the ID, which it ignores.
func Probe(j Job) (limits Limits, err error) {
	defer func() {
		if err != nil {
			limits, err = Limits{}, fmt.Errorf("test the destination %q: %w", j.Root, err)
		}
	}()
	j.ID = rand.Text() // the move may have none yet
	root, err := j.open()
	if err != nil {
		return limits, err
	}
	defer shut(root)
	if err := unix.Mkdirat(fd(root), stagingName, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return limits, fmt.Errorf("create the staging folder: %w", err)
	}
	staging, err := openFolder(root, stagingName, j.Dev)
	if err != nil {
		return limits, err
	}
	defer shut(staging)

	p := &probe{dev: j.Dev, made: map[identity]bool{}}
	top := "probe-" + j.ID // it stays if the probe is killed
	if err := unix.Mkdirat(fd(staging), top, 0o700); err != nil {
		return limits, leftover(top, fmt.Errorf("create a folder for the test: %w", err))
	}
	if _, err := p.note(staging, top); err != nil {
		return limits, leftover(top, err)
	}
	defer func() {
		if left := p.remove(staging, top); left != nil {
			err = errors.Join(err, leftover(top, fmt.Errorf("clean up after the test: %w", left)))
		}
	}()
	if p.dir, err = openFolder(staging, top, j.Dev); err != nil {
		return limits, err
	}
	defer shut(p.dir)
	// As for a move, the new folder shows how the destination names this user.
	if shared, err := fstat(staging); err != nil {
		return limits, err
	} else if own, err := lstatAt(staging, top); err != nil {
		return limits, err
	} else if own.Uid != shared.Uid {
		return limits, fmt.Errorf("the folder %s at the destination belongs to another user", stagingName)
	}
	return p.run()
}

// leftover names the folder of the probe. A share can make it and still report an error.
func leftover(top string, err error) error {
	return fmt.Errorf("%w. The folder %q may still be in %s on the destination. You can delete it by hand if nothing in it is yours",
		err, top, stagingName)
}

type probe struct {
	dir  *os.File
	dev  uint64
	made map[identity]bool
}

// sample is an empty file, or a folder that is empty or holds one.
type sample struct {
	name  string
	id    identity
	holds *sample
}

func (p *probe) run() (limits Limits, err error) {
	file, err := p.file(p.dir)
	if err != nil {
		return limits, err
	}
	other, err := p.file(p.dir)
	if err != nil {
		return limits, err
	}
	name := rand.Text()
	err = move(p.dir, file.name, p.dir, name)
	if errors.Is(err, unix.ENOTSUP) {
		limits.NoExclusiveRename = true
	} else if err != nil {
		return limits, fmt.Errorf("an exclusive rename of a file: %w", err)
	} else {
		file.name = name
		if err := p.moved(file); err != nil {
			return limits, fmt.Errorf("an exclusive rename of a file: %w", err)
		}
		err := move(p.dir, file.name, p.dir, other.name)
		if err := p.failed("an exclusive rename to a name that is taken", err, file, other); err != nil {
			return limits, err
		}
	}
	link := sample{name: rand.Text(), id: file.id}
	err = walk.Retry(func() error { return linkat(fd(p.dir), file.name, fd(p.dir), link.name, 0) })
	if err != nil || p.moved(link) != nil { // a copy is no link
		limits.NoHardLinks = true
	}
	if limits.NoExclusiveRename {
		return limits, p.plain(file)
	}
	return limits, nil
}

// plain checks all that a rename without the exclusive flag relies on.
func (p *probe) plain(file sample) error {
	full, err := p.full()
	if err != nil {
		return err
	}
	for _, taken := range []sample{file, full} {
		err := walk.Retry(func() error { return unix.Mkdirat(fd(p.dir), taken.name, 0o700) })
		if err := p.failed("creating a folder with a name that is taken", err, taken); err != nil {
			return err
		}
		f, err := openAt(fd(p.dir), taken.name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
		if err == nil {
			shut(f)
		}
		if err := p.failed("creating a file with a name that is taken", err, taken); err != nil {
			return err
		}
	}

	empty, err := p.folder()
	if err != nil {
		return err
	}
	// Publish has the empty folder open during its rename, which a server can refuse.
	held, err := openFolder(p.dir, empty.name, p.dev)
	if err != nil {
		return err
	}
	defer shut(held)
	if id, err := openHolderID(held); err != nil {
		return err
	} else if id.born == 0 {
		return errNoBirth
	}
	if err := vacant(p.dir, empty.name, held); err != nil {
		return fmt.Errorf("looking at an empty folder: %w", err)
	}
	err = p.rename(full.name, empty.name)
	if err == nil {
		full.name = empty.name
		err = p.moved(full)
	}
	if err != nil {
		return fmt.Errorf("renaming a folder over an empty folder: %w", err)
	}

	next, err := p.full()
	if err != nil {
		return err
	}
	err = p.rename(next.name, full.name)
	if err := p.failed("renaming a folder over a folder that is not empty", err, next, full); err != nil {
		return err
	}
	err = p.rename(next.name, file.name)
	if err := p.failed("renaming a folder over a file", err, next, file); err != nil {
		return err
	}

	name := rand.Text()
	if err = p.rename(file.name, name); err == nil {
		file.name = name
		err = p.moved(file)
	}
	if err != nil {
		return fmt.Errorf("renaming a file: %w", err)
	}

	f, err := openAt(fd(p.dir), file.name, unix.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer shut(f)
	if err := flushOne(f, false); err != nil {
		return fmt.Errorf("flushing a file: %w", err)
	}
	if err := errors.Join(flushOne(p.dir, false), flushOne(p.dir, true)); err != nil {
		return fmt.Errorf("flushing a folder: %w", err)
	}
	return nil
}

func (p *probe) rename(name, newName string) error {
	return walk.Retry(func() error { return renameOver(fd(p.dir), name, fd(p.dir), newName) })
}

// failed returns an error unless a call was refused and left the samples as they were. Any other error,
// such as a lost connection, says nothing about the rule. ErrExist includes ENOTEMPTY.
func (p *probe) failed(test string, err error, samples ...sample) error {
	if err == nil {
		return fmt.Errorf("%s must fail, but worked", test)
	}
	if !errors.Is(err, fs.ErrExist) && !errors.Is(err, fs.ErrPermission) && !errors.Is(err, unix.ENOTDIR) && !errors.Is(err, unix.EISDIR) {
		return fmt.Errorf("%s must be refused, but failed in another way: %w", test, err)
	}
	for _, s := range samples {
		if err := p.check(p.dir, s); err != nil {
			return fmt.Errorf("%s failed, but changed something: %w", test, err)
		}
	}
	return nil
}

// moved checks a sample that just got its name. It notes what is there first, because a destination that
// gives it a new identity would otherwise keep it forever.
func (p *probe) moved(s sample) error {
	if _, err := p.note(p.dir, s.name); err != nil {
		return err
	}
	return p.check(p.dir, s)
}

func (p *probe) check(dir *os.File, s sample) error {
	st, err := lstatAt(dir, s.name)
	if err != nil {
		return err
	}
	if id, err := identify(dir, s.name, &st); err != nil {
		return err
	} else if id != s.id {
		return errors.New("the item has another identity now")
	}
	if s.holds == nil {
		return nil
	}
	f, err := openFolder(dir, s.name, p.dev)
	if err != nil {
		return err
	}
	defer shut(f)
	if err := p.check(f, *s.holds); err != nil {
		return fmt.Errorf("the file in the folder: %w", err)
	}
	return nil
}

// note remembers what has the name as made by the probe.
func (p *probe) note(dir *os.File, name string) (sample, error) {
	st, err := lstatAt(dir, name)
	if err != nil {
		return sample{}, err
	}
	id, err := identify(dir, name, &st)
	if err != nil {
		return sample{}, err
	}
	p.made[id] = true
	return sample{name: name, id: id}, nil
}

func (p *probe) file(dir *os.File) (sample, error) {
	name := rand.Text()
	f, err := openAt(fd(dir), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return sample{}, fmt.Errorf("create a file: %w", err)
	}
	defer shut(f)
	return p.note(dir, name)
}

func (p *probe) folder() (sample, error) {
	name := rand.Text()
	if err := unix.Mkdirat(fd(p.dir), name, 0o700); err != nil {
		return sample{}, fmt.Errorf("create a folder: %w", err)
	}
	return p.note(p.dir, name)
}

// full makes a folder with a file in it.
func (p *probe) full() (sample, error) {
	s, err := p.folder()
	if err != nil {
		return s, err
	}
	f, err := openFolder(p.dir, s.name, p.dev)
	if err != nil {
		return s, err
	}
	defer shut(f)
	file, err := p.file(f)
	s.holds = &file
	return s, err
}

// remove deletes an item only if the probe made it and it is still empty, apart from other such items.
func (p *probe) remove(dir *os.File, name string) error {
	st, err := lstatAt(dir, name)
	if err != nil {
		return err
	}
	id, err := identify(dir, name, &st)
	if err != nil {
		return err
	}
	kind := kindOf(&st)
	if !p.made[id] || kind != unix.S_IFDIR && (kind != unix.S_IFREG || st.Size != 0) {
		return fmt.Errorf("%q is not from the test, so it stays", name)
	}
	if kind == unix.S_IFREG {
		return unix.Unlinkat(fd(dir), name, 0)
	}
	f, err := openFolder(dir, name, p.dev)
	if err != nil {
		return err
	}
	defer shut(f)
	if at, err := identityOf(f); err != nil {
		return err
	} else if at != id {
		return fmt.Errorf("%q was replaced", name)
	}
	found, err := names(f)
	if err != nil {
		return err
	}
	for _, inner := range found {
		// macOS removes such a file with its owner. Any other must count, because rmdir would delete it.
		if owner, ok := strings.CutPrefix(inner, "._"); ok && slices.Contains(found, owner) {
			continue
		}
		err = errors.Join(err, p.remove(f, inner))
	}
	if err != nil {
		return err
	}
	if err := leadsTo(dir, name, f); err != nil {
		return err
	}
	return unix.Unlinkat(fd(dir), name, unix.AT_REMOVEDIR)
}
