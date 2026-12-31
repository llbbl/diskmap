// Package doctor checks the config, permissions, drives and free space without changing anything.
package doctor

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/mount"
)

// Level says how serious a finding is.
type Level string

const (
	OK      Level = "ok"
	Warn    Level = "warn"
	Fail    Level = "fail"
	Unknown Level = "unknown"
)

// Finding is the result of one check. Fix says what to do and is empty when nothing is needed.
type Finding struct {
	Level   Level
	Subject string
	Message string
	Fix     string
}

// Volume describes the volume a path is on.
type Volume = mount.Volume

// Location is a path after its links are resolved.
type Location struct {
	Path          string
	Device, Inode uint64
	Links         uint64 // how many names a file has, 0 for anything else
}

// Probes holds every question doctor asks the system. None of them may change anything.
type Probes struct {
	Linux    bool // picks the checks and advice for Linux instead of macOS
	Timeout  time.Duration
	List     func(dir string) error
	Writable func(path string) error
	Volume   func(path string) (Volume, error)
	// Resolve follows the links in the part of path that exists.
	Resolve func(path string) (Location, error)
	// SameFile is false when either file is missing.
	SameFile       func(a, b string) (bool, error)
	FullDiskAccess func() error
	Readlink       func(path string) (string, error)
	Follow         func(path string) error // looks up what path leads to
	Excluded       AskExcluded
}

const (
	gib = 1 << 30
	// A move refuses to leave less than this free on the destination.
	minFree = gib
	lowFree = 5 * gib
	// The commands need about this much Go memory for even a small index.
	leastMemory = 16 << 20

	leftover = "Connect the drive or share. If a folder with its name was left behind when it was unplugged, " +
		"check that nothing in it is needed and remove it before you reconnect the drive."
	reopen         = " for the app you run diskmap from, usually your terminal, then quit and reopen that app."
	fullDiskAccess = "In System Settings > Privacy & Security > Full Disk Access, turn on access" + reopen

	finderInfo  = "Check Sharing & Permissions for it in Finder with File > Get Info."
	permissions = "Check the permissions of it and of the folders above it with ls -ld. A FUSE file system may only let in the user who mounted it."
)

var errTimeout = errors.New("no answer in time")

// Check returns the findings of a full check, which can take several seconds. A config
// that can't be loaded is a finding too.
func Check() []Finding { return findings(system()) }

// text returns the wording for the system that p asks.
func (p Probes) text(mac, linux string) string {
	if p.Linux {
		return linux
	}
	return mac
}

func findings(p Probes) []Finding {
	cfg, err := ask(p.Timeout, config.Load)
	if err != nil {
		return []Finding{configProblem(err, p)}
	}
	return check(cfg, p)
}

func configProblem(err error, p Probes) Finding {
	f := Finding{Fail, "config", err.Error(), "Correct this, then run doctor again."}
	path, pathErr := config.Path()
	switch {
	case pathErr != nil:
	case errors.Is(err, fs.ErrNotExist):
		f.Message = "there is no config file at " + path
		f.Fix = "Copy config.example.toml to that path and edit it."
	case errors.Is(err, errTimeout):
		f.Message = path + " did not answer in time, so nothing could be checked"
		f.Fix = p.text("If it is on a network share or in a cloud folder, check that it opens in Finder. Then run doctor again.",
			"If it is on a network share, check that the share still answers. Then run doctor again.")
	}
	return f
}

// Report prints the findings and returns the exit code: 1 if any of them failed, otherwise 0.
func Report(out io.Writer, findings []Finding) int {
	count := map[Level]int{}
	for _, f := range findings {
		count[f.Level]++
		_, _ = fmt.Fprintf(out, "%-8s %s: %s\n", f.Level, f.Subject, f.Message)
		if f.Fix != "" {
			_, _ = fmt.Fprintf(out, "%-8s %s\n", "", f.Fix)
		}
	}
	_, _ = fmt.Fprintf(out, "\n%d ok, %d warn, %d fail, %d unknown\n", count[OK], count[Warn], count[Fail], count[Unknown])
	if count[Fail] > 0 {
		return 1
	}
	return 0
}

type checker struct {
	Probes
	findings []Finding
}

