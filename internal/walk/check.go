// Package walk scans folders into an index. It only lists folders and reads the details of
// what is in them. It never opens a file.
package walk

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// Request says what to scan and where the index goes.
type Request struct {
	Roots         []string     // folders
	Exclude       []string     // files and folders to leave out, with everything below them
	OneFilesystem bool         // don't enter other filesystems mounted below a root
	DataDir       string       // must exist
	Destination   *Destination // set if the only root is a destination

	checked *plan // what Check found, if it made this request
}

// Destination makes a scan one of a destination, which doesn't become current.
type Destination struct {
	Name       string // in the config
	VolumeUUID string // empty if it reports none
	Local      bool   // a drive, not a network share
	// Recheck runs after the walk, and an error fails the scan. It says whether the same volume is
	// still there.
	Recheck func() error
}

type fileID struct{ dev, ino uint64 }

func idOf(st *unix.Stat_t) fileID { return fileID{uint64(st.Dev), st.Ino} }

func isDir(st *unix.Stat_t) bool { return st.Mode&unix.S_IFMT == unix.S_IFDIR }

// plan is a checked request.
type plan struct {
	Request
	roots []folder
	// A folder is excluded by its ID too, because a path can be spelled in several ways, such
	// as in another case.
	excludeIDs   map[fileID]bool
	excludePaths map[string]map[string]bool // names by the path of their folder
	excludeNames map[fileID]map[string]bool // the same names by the ID of their folder
	dataDir      fileID
}

// Check returns the request that Scan would carry out, with every path absolute and its
// symlinks resolved, and each root listed once. It fails if a root can't be scanned, is
// excluded or overlaps another one. Scan refuses the returned request if one of its paths
// leads somewhere else by then.
func Check(req Request) (Request, error) {
	req.checked = nil
	p, err := check(req)
	req = p.Request
	req.checked = &p
	return req, err
}

func check(req Request) (plan, error) {
	p := plan{Request: req, excludeIDs: map[fileID]bool{}, excludePaths: map[string]map[string]bool{},
		excludeNames: map[fileID]map[string]bool{}}
	p.Roots, p.Exclude = nil, nil
	if len(req.Roots) == 0 {
		return p, errors.New("no folder to scan")
	}
	// An empty path would mean the current folder.
	if slices.Contains(req.Roots, "") || slices.Contains(req.Exclude, "") {
		return p, errors.New("a folder to scan or an excluded path is empty")
	}
	for _, exclude := range req.Exclude {
		path, err := resolve(exclude)
		if err == nil {
			path, err = listed(path)
		}
		if err != nil {
			return p, fmt.Errorf("excluded path: %w", err)
		}
		p.Exclude = append(p.Exclude, path)
		for _, path := range spellings(path) {
			dir, name := filepath.Split(path)
			addName(p.excludePaths, filepath.Clean(dir), name)
		}
		var st unix.Stat_t
		if err := lstat(filepath.Dir(path), &st); err == nil {
			addName(p.excludeNames, idOf(&st), filepath.Base(path))
		} else if !gone(err) {
			return p, fmt.Errorf("excluded path %s: %w", path, err)
		}
		if err := lstat(path, &st); err == nil && isDir(&st) {
			p.excludeIDs[idOf(&st)] = true
		} else if err != nil && !gone(err) {
			return p, fmt.Errorf("excluded path %s: %w", path, err)
		}
	}
	for _, root := range req.Roots {
		if err := p.addRoot(root); err != nil {
			return p, err
		}
	}
	p.dataDir = dataDirID(p.DataDir)
	if p.Destination != nil {
		p.excludeIDs[p.dataDir] = true // it can be on the drive, but isn't part of what is stored there
	}
	if old := req.checked; old != nil {
		for what, same := range map[string]bool{
			"a folder to scan": slices.Equal(p.roots, old.roots),
			"an excluded path": slices.Equal(p.Exclude, old.Exclude),
			"data_dir":         p.dataDir == old.dataDir,
		} {
			if !same {
				return p, fmt.Errorf("%s was replaced after the check, so nothing was scanned; check again", what)
			}
		}
		// An excluded folder can have been renamed since then.
		maps.Copy(p.excludeIDs, old.excludeIDs)
	}
	return p, nil
}

func addName[K comparable](names map[K]map[string]bool, dir K, name string) {
	if names[dir] == nil {
		names[dir] = map[string]bool{}
	}
	names[dir][name] = true
}

// dataDirID returns the zero ID if there is no such folder. index.Create reports the error.
func dataDirID(path string) fileID {
	var st unix.Stat_t
	if retry(func() error { return unix.Stat(path, &st) }) != nil {
		return fileID{}
	}
	return idOf(&st)
}

