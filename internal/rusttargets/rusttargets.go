// Package rusttargets moves Cargo target folders to another drive and leaves a symlink behind.
package rusttargets

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/plan"
)

type project struct {
	dir string
	// plain is the readable destination; hashed adds a path hash for when plain is taken.
	plain, hashed string
	collides      bool
}

type runner struct {
	dest    config.Destination
	exclude []string
	protect []string
	logs    [2]string
	out     io.Writer
	// root is the drive found when the run started, so a drive that vanishes is noticed
	// even if its empty mount point stays behind.
	root    inode
	mounted func(root string) (bool, error)
	free    func(path string) (int64, error)
	below   func(path string) ([]mount.Point, error)
	// rename puts a finished copy in its place. It never replaces anything.
	rename func(from, to string) error
	// step is called after each stage of a move, so tests can interfere or die there.
	step func(name string)
}

// Run lists the target folders under paths, or moves them if apply is set. With
// no paths it searches the home folder.
func Run(cfg *config.Config, paths []string, apply bool, out io.Writer) error {
	r, err := newRunner(cfg, out)
	if err != nil {
		return err
	}
	return r.run(paths, apply)
}

func newRunner(cfg *config.Config, out io.Writer) (*runner, error) {
	dest, err := cfg.RustTargets()
	if err != nil {
		return nil, err
	}
	if cfg.DataDir == "" {
		return nil, fmt.Errorf("config: data_dir is not set")
	}
	rename := index.RenameNew
	if runtime.GOOS == "darwin" {
		rename = index.PlaceNew // for a file system without that call, such as some network shares
	}
	return &runner{
		dest:    dest,
		exclude: cfg.Scan.Exclude,
		protect: cfg.Protect.Paths,
		logs: [2]string{
			filepath.Join(cfg.DataDir, "moves.jsonl"),
			filepath.Join(filepath.Dir(cfg.Path), "moves.jsonl"),
		},
		out:     out,
		mounted: usable,
		free:    freeSpace,
		below:   mount.Below,
		rename:  rename,
		step:    func(string) {},
	}, nil
}

func (r *runner) run(paths []string, apply bool) error {
	// Pinned before the mount check, so what was checked is what is pinned.
	if err := r.pinRoot(); err != nil {
		return err
	}
	ok, err := r.mounted(r.dest.Root)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("destination %s is not mounted", r.dest.Root)
	}
	// Both before prepare, which creates missing folders.
	if path, err := r.protected(r.dest.RustTargets, false); err != nil {
		return err
	} else if path != "" {
		return fmt.Errorf("rust_targets %s is in %s, which the config protects", r.dest.RustTargets, path)
	}
	if err := r.checkContained(r.dest.RustTargets); err != nil {
		return err
	}
	if apply {
		lock, err := r.prepare()
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
	}
	projects, err := r.discover(paths)
	if err != nil {
		return err
	}
	var count int
	var total int64
	for _, p := range projects {
		size, err := r.handle(p, apply)
		if err != nil {
			return fmt.Errorf("%s: %w", p.dir, err)
		}
		if size >= 0 {
			count++
			total += size
		}
	}
	if apply {
		r.printf("Moved %d target folders, %s.\n", count, human(total))
	} else {
		r.printf("%d target folders to move, %s. Dry run: nothing was changed; add --apply to move them.\n", count, human(total))
	}
	return nil
}

func (r *runner) printf(format string, args ...any) { _, _ = fmt.Fprintf(r.out, format, args...) }

func (r *runner) pinRoot() error {
	info, err := os.Stat(r.dest.Root)
	if os.IsNotExist(err) {
		return fmt.Errorf("destination %s is not mounted", r.dest.Root)
	}
	if err != nil {
		return err
	}
	r.root = inodeOf(info)
	return nil
}