func check(cfg *config.Config, p Probes) []Finding {
	c := &checker{Probes: p}
	c.add(OK, "config", "read from "+cfg.Path, "")
	c.dataDir(cfg)
	c.scanRoots(cfg.Scan.Roots)
	c.fullDiskAccess()
	c.protected(cfg.Protect.Paths)
	c.memory(cfg.Memory.Limit)
	if len(cfg.Destinations) == 0 {
		c.add(Fail, "destinations", "none are set, so no drive was checked",
			"Add a [destinations.<name>] section with a root to the config, and check the spelling if there is one.")
	}
	unset := true
	for _, d := range cfg.Destinations {
		unset = unset && d.RustTargets == ""
	}
	if _, err := cfg.RustTargets(); unset {
		c.add(Warn, "rust_targets", "is not set, so the rust-targets command won't run",
			"If you want to move Cargo target folders, set rust_targets in one [destinations.<name>] section.")
	} else if err != nil {
		c.add(Fail, "rust_targets", err.Error(),
			"Set rust_targets in exactly one [destinations.<name>] section, to a folder inside that section's root.")
	} else {
		c.add(OK, "rust_targets", "set in one destination, inside its root", "")
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Destinations)) {
		c.destination("destinations."+name, cfg.Destinations[name])
	}
	return c.findings
}

func (c *checker) dataDir(cfg *config.Config) {
	const subject = "data_dir"
	if cfg.DataDir == "" {
		c.add(Fail, subject, "is not set", "Set data_dir in the config to a folder where diskmap can keep its database and logs.")
		return
	}
	if !c.list(subject, cfg.DataDir, fullDiskAccess) {
		return
	}
	vol, ok := c.connected(subject, cfg.DataDir, Fail)
	if !ok {
		return
	}
	c.moveLogs(cfg.DataDir, filepath.Dir(cfg.Path))
	c.writable(subject, cfg.DataDir, Fail)
	c.space(subject, vol)
}

// connected returns the volume path is on. It returns false if that is unknown, or if path
// is in a folder that an unplugged drive left behind, which it reports at the given level.
func (c *checker) connected(subject, path string, unplugged Level) (Volume, bool) {
	vol, left, err := c.leftover(path)
	if err != nil {
		c.problem(subject, path, err, fullDiskAccess, Fail)
		return vol, false
	}
	if left {
		fix := c.text(leftover, "If a drive or share belongs there, mount it, then run doctor again.")
		if c.Linux && unplugged == Fail {
			fix += " If this folder is meant to be on the system's own disk, use one outside /mnt, /media and /run/media."
		}
		c.add(unplugged, subject, c.text(path+" exists, but the drive it should be on is not connected",
			path+" exists, but no drive is mounted there. It is on the volume at "+vol.MountPoint), fix)
		return vol, unplugged != Fail // a folder that is only warned about still gets the checks that follow
	}
	return vol, true
}

// leftover returns the volume path is on, and whether path is where a drive belongs that is not connected.
func (c *checker) leftover(path string) (Volume, bool, error) {
	vol, err := ask(c.Timeout, func() (Volume, error) { return c.Volume(path) })
	if err != nil || c.onDrive(vol) {
		return vol, false, err
	}
	// The resolved path, because the internal disk also appears in /Volumes, as a link.
	at, err := ask(c.Timeout, func() (Location, error) { return c.Resolve(path) })
	return vol, err == nil && c.forDrives(at.Path), err
}

// onDrive reports whether vol is mounted in a folder for drives.
func (c *checker) onDrive(vol Volume) bool {
	return c.forDrives(c.text(vol.MountPoint, vol.MountPoint+"/"))
}

// forDrives reports whether path is in a folder where drives are usually mounted.
func (c *checker) forDrives(path string) bool {
	return slices.ContainsFunc(c.driveFolders(), func(folder string) bool { return strings.HasPrefix(path, folder) })
}

func (c *checker) driveFolders() []string {
	if c.Linux {
		return []string{"/mnt/", "/media/", "/run/media/"}
	}
	return []string{"/Volumes/"}
}

// moveLogs checks that the two copies of the move log would not be one file.
func (c *checker) moveLogs(dataDir, configDir string) {
	const subject, log = "move logs", "moves.jsonl"
	same, err := ask(c.Timeout, func() (bool, error) {
		same, err := c.SameFile(dataDir, configDir)
		if same || err != nil {
			return same, err
		}
		return c.SameFile(filepath.Join(dataDir, log), filepath.Join(configDir, log))
	})
	switch {
	case err != nil:
		c.problem(subject, dataDir, err, fullDiskAccess, Unknown)
	case same:
		c.add(Fail, subject, fmt.Sprintf("%s in %s and in %s would be the same file, so there would be no second copy", log, dataDir, configDir),
			"Set data_dir in the config to a different folder.")
	default:
		c.add(OK, subject, "the two copies are separate files", "")
	}
	for _, dir := range []string{dataDir, configDir} {
		path := filepath.Join(dir, log)
		// A log that doesn't exist yet needs a folder it can be created in.
		if err := c.try(func() error { return c.Writable(path) }); errors.Is(err, fs.ErrNotExist) {
			path = dir
		}
		c.writable(subject, path, Fail)
	}
}

