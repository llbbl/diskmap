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
	Path   string
	Device int32
}

// Probes holds every question doctor asks the system. None of them may change anything.
type Probes struct {
	Timeout  time.Duration
	List     func(dir string) error
	Writable func(path string) error
	Volume   func(path string) (Volume, error)
	// Resolve follows the links in the part of path that exists.
	Resolve func(path string) (Location, error)
	// SameFile is false when either file is missing.
	SameFile       func(a, b string) (bool, error)
	FullDiskAccess func() error
}

const (
	gib = 1 << 30
	// A move refuses to leave less than this free on the destination.
	minFree = gib
	lowFree = 5 * gib

	leftover = "Connect the drive or share. If a folder with its name was left behind when it was unplugged, " +
		"check that nothing in it is needed and remove it before you reconnect the drive."
	reopen         = " for the app you run diskmap from, usually your terminal, then quit and reopen that app."
	fullDiskAccess = "In System Settings > Privacy & Security > Full Disk Access, turn on access" + reopen
)

var errTimeout = errors.New("no answer in time")

// Run checks the configured setup, prints the findings and returns the exit code.
func Run(out io.Writer) int {
	return run(out, system())
}

// Check returns the findings of a full check, which can take several seconds. A config
// that can't be loaded is a finding too.
func Check() []Finding { return findings(system()) }

func run(out io.Writer, p Probes) int { return report(out, findings(p)) }

func findings(p Probes) []Finding {
	cfg, err := ask(p.Timeout, config.Load)
	if err != nil {
		return []Finding{configProblem(err)}
	}
	return check(cfg, p)
}

func configProblem(err error) Finding {
	f := Finding{Fail, "config", err.Error(), "Correct this, then run doctor again."}
	path, pathErr := config.Path()
	switch {
	case pathErr != nil:
	case errors.Is(err, fs.ErrNotExist):
		f.Message = "there is no config file at " + path
		f.Fix = "Copy config.example.toml to that path and edit it."
	case errors.Is(err, errTimeout):
		f.Message = path + " did not answer in time, so nothing could be checked"
		f.Fix = "If it is on a network share or in a cloud folder, check that it opens in Finder. Then run doctor again."
	}
	return f
}

// report prints the findings and returns 1 if any of them failed, otherwise 0.
func report(out io.Writer, findings []Finding) int {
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
	vol, ok := c.connected(subject, cfg.DataDir)
	if !ok {
		return
	}
	c.moveLogs(cfg.DataDir, filepath.Dir(cfg.Path))
	c.writable(subject, cfg.DataDir, Fail)
	c.space(subject, vol)
}

// connected returns the volume path is on. It returns false if that is unknown, or if path
// is in a folder that an unplugged drive left behind.
func (c *checker) connected(subject, path string) (Volume, bool) {
	const volumes = "/Volumes/"
	vol, err := ask(c.Timeout, func() (Volume, error) { return c.Volume(path) })
	if err != nil {
		c.problem(subject, path, err, fullDiskAccess, Fail)
		return vol, false
	}
	// The resolved path, because the internal disk also appears in /Volumes, as a link.
	at, err := ask(c.Timeout, func() (Location, error) { return c.Resolve(path) })
	if err != nil {
		c.problem(subject, path, err, fullDiskAccess, Fail)
		return vol, false
	}
	if strings.HasPrefix(at.Path, volumes) && !strings.HasPrefix(vol.MountPoint, volumes) {
		c.add(Fail, subject, path+" exists, but the drive it should be on is not connected", leftover)
		return vol, false
	}
	return vol, true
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
	for _, root := range roots {
		if root == "" {
			c.add(Fail, subject, "has an empty entry", "Remove the empty entry from roots in the config.")
			continue
		}
		if c.list(subject, root, fullDiskAccess) {
			c.connected(subject, root)
		}
	}
}

func (c *checker) fullDiskAccess() {
	const subject = "Full Disk Access"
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
		c.add(Fail, subject, "root is not set", "Set root to the drive's top folder, such as /Volumes/External.")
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
		fix := leftover
		if strings.HasPrefix(vol.MountPoint, "/Volumes/") {
			fix = "Set root in the config to the drive's own top folder, which is " + vol.MountPoint + "."
		}
		c.add(Fail, subject, fmt.Sprintf("%s exists but is not a connected drive. It only leads to the volume at %s", d.Root, vol.MountPoint), fix)
		return
	}
	if !c.identity(subject, d, vol) {
		return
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
		c.add(Unknown, subject, "does not report how much space it has", "Check its free space in Finder with File > Get Info.")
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
		c.add(Fail, subject, fmt.Sprintf("%s leads to %s, which is not on the drive at %s", d.RustTargets, target.Path, d.Root),
			"Set rust_targets to a folder that is really on that drive, not a link or another drive.")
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
		c.add(Fail, subject, path+" is on a read-only volume", "Reconnect it with write access. macOS can read NTFS drives but not write to them.")
	case errors.Is(err, fs.ErrPermission):
		c.add(refused, subject, fmt.Sprintf("%s does not look writable (%v)", path, err),
			"Check Sharing & Permissions for it in Finder with File > Get Info.")
	default:
		c.problem(subject, path, err, "", Unknown)
	}
}

// problem reports a probe that failed, at level other if the error is not a known one.
func (c *checker) problem(subject, path string, err error, privacy string, other Level) {
	switch {
	case errors.Is(err, errTimeout):
		c.add(Unknown, subject, fmt.Sprintf("%s did not answer within %v", path, c.Timeout),
			"Answer any macOS permission dialog that is open. For a network share, check that it opens in Finder. Then run doctor again.")
	case errors.Is(err, fs.ErrNotExist):
		c.add(Fail, subject, path+" does not exist", "Create the folder, connect the drive it is on, or correct the path in the config.")
	case errors.Is(err, syscall.ENOTDIR):
		c.add(Fail, subject, path+" is not a folder", "Correct the path in the config.")
	// EPERM and EACCES both match fs.ErrPermission, but only EPERM comes from the privacy settings.
	case errors.Is(err, syscall.EPERM):
		c.add(Fail, subject, "macOS privacy settings block access to "+path+" (operation not permitted)", privacy)
	case errors.Is(err, syscall.EACCES):
		c.add(Fail, subject, "the file permissions of "+path+" don't let you read it (permission denied)",
			"Check Sharing & Permissions for it in Finder with File > Get Info.")
	default:
		c.add(other, subject, fmt.Sprintf("%s could not be checked (%v)", path, err),
			"Check that it opens in Finder, then run doctor again.")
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