// handle moves or previews one project and returns the size moved, or -1 if there is nothing to move.
func (r *runner) handle(p project, apply bool) (int64, error) {
	// Inspected again because moving the projects before this one can take a long time.
	st, link, err := r.inspect(p.dir)
	if err != nil {
		return -1, err
	}
	target, old := paths(p.dir)
	switch st {
	case stateNone:
		return -1, nil
	case stateLinked:
		if isDir(link) {
			r.printf("linked  %s -> %s\n", target, link)
		} else {
			r.printf("warning %s links to %s, which is missing\n", target, link)
		}
		return -1, nil
	case stateForeign:
		r.printf("warning %s links to %s, outside %s; left alone\n", target, link, r.dest.RustTargets)
		return -1, nil
	case stateConflict:
		if apply {
			return -1, conflictError(p.dir)
		}
		r.printf("warning %v\n", conflictError(p.dir))
		return -1, nil
	}

	src, dest, verb, ours := target, link, "move   ", false
	if st != stateCleanup {
		if dest, ours, err = r.chooseDest(p); err != nil {
			return -1, err
		}
	}
	// The original was checked when the project was found.
	for _, path := range []string{dest, r.stagingEntry(dest)} {
		if kept, err := r.protected(path, true); err != nil {
			return -1, err
		} else if kept != "" {
			r.printf("skipped %s: the config protects %s, and a move would change %s\n", target, kept, path)
			return -1, nil
		}
	}
	if st == stateCleanup {
		src, verb = old, "finish "
	} else {
		if st == stateRenamed {
			src, verb = old, "resume "
		} else if exists(dest) {
			why := "already exists and the move log doesn't explain it"
			if ours {
				why = "is this project's earlier copy, left behind when its link was removed (cargo clean does that); " +
					"if no other project links to it, delete it and run again"
			}
			r.printf("skipped %s: %s %s\n", target, dest, why)
			return -1, nil
		}
	}

	_, sum, err := scan(src)
	refused := refusal("")
	blocked := errors.As(err, &refused)
	if err == nil {
		if _, err = ownerOf(target, src); err == nil {
			err = r.checkMounts(src, r.stagingEntry(dest), dest)
		}
		blocked = err != nil
	}
	if err != nil {
		if apply {
			return -1, err
		}
		if blocked {
			r.printf("warning %s can't be moved: %v\n", src, err)
			return -1, nil
		}
		r.printf("warning %s: size unknown: %v\n", src, err)
		return 0, nil
	}
	if kept, err := r.linked(src, r.stagingEntry(dest)); err != nil {
		return -1, err
	} else if kept != "" {
		r.printf("skipped %s: a file in %s, which the config protects, is a hard link to one in it or in its unfinished copy\n", target, kept)
		return -1, nil
	}
	r.printf("%s %10s  %s -> %s\n", verb, human(sum.allocated), src, dest)
	if !apply {
		return sum.allocated, nil
	}
	start := time.Now()
	if st == stateCleanup {
		err = r.finish(p.dir, dest, nil)
	} else {
		err = r.move(p.dir, dest, sum, st == stateRenamed)
	}
	if err != nil {
		return -1, err
	}
	r.printf("done    %10s  %s in %s\n", human(sum.allocated), target, time.Since(start).Round(time.Second))
	return sum.allocated, nil
}

// chooseDest picks a project's destination and reports whether the move log says
// the project was moved there before.
func (r *runner) chooseDest(p project) (dest string, ours bool, err error) {
	target, _ := paths(p.dir)
	owner, err := r.loggedSource(p.plain)
	if err != nil {
		return "", false, err
	}
	if owner == target {
		return p.plain, true, nil
	}
	// The hashed name belongs to this path alone, so anything there is from an earlier
	// run that saw a name collision this run doesn't.
	if owner == "" && !p.collides && !exists(p.hashed) && !exists(r.stagingEntry(p.hashed)) {
		return p.plain, false, nil
	}
	owner, err = r.loggedSource(p.hashed)
	return p.hashed, owner == target, err
}