func (c *checker) scanRoots(roots []string) {
	const subject = "scan.roots"
	if len(roots) == 0 {
		c.add(Fail, subject, "is empty, so there is nothing to scan", `List at least one folder under [scan] in the config, such as roots = ["~"].`)
	}
	unplugged := Fail
	if c.Linux {
		unplugged = Warn // ordinary folders in /mnt are common there, and a scan only reads
	}
	for _, root := range roots {
		if root == "" {
			c.add(Fail, subject, "has an empty entry", "Remove the empty entry from roots in the config.")
			continue
		}
		if c.list(subject, root, fullDiskAccess) {
			c.connected(subject, root, unplugged)
		}
	}
}

func (c *checker) fullDiskAccess() {
	const subject = "Full Disk Access"
	if c.Linux {
		c.add(Unknown, subject, "exists only on macOS, so this check was not run", "")
		return
	}
	err := c.try(c.FullDiskAccess)
	switch {
	case err == nil:
		c.add(OK, subject, "is on", "")
	case errors.Is(err, syscall.EPERM):
		c.add(Warn, subject, "is off, so scans will miss folders that macOS protects, such as Mail and Messages", fullDiskAccess)
	default:
		c.add(Unknown, subject, fmt.Sprintf("could not tell whether it is on (%v)", err),
			"Look in System Settings > Privacy & Security > Full Disk Access. The app you run diskmap from, usually your terminal, should be on.")
	}
}

func (c *checker) memory(limit config.Size) {
	const subject, commands = "memory.limit", " of Go memory. scan, classify, report, files, dev, diff, duplicates and plan "
	size := humanize.IBytes(uint64(max(0, limit)))
	switch {
	case limit <= 0:
	case limit < leastMemory:
		c.add(Warn, subject, size+commands+"would stop at once or soon after, because diskmap needs about that much to start, and apply and back refuse every folder",
			`Set a larger limit under [memory] in the config, such as "4 GiB", or remove it.`)
	default:
		c.add(OK, subject, size+commands+"stop if they need more, and apply and back refuse a folder with too many files for it. The memory of SQLite is not counted, so diskmap can take up more", "")
	}
}

func (c *checker) protected(paths []string) {
	const subject = "protect"
	if len(paths) == 0 {
		c.add(OK, subject, "no files or folders are set", "")
	}
	for _, path := range paths {
		there, err := ask(c.Timeout, func() (bool, error) { return c.SameFile(path, path) })
		switch {
		case err != nil && !errors.Is(err, syscall.ENOTDIR):
			c.problem(subject, path, err, fullDiskAccess, Fail)
		case !there:
			c.add(Warn, subject, "nothing is at "+path+". The name stays protected",
				"Correct the path in the config if it is mistyped, connect the drive it is on, or remove the entry if you don't need it any more.")
		default:
			c.add(OK, subject, path+" stays where it is, with everything in it", "")
		}
	}
}