// listed returns the path of an excluded file as its folder lists it, because the walk
// compares names and many filesystems accept a name in another case. Folders keep their
// name: they are excluded by ID.
func listed(path string) (string, error) {
	parent, name := filepath.Split(path)
	if name == "" {
		return path, nil
	}
	var st, dirSt unix.Stat_t
	// The walk doesn't list a placeholder either.
	if lstat(path, &st) != nil || isDir(&st) || lstat(parent, &dirSt) != nil || placeholder(&dirSt) {
		return path, nil
	}
	parent = stored(filepath.Clean(parent))
	path = filepath.Join(parent, name)
	dir, err := openDir(parent)
	if errors.Is(err, fs.ErrPermission) {
		return path, nil // the walk can't list it either
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", parent, err)
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return "", fmt.Errorf("%s: %w", parent, err)
	}
	if slices.Contains(names, name) {
		return path, nil
	}
	names = slices.DeleteFunc(names, func(other string) bool {
		var found unix.Stat_t
		err := retry(func() error { return unix.Fstatat(int(dir.Fd()), other, &found, unix.AT_SYMLINK_NOFOLLOW) })
		return err != nil || idOf(&found) != idOf(&st)
	})
	var now unix.Stat_t
	if len(names) == 0 && (lstat(path, &now) != nil || idOf(&now) != idOf(&st)) {
		return path, nil // it was removed or replaced meanwhile
	}
	if len(names) > 1 { // hard links to the same file
		same := slices.DeleteFunc(slices.Clone(names), func(other string) bool { return !strings.EqualFold(other, name) })
		if len(same) != 1 {
			return "", fmt.Errorf("%s: can't tell which of these names it is, so use one of them: %+q", path, names)
		}
		names = same
	}
	if len(names) == 0 {
		return "", fmt.Errorf("%s: its folder doesn't list it", path)
	}
	return filepath.Join(parent, names[0]), nil
}

func (p *plan) addRoot(root string) error {
	path, err := filepath.Abs(root)
	if err == nil {
		path, err = filepath.EvalSymlinks(path)
	}
	if err != nil {
		return fmt.Errorf("folder to scan: %w", err)
	}
	var st unix.Stat_t
	if err := lstat(path, &st); err != nil {
		return fmt.Errorf("folder to scan: %s: %w", path, err)
	}
	if !isDir(&st) {
		return fmt.Errorf("%s is not a folder", path)
	}
	if placeholder(&st) {
		return fmt.Errorf("%s is in the cloud, and scanning it would download it", path)
	}
	path = stored(path)
	if virtual(path, true) {
		return fmt.Errorf("%s is on a virtual filesystem, which holds no stored data", path)
	}
	above, err := ancestors(path)
	if err != nil {
		return fmt.Errorf("folder to scan: %w", err)
	}
	for id := range above {
		if p.excludeIDs[id] {
			return fmt.Errorf("%s is excluded, or in a folder that is", path)
		}
	}
	added := folder{path: path, root: path, id: idOf(&st)}
	for _, old := range p.roots {
		if old.id == added.id {
			return nil
		}
		below, err := ancestors(old.path)
		if err != nil {
			return fmt.Errorf("folder to scan: %w", err)
		}
		// A one-filesystem scan of the outer folder doesn't reach one on another filesystem.
		if (above[old.id] || below[added.id]) && (!p.OneFilesystem || old.id.dev == added.id.dev) {
			return fmt.Errorf("%s and %s overlap; scan only one of them", old.path, added.path)
		}
	}
	p.roots = append(p.roots, added)
	p.Roots = append(p.Roots, path)
	return nil
}

// ancestors returns the IDs of a folder and of every folder it is in.
func ancestors(path string) (map[fileID]bool, error) {
	ids := map[fileID]bool{}
	for _, path := range spellings(path) {
		for {
			var st unix.Stat_t
			if err := lstat(path, &st); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			ids[idOf(&st)] = true
			if path == "/" {
				break
			}
			path = filepath.Dir(path)
		}
	}
	return ids, nil
}

// spellings returns path and, if the system has one, its other path that isn't a symlink.
func spellings(path string) []string {
	if other := alias(path); other != "" {
		return []string{path, other}
	}
	return []string{path}
}

// resolve makes path absolute and resolves its symlinks. What doesn't exist is kept as it is.
func resolve(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil && gone(err) && path != "/" {
		dir, err := resolve(filepath.Dir(path))
		return filepath.Join(dir, filepath.Base(path)), err
	}
	return target, err
}

// gone reports whether err means that a path leads to nothing.
func gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ENOTDIR)
}

func lstat(path string, st *unix.Stat_t) error {
	return retry(func() error { return unix.Lstat(path, st) })
}

// retry repeats a call that a signal interrupted, as package os does.
func retry(call func() error) error {
	for {
		if err := call(); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

const openFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// openDir opens a folder whose path may be longer than the system accepts in one call.
func openDir(path string) (*os.File, error) {
	at, rest := unix.AT_FDCWD, path
	for {
		part := rest
		rest = ""
		if len(part) >= unix.PathMax {
			cut := strings.LastIndexByte(part[:unix.PathMax-1], '/')
			part, rest = part[:cut], part[cut+1:]
		}
		var fd int
		err := retry(func() (err error) {
			fd, err = unix.Openat(at, part, openFlags, 0)
			return err
		})
		if at != unix.AT_FDCWD {
			_ = unix.Close(at)
		}
		if err != nil {
			return nil, err
		}
		if rest == "" {
			return os.NewFile(uintptr(fd), path), nil
		}
		at = fd
	}
}