// discover finds every project with something to move, resume or report.
func (r *runner) discover(roots []string) ([]project, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if home, err = mount.Canonical(home); err != nil {
		return nil, err
	}
	explicit := len(roots) > 0
	if !explicit {
		roots = []string{home}
	}
	// Compared as files, not strings: the same folder can be spelled with other letter case or
	// through /System/Volumes/Data.
	kept := []struct {
		why   string
		paths []string
		found []fs.FileInfo
		holds map[inode]bool // projects whose target is or holds one of the paths
	}{
		{why: "protected", paths: r.protect},
		{why: "excluded", paths: append([]string{r.dest.RustTargets}, r.exclude...)},
	}
	for i := range kept {
		k := &kept[i]
		for _, path := range k.paths {
			info, err := os.Stat(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("check %s folder: %w", k.why, err)
			}
			k.found = append(k.found, info)
		}
		if k.holds, err = excludedTargets(k.paths); err != nil {
			return nil, err
		}
	}
	// whyKept is empty if info may be searched.
	whyKept := func(info fs.FileInfo) string {
		for _, k := range kept {
			if slices.ContainsFunc(k.found, func(f fs.FileInfo) bool { return os.SameFile(f, info) }) {
				return k.why
			}
		}
		return ""
	}

	var projects []project
	seen := map[inode]bool{}
	add := func(dir string) error {
		st, _, err := r.inspect(dir)
		if err != nil {
			r.printf("warning %s: %v\n", dir, err)
			return nil
		}
		info, err := os.Lstat(dir)
		if err != nil {
			return err
		}
		if st != stateNone && !seen[inodeOf(info)] {
			seen[inodeOf(info)] = true
			for _, k := range kept {
				if k.holds[inodeOf(info)] {
					target, _ := paths(dir)
					r.printf("skipped %s: it is %s or holds something that is\n", target, k.why)
					return nil
				}
			}
			projects = append(projects, project{dir: dir})
		}
		return nil
	}

	for _, root := range roots {
		// Not EvalSymlinks, which keeps the letter case it was given: that would change names, hashes and log lines.
		root, err := mount.Canonical(root)
		if err != nil {
			return nil, err
		}
		skip := ""
		for dir := root; ; dir = filepath.Dir(dir) {
			info, err := os.Stat(dir)
			if err != nil {
				return nil, err
			}
			skip = cmp.Or(skip, whyKept(info))
			if dir == filepath.Dir(dir) {
				break
			}
		}
		if skip != "" {
			r.printf("skipped %s: %s\n", root, skip)
			continue
		}
		// Naming a project means that project only, not others nested inside it.
		if explicit && exists(filepath.Join(root, "Cargo.toml")) {
			if err := add(root); err != nil {
				return nil, err
			}
			continue
		}
		err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if path == root {
					return err
				}
				r.printf("warning not searched: %v\n", err)
				return nil
			}
			if !d.IsDir() {
				if d.Name() == "Cargo.toml" {
					return add(filepath.Dir(path))
				}
				return nil
			}
			switch d.Name() {
			case "target", "target" + oldSuffix, "node_modules", ".git":
				return filepath.SkipDir
			}
			info, err := d.Info()
			if err != nil {
				r.printf("warning not searched: %v\n", err)
				return filepath.SkipDir
			}
			if why := whyKept(info); why != "" {
				if why == "protected" {
					r.printf("skipped %s: protected\n", path)
				}
				return filepath.SkipDir
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	// macOS volumes usually ignore letter case, so names that differ only in case collide too.
	names := map[string]int{}
	for i := range projects {
		p := &projects[i]
		p.plain = filepath.Join(r.dest.RustTargets, projectName(p.dir, home))
		p.hashed = fmt.Sprintf("%s-%x", p.plain, sha256.Sum256([]byte(p.dir)))[:len(p.plain)+9]
		if strings.EqualFold(filepath.Base(p.plain), stagingName) {
			p.plain = p.hashed
		}
		names[strings.ToLower(p.plain)]++
	}
	for i := range projects {
		projects[i].collides = names[strings.ToLower(projects[i].plain)] > 1
	}
	return projects, nil
}

// excludedTargets returns the project folders whose target is, or contains, one of the
// excluded paths. It finds them from the folder above target, so an interrupted move,
// where target itself is missing or a symlink, is recognised too.
func excludedTargets(excluded []string) (map[inode]bool, error) {
	found := map[inode]bool{}
	for _, path := range excluded {
		// A link to target leads nowhere while a move is interrupted, and a path can go through target and out of it.
		way, resolved, err := plan.Way(path)
		if err != nil {
			return nil, fmt.Errorf("check excluded folder: %w", err)
		}
		for _, p := range append(way, path, resolved) {
			for ; p != filepath.Dir(p); p = filepath.Dir(p) {
				// Any letter case, because the filesystem usually ignores it.
				if name := filepath.Base(p); !strings.EqualFold(name, "target") && !strings.EqualFold(name, "target"+oldSuffix) {
					continue
				}
				info, err := os.Stat(filepath.Dir(p))
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					return nil, fmt.Errorf("check excluded folder: %w", err)
				}
				found[inodeOf(info)] = true
			}
		}
	}
	return found, nil
}