func (c *checker) destination(subject string, d config.Destination) {
	if d.Root == "" {
		c.add(Fail, subject, "root is not set", "Set root to the drive's top folder, such as "+c.text("/Volumes/External.", "/mnt/archive."))
		return
	}
	vol, err := ask(c.Timeout, func() (Volume, error) { return c.Volume(d.Root) })
	if errors.Is(err, fs.ErrNotExist) {
		c.add(Fail, subject, d.Root+" is not connected", "Connect the drive or share, or correct root in the config.")
		return
	}
	if err != nil {
		c.problem(subject, d.Root, err, fullDiskAccess, Fail)
		return
	}
	if !vol.Mounted {
		// Nothing else is checked: the results would describe the disk this folder is on.
		message := fmt.Sprintf("%s exists but is not a connected drive. It only leads to the volume at %s", d.Root, vol.MountPoint)
		fix := c.text(leftover, "Mount the drive or share there, or correct root in the config. The folder can stay, but a mounted drive hides the files in it.")
		switch {
		case c.Linux && vol.MountPoint == d.Root:
			message = d.Root + " is mounted, but from the same file system as the folder above it, as with a bind mount. So it is not a drive of its own"
			if d.Root == "/" {
				message = "/ is the top folder of this system, not a drive of its own"
			}
			fix = "Set root in the config to the folder where a separate drive is mounted, such as /mnt/archive."
		case c.onDrive(vol):
			fix = c.text("Set root in the config to the drive's own top folder, which is "+vol.MountPoint+".",
				"Mount the drive there, or set root in the config to the top folder of the one it is on now, which is "+vol.MountPoint+".")
		}
		c.add(Fail, subject, message, fix)
		return
	}
	if !c.identity(subject, d, vol) {
		return
	}
	if vol.NoRenameExcl {
		message, fix := "diskmap apply can't copy to it, because the volume can't rename without the risk of replacing something. "+
			"Scanning it, diskmap present and plans still work", "To copy with diskmap apply, use a destination without this warning."
		if !vol.Local { // apply only tests and uses the other way over a network
			message = "diskmap apply can copy folders to it, but not single files, because the volume can't rename without the risk of replacing something. " +
				"It makes an empty folder at the target first and puts the copy in its place"
			if vol.NoHardLinks {
				message += ". Folders with files that are hard links of each other can't be copied there either"
			}
			fix = "To copy those too, use a destination without this warning."
		}
		c.add(Warn, subject, message, fix)
	}
	c.space(subject, vol)
	privacy := filesAndFolders("Removable Volumes")
	if !vol.Local {
		privacy = filesAndFolders("Network Volumes")
	}
	if !c.list(subject, d.Root, privacy) {
		return
	}
	// Only a warning, because a share's top folder is often read-only while the folders in it are not.
	c.writable(subject, d.Root, Warn)
	if d.RustTargets != "" {
		c.rustTargets(subject+".rust_targets", d, privacy)
	}
}

func filesAndFolders(setting string) string {
	return "In System Settings > Privacy & Security > Files & Folders, turn on " + setting + reopen +
		" If the app is not listed there, turn it on under Full Disk Access instead."
}

// identity returns false if another volume is mounted at root, whose other details don't matter.
func (c *checker) identity(subject string, d config.Destination, vol Volume) bool {
	if vol.UUIDUnknown {
		kind := vol.FileSystem + " file system"
		if !vol.Local {
			kind += ", which may be a network share"
		}
		message := fmt.Sprintf("%s is a connected %s. This system can't tell which drive it is, so plan, apply and audit refuse it for now", d.Root, kind)
		if d.VolumeUUID != "" {
			message += ". volume_uuid was not compared"
		}
		c.add(Unknown, subject, message, "Check yourself that it is the right one. The config needs no change for this.")
		return true
	}
	kind := vol.FileSystem + " drive"
	if !vol.Local {
		kind = vol.FileSystem + " network share"
	}
	switch {
	case d.VolumeUUID == "" && vol.UUID == "":
		c.add(OK, subject, fmt.Sprintf("%s is a connected %s. It reports no volume UUID, so doctor can't tell it from another one", d.Root, kind), "")
	case d.VolumeUUID == "":
		c.add(OK, subject, fmt.Sprintf("%s is a connected %s. To make sure it is always this one, add volume_uuid = %q to the config", d.Root, kind, vol.UUID), "")
	case vol.UUID == "":
		c.add(Unknown, subject, fmt.Sprintf("%s is a connected %s that reports no volume UUID, so it can't be compared with volume_uuid", d.Root, kind),
			"Check yourself that it is the right one. If it never reports a UUID, remove volume_uuid from the config.")
	case !strings.EqualFold(d.VolumeUUID, vol.UUID):
		c.add(Fail, subject, fmt.Sprintf("%s is a different volume: its UUID is %s, but the config expects %s", d.Root, vol.UUID, d.VolumeUUID),
			"Connect the right drive. If this is the right one, for example after erasing it, change volume_uuid in the config.")
		return false
	default:
		c.add(OK, subject, fmt.Sprintf("%s is the expected %s, UUID %s", d.Root, kind, vol.UUID), "")
	}
	return true
}

func (c *checker) space(subject string, vol Volume) {
	const fix = "Free up space there before you move or index anything."
	free := fmt.Sprintf("%.1f GiB free of %.1f GiB", float64(vol.Free)/gib, float64(vol.Total)/gib)
	switch {
	case vol.Total == 0:
		c.add(Unknown, subject, "does not report how much space it has", c.text("Check its free space in Finder with File > Get Info.", "Check its free space with df -h."))
	case vol.Free < minFree:
		c.add(Fail, subject, "is full: "+free+", and diskmap needs at least 1 GiB", fix)
	case vol.Free < lowFree || vol.Free < vol.Total/20:
		c.add(Warn, subject, "is almost full: "+free, fix)
	default:
		c.add(OK, subject, free, "")
	}
}

func (c *checker) rustTargets(subject string, d config.Destination, privacy string) {
	root, err := ask(c.Timeout, func() (Location, error) { return c.Resolve(d.Root) })
	if err != nil {
		c.problem(subject, d.Root, err, privacy, Unknown)
		return
	}
	target, err := ask(c.Timeout, func() (Location, error) { return c.Resolve(d.RustTargets) })
	if err != nil {
		c.problem(subject, d.RustTargets, err, privacy, Unknown)
		return
	}
	if !config.Within(root.Path, target.Path) || root.Device != target.Device {
		// A btrfs subvolume is on the same drive, but has a device of its own.
		c.add(Fail, subject, fmt.Sprintf(c.text("%s leads to %s, which is not on the drive at %s", "%s leads to %s, which is not inside %s on the same file system"),
			d.RustTargets, target.Path, d.Root),
			c.text("Set rust_targets to a folder that is really on that drive, not a link or another drive.",
				"Set rust_targets to a folder that is really on that drive, not a link, another drive or a btrfs subvolume."))
		return
	}
	c.add(OK, subject, d.RustTargets+" is inside root, on the same volume", "")
	// The folder may not exist yet, so this looks at the closest folder that does.
	if c.list(subject, target.Path, privacy) {
		c.writable(subject, target.Path, Fail)
	}
}

// list reports whether dir can be listed.
func (c *checker) list(subject, dir, privacy string) bool {
	if err := c.try(func() error { return c.List(dir) }); err != nil {
		c.problem(subject, dir, err, privacy, Fail)
		return false
	}
	c.add(OK, subject, dir+" can be listed", "")
	return true
}

// writable reports a refused write at the given level.
func (c *checker) writable(subject, path string, refused Level) {
	err := c.try(func() error { return c.Writable(path) })
	switch {
	case err == nil:
		c.add(OK, subject, path+" looks writable", "")
	case errors.Is(err, syscall.EROFS):
		c.add(Fail, subject, path+" is on a read-only volume", c.text("Reconnect it with write access. macOS can read NTFS drives but not write to them.",
			"Mount it with write access. If it had that before, look for disk errors in the system log, because Linux can make a drive read-only after one."))
	case errors.Is(err, fs.ErrPermission):
		c.add(refused, subject, fmt.Sprintf("%s does not look writable (%v)", path, err), c.text(finderInfo, permissions))
	default:
		c.problem(subject, path, err, "", Unknown)
	}
}

// problem reports a probe that failed, at level other if the error is not a known one.
func (c *checker) problem(subject, path string, err error, privacy string, other Level) {
	switch {
	case errors.Is(err, errTimeout):
		c.add(Unknown, subject, fmt.Sprintf("%s did not answer within %v", path, c.Timeout),
			c.text("Answer any macOS permission dialog that is open. For a network share, check that it opens in Finder. Then run doctor again.",
				"If it is on a network share, check that the share still answers. Then run doctor again."))
	case errors.Is(err, fs.ErrNotExist):
		c.add(Fail, subject, path+" does not exist", "Create the folder, connect the drive it is on, or correct the path in the config.")
	case errors.Is(err, syscall.ENOTDIR):
		c.add(Fail, subject, path+" is not a folder", "Correct the path in the config.")
	case c.Linux && errors.Is(err, syscall.EPERM):
		c.add(Fail, subject, "the system blocks access to "+path+" (operation not permitted)", permissions)
	// EPERM and EACCES both match fs.ErrPermission, but only EPERM comes from the privacy settings.
	case errors.Is(err, syscall.EPERM):
		c.add(Fail, subject, "macOS privacy settings block access to "+path+" (operation not permitted)", privacy)
	case errors.Is(err, syscall.EACCES):
		c.add(Fail, subject, "the file permissions of "+path+" don't let you read it (permission denied)", c.text(finderInfo, permissions))
	default:
		c.add(other, subject, fmt.Sprintf("%s could not be checked (%v)", path, err),
			c.text("Check that it opens in Finder, then run doctor again.", "Check that you can list or open it in a terminal, then run doctor again."))
	}
}

func (c *checker) add(level Level, subject, message, fix string) {
	c.findings = append(c.findings, Finding{level, subject, message, fix})
}

func (c *checker) try(probe func() error) error {
	_, err := ask(c.Timeout, func() (struct{}, error) { return struct{}{}, probe() })
	return err
}

// ask runs probe with a time limit, because a call to a dead network share can hang and can't
// be cancelled. A late result stays in the channel's buffer, where nothing reads it.
func ask[T any](limit time.Duration, probe func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := probe()
		done <- result{value, err}
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-time.After(limit):
		var zero T
		return zero, errTimeout
	}
}