func (r *runner) protected(path string, holds bool) (string, error) {
	return plan.Covers(r.protect, path, holds)
}

// linked returns a protected path that has another name of a file in one of the folders. A move would
// make them two different files.
func (r *runner) linked(folders ...string) (kept string, err error) {
	if len(r.protect) == 0 {
		return "", nil
	}
	elsewhere := map[inode]int{} // how many names of a file were not found yet
	for _, folder := range folders {
		if err := eachFile(folder, func(info fs.FileInfo) error {
			id := inodeOf(info)
			if _, seen := elsewhere[id]; !seen {
				elsewhere[id] = int(stat(info).Nlink)
			}
			if elsewhere[id]--; elsewhere[id] == 0 {
				delete(elsewhere, id)
			}
			return nil
		}); err != nil {
			return "", err
		}
	}
	if len(elsewhere) == 0 {
		return "", nil
	}
	for _, path := range r.protect {
		at, err := plan.Resolve(path)
		if err == nil {
			err = eachFile(at, func(info fs.FileInfo) error {
				if _, found := elsewhere[inodeOf(info)]; found {
					kept = path
					return fs.SkipAll
				}
				return nil
			})
		}
		if err != nil {
			return "", fmt.Errorf("check protected folder: %w", err)
		}
		if kept != "" {
			break
		}
	}
	return kept, nil
}

// eachFile visits everything but folders at or below root, which can be missing.
func eachFile(root string, visit func(fs.FileInfo) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if path == root && os.IsNotExist(err) {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return visit(info)
	})
}

// projectName is the repo's name plus the path inside it, or the path below home
// (below / for projects outside home) if there is no repo.
func projectName(dir, home string) string {
	base, name := "/", ""
	if dir != home && config.Within(home, dir) {
		base = home
	}
	for repo := dir; repo != "/"; repo = filepath.Dir(repo) {
		if _, err := os.Lstat(filepath.Join(repo, ".git")); err == nil {
			base, name = repo, filepath.Base(repo)
			break
		}
	}
	if rel, err := filepath.Rel(base, dir); err == nil && rel != "." {
		name = strings.TrimPrefix(name+"-"+strings.ReplaceAll(rel, "/", "-"), "-")
	}
	return name
}

func (r *runner) inRustTargets(path string) bool {
	return path != r.dest.RustTargets && config.Within(r.dest.RustTargets, path)
}

// isMounted reports whether root is a mount point. An unmounted drive can leave an
// empty folder behind, so existing is not enough.
func isMounted(root string) (bool, error) {
	v, err := mount.Lookup(root)
	if os.IsNotExist(err) {
		return false, nil
	}
	return v.Mounted, err
}

// usable is isMounted that also refuses types that the Linux checks don't cover. It doesn't notice a mounted btrfs
// subvolume of the disk that the projects are on, and a move to that frees no space.
func usable(root string) (bool, error) {
	ok, err := isMounted(root)
	if err != nil || !ok || runtime.GOOS != "linux" {
		return ok, err
	}
	v, err := mount.Lookup(root)
	if err != nil {
		return false, err
	}
	return true, checkFileSystem(root, v.FileSystem)
}

func checkFileSystem(root, fileSystem string) error {
	switch fileSystem {
	case "ext4", "xfs", "btrfs":
		return nil
	}
	return fmt.Errorf("destination %s has the file system %q; on Linux it must be ext4, xfs or btrfs", root, fileSystem)
}

// checkMounts refuses a mount in one of the folders that exist. It is for bind mounts on Linux, which can have the
// device of the folder around them; on macOS none are ever listed.
func (r *runner) checkMounts(folders ...string) error {
	for _, folder := range folders {
		if !exists(folder) {
			continue
		}
		points, err := r.below(folder)
		if err != nil {
			return fmt.Errorf("look for mounts in %s: %w", folder, err)
		}
		if len(points) > 0 {
			return refusal(fmt.Sprintf("something is mounted at %s; unmount it and run again", points[0].Path))
		}
	}
	return nil
}

func freeSpace(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

func human(n int64) string {
	const gib = 1 << 30
	if n >= gib {
		return fmt.Sprintf("%.1f GiB", float64(n)/gib)
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}
