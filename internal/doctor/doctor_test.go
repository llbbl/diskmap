package doctor

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/config"
)

const (
	uuidA = "AAAAAAAA-0000-0000-0000-000000000001"
	uuidB = "BBBBBBBB-0000-0000-0000-000000000002"
)

// healthy returns a config and probes for which every finding is ok. Tests break one thing at a time.
func healthy() (*config.Config, *Probes) {
	cfg := &config.Config{
		Path:    "/conf/config.toml",
		DataDir: "/data",
		Destinations: map[string]config.Destination{
			"ext": {Root: "/ext", RustTargets: "/ext/rust", VolumeUUID: strings.ToLower(uuidA)},
		},
	}
	cfg.Scan.Roots = []string{"/scan"}
	return cfg, &Probes{
		Timeout:  time.Minute,
		List:     func(string) error { return nil },
		Writable: func(string) error { return nil },
		Volume: func(path string) (Volume, error) {
			return Volume{Mounted: path == "/ext", MountPoint: "/ext", FileSystem: "apfs", Local: true,
				UUID: uuidA, Free: 50 * gib, Total: 100 * gib}, nil
		},
		Resolve:        func(path string) (Location, error) { return Location{Path: path, Device: 1}, nil },
		SameFile:       func(string, string) (bool, error) { return false, nil },
		FullDiskAccess: func() error { return nil },
	}
}

func setDest(cfg *config.Config, change func(*config.Destination)) {
	d := cfg.Destinations["ext"]
	change(&d)
	cfg.Destinations["ext"] = d
}

func setVolume(p *Probes, at string, change func(*Volume)) {
	before := p.Volume
	p.Volume = func(path string) (Volume, error) {
		v, err := before(path)
		if path == at {
			change(&v)
		}
		return v, err
	}
}

func failAt(at string, err error) func(string) error {
	return func(path string) error {
		if path == at {
			return &fs.PathError{Op: "open", Path: path, Err: err}
		}
		return nil
	}
}

func TestCheck_HealthySetupIsAllOK(t *testing.T) {
	cfg, p := healthy()
	findings := check(cfg, *p)
	for _, f := range findings {
		if f.Level != OK || f.Fix != "" {
			t.Errorf("unexpected finding %+v", f)
		}
	}
	if len(findings) != 18 {
		t.Errorf("%d findings, want 18: %+v", len(findings), findings)
	}
}

func TestCheck_EachProblem(t *testing.T) {
	const dest, rust = "destinations.ext", "destinations.ext.rust_targets"
	for _, tc := range []struct {
		name    string
		change  func(*config.Config, *Probes)
		level   Level
		subject string
		message string
		fix     string
	}{
		{"data_dir not set", func(c *config.Config, _ *Probes) { c.DataDir = "" }, Fail, "data_dir", "is not set", "Set data_dir"},
		{"data_dir missing", func(_ *config.Config, p *Probes) { p.List = failAt("/data", syscall.ENOENT) }, Fail, "data_dir", "/data does not exist", "Create the folder"},
		{"data_dir is a file", func(_ *config.Config, p *Probes) { p.List = failAt("/data", syscall.ENOTDIR) }, Fail, "data_dir", "is not a folder", "Correct the path"},
		{"data_dir not writable", func(_ *config.Config, p *Probes) { p.Writable = failAt("/data", syscall.EACCES) }, Fail, "data_dir", "does not look writable", "Sharing & Permissions"},
		{"data_dir volume error", func(_ *config.Config, p *Probes) {
			p.Volume = func(string) (Volume, error) { return Volume{}, syscall.EIO }
		}, Fail, "data_dir", "could not be checked", "opens in Finder"},
		{"data_dir full", func(_ *config.Config, p *Probes) { setVolume(p, "/data", func(v *Volume) { v.Free = gib - 1 }) }, Fail, "data_dir", "is full", "Free up"},

		{"protected path missing", func(c *config.Config, _ *Probes) { c.Protect.Paths = []string{"/keep"} }, Warn, "protect", "nothing is at /keep. The name stays protected", "mistyped"},
		{"protected path in a file", func(c *config.Config, p *Probes) {
			c.Protect.Paths = []string{"/keep"}
			p.SameFile = func(a, _ string) (bool, error) { return false, map[bool]error{true: syscall.ENOTDIR}[a == "/keep"] }
		}, Warn, "protect", "nothing is at /keep", "mistyped"},
		{"protected path unreadable", func(c *config.Config, p *Probes) {
			c.Protect.Paths = []string{"/keep"}
			p.SameFile = func(a, _ string) (bool, error) { return false, map[bool]error{true: syscall.EACCES}[a == "/keep"] }
		}, Fail, "protect", "/keep", "Sharing & Permissions"},

		{"same move logs", func(_ *config.Config, p *Probes) {
			p.SameFile = func(a, _ string) (bool, error) { return a == "/data", nil }
		}, Fail, "move logs", "same file", "different folder"},
		{"linked move logs", func(_ *config.Config, p *Probes) {
			p.SameFile = func(a, b string) (bool, error) {
				return a == "/data/moves.jsonl" && b == "/conf/moves.jsonl", nil
			}
		}, Fail, "move logs", "same file", "different folder"},
		{"move logs unreadable", func(_ *config.Config, p *Probes) {
			p.SameFile = func(string, string) (bool, error) { return false, syscall.EIO }
		}, Unknown, "move logs", "could not be checked", "Finder"},

		{"no scan roots", func(c *config.Config, _ *Probes) { c.Scan.Roots = nil }, Fail, "scan.roots", "is empty", "List at least one"},
		{"empty scan root", func(c *config.Config, _ *Probes) { c.Scan.Roots = []string{""} }, Fail, "scan.roots", "empty entry", "Remove"},
		{"scan root missing", func(_ *config.Config, p *Probes) { p.List = failAt("/scan", syscall.ENOENT) }, Fail, "scan.roots", "/scan does not exist", "correct the path"},
		{"scan root blocked by macOS", func(_ *config.Config, p *Probes) { p.List = failAt("/scan", syscall.EPERM) }, Fail, "scan.roots", "privacy settings block", "Privacy & Security > Full Disk Access"},
		{"scan root permission denied", func(_ *config.Config, p *Probes) { p.List = failAt("/scan", syscall.EACCES) }, Fail, "scan.roots", "file permissions", "Sharing & Permissions"},
		{"scan root broken", func(_ *config.Config, p *Probes) { p.List = failAt("/scan", syscall.EIO) }, Fail, "scan.roots", "could not be checked", "Finder"},

		{"no Full Disk Access", func(_ *config.Config, p *Probes) { p.FullDiskAccess = func() error { return syscall.EPERM } }, Warn, "Full Disk Access", "is off", "Privacy & Security > Full Disk Access"},
		{"Full Disk Access unclear", func(_ *config.Config, p *Probes) { p.FullDiskAccess = func() error { return syscall.ENOENT } }, Unknown, "Full Disk Access", "could not tell", "Privacy & Security > Full Disk Access"},

		{"no rust_targets", func(c *config.Config, _ *Probes) { setDest(c, func(d *config.Destination) { d.RustTargets = "" }) }, Warn, "rust_targets", "is not set", "set rust_targets"},
		{"no destinations", func(c *config.Config, _ *Probes) { c.Destinations = nil }, Fail, "destinations", "no drive was checked", "check the spelling"},
		{"two rust_targets", func(c *config.Config, _ *Probes) {
			c.Destinations["two"] = config.Destination{Root: "/two", RustTargets: "/two/rust"}
		}, Fail, "rust_targets", "exactly one", "exactly one"},

		{"root not set", func(c *config.Config, _ *Probes) { setDest(c, func(d *config.Destination) { d.Root = "" }) }, Fail, dest, "root is not set", "Set root"},
		{"drive not connected", func(_ *config.Config, p *Probes) {
			p.Volume = func(string) (Volume, error) { return Volume{}, syscall.ENOENT }
		}, Fail, dest, "/ext is not connected", "Connect the drive"},
		{"volume error", func(_ *config.Config, p *Probes) {
			p.Volume = func(string) (Volume, error) { return Volume{}, syscall.EIO }
		}, Fail, dest, "could not be checked", "Finder"},
		{"leftover folder", func(_ *config.Config, p *Probes) {
			setVolume(p, "/ext", func(v *Volume) { v.Mounted, v.MountPoint = false, "/internal" })
		}, Fail, dest, "not a connected drive. It only leads to the volume at /internal", "left behind"},
		{"folder on a connected drive", func(_ *config.Config, p *Probes) {
			setVolume(p, "/ext", func(v *Volume) { v.Mounted, v.MountPoint = false, "/Volumes/X" })
		}, Fail, dest, "not a connected drive", "top folder, which is /Volumes/X"},
		{"scan root on an unplugged drive", func(c *config.Config, _ *Probes) { c.Scan.Roots = []string{"/Volumes/X/src"} },
			Fail, "scan.roots", "/Volumes/X/src exists, but the drive", "left behind"},
		{"data_dir on an unplugged drive", func(c *config.Config, _ *Probes) { c.DataDir = "/Volumes/X" },
			Fail, "data_dir", "/Volumes/X exists, but the drive", "left behind"},
		{"scan root with a volume at /Volumes itself", func(c *config.Config, p *Probes) {
			c.Scan.Roots = []string{"/Volumes/X/src"}
			setVolume(p, "/Volumes/X/src", func(v *Volume) { v.MountPoint = "/Volumes" })
		}, Fail, "scan.roots", "/Volumes/X/src exists, but the drive", "left behind"},
		{"leftover folder with a volume at /Volumes itself", func(_ *config.Config, p *Probes) {
			setVolume(p, "/ext", func(v *Volume) { v.Mounted, v.MountPoint = false, "/Volumes" })
		}, Fail, dest, "It only leads to the volume at /Volumes", "left behind"},
		{"not mounted, but its own mount point", func(_ *config.Config, p *Probes) {
			setVolume(p, "/ext", func(v *Volume) { v.Mounted = false })
		}, Fail, dest, "not a connected drive. It only leads to the volume at /ext", "left behind"},
		{"config folder not writable", func(_ *config.Config, p *Probes) {
			p.Writable = func(path string) error {
				return errors.Join(failAt("/conf", syscall.EACCES)(path), failAt("/conf/moves.jsonl", syscall.ENOENT)(path))
			}
		},
			Fail, "move logs", "/conf does not look writable", "Sharing & Permissions"},
		{"move log not writable", func(_ *config.Config, p *Probes) { p.Writable = failAt("/data/moves.jsonl", syscall.EACCES) },
			Fail, "move logs", "/data/moves.jsonl does not look writable", "Sharing & Permissions"},
		{"wrong volume", func(_ *config.Config, p *Probes) { setVolume(p, "/ext", func(v *Volume) { v.UUID = uuidB }) }, Fail, dest, "different volume", "Connect the right drive"},
		{"volume_uuid can't be confirmed", func(_ *config.Config, p *Probes) { setVolume(p, "/ext", func(v *Volume) { v.UUID = "" }) }, Unknown, dest, "can't be compared", "remove volume_uuid"},
		{"volume_uuid not set", func(c *config.Config, _ *Probes) { setDest(c, func(d *config.Destination) { d.VolumeUUID = "" }) }, OK, dest, `add volume_uuid = "` + uuidA + `"`, ""},
		{"share without a UUID", func(c *config.Config, p *Probes) {
			setDest(c, func(d *config.Destination) { d.VolumeUUID = "" })
			setVolume(p, "/ext", func(v *Volume) { v.UUID, v.Local, v.FileSystem = "", false, "smbfs" })
		}, OK, dest, "smbfs network share. It reports no volume UUID", ""},

		{"drive blocked by macOS", func(_ *config.Config, p *Probes) { p.List = failAt("/ext", syscall.EPERM) }, Fail, dest, "privacy settings block", "Files & Folders, turn on Removable Volumes"},
		{"share blocked by macOS", func(_ *config.Config, p *Probes) {
			setVolume(p, "/ext", func(v *Volume) { v.Local = false })
			p.List = failAt("/ext", syscall.EPERM)
		}, Fail, dest, "privacy settings block", "Files & Folders, turn on Network Volumes"},
		{"drive top folder not writable", func(_ *config.Config, p *Probes) { p.Writable = failAt("/ext", syscall.EACCES) }, Warn, dest, "does not look writable", "Sharing & Permissions"},
		{"read-only drive", func(_ *config.Config, p *Probes) { p.Writable = failAt("/ext", syscall.EROFS) }, Fail, dest, "read-only volume", "write access"},
		{"write check broken", func(_ *config.Config, p *Probes) { p.Writable = failAt("/ext", syscall.EIO) }, Unknown, dest, "could not be checked", "Finder"},

		{"under 1 GiB", func(_ *config.Config, p *Probes) { setVolume(p, "/ext", func(v *Volume) { v.Free = gib - 1 }) }, Fail, dest, "is full", "Free up"},
		{"exactly 1 GiB", func(_ *config.Config, p *Probes) { setVolume(p, "/ext", func(v *Volume) { v.Free = gib }) }, Warn, dest, "almost full", "Free up"},
		{"under 5 GiB", func(_ *config.Config, p *Probes) {
			setVolume(p, "/ext", func(v *Volume) { v.Free, v.Total = 5*gib-1, 20*gib })
		}, Warn, dest, "almost full", "Free up"},
		{"exactly 5 GiB and 5%", func(_ *config.Config, p *Probes) { setVolume(p, "/ext", func(v *Volume) { v.Free = 5 * gib }) }, OK, dest, "5.0 GiB free of 100.0 GiB", ""},
		{"under 5%", func(_ *config.Config, p *Probes) {
			setVolume(p, "/ext", func(v *Volume) { v.Free, v.Total = 40*gib, 1000*gib })
		}, Warn, dest, "almost full", "Free up"},
		{"size not reported", func(_ *config.Config, p *Probes) { setVolume(p, "/ext", func(v *Volume) { v.Free, v.Total = 0, 0 }) }, Unknown, dest, "does not report", "Get Info"},

		{"rust_targets leads outside root", func(_ *config.Config, p *Probes) {
			p.Resolve = func(path string) (Location, error) {
				if path == "/ext/rust" {
					path = "/elsewhere"
				}
				return Location{Path: path, Device: 1}, nil
			}
		}, Fail, rust, "leads to /elsewhere", "really on that drive"},
		{"another volume inside root", func(_ *config.Config, p *Probes) {
			p.Resolve = func(path string) (Location, error) { return Location{Path: path, Device: uint64(len(path))}, nil }
		}, Fail, rust, "not on the drive", "really on that drive"},
		{"root can't be resolved", func(_ *config.Config, p *Probes) {
			p.Resolve = func(string) (Location, error) { return Location{}, syscall.EIO }
		}, Unknown, rust, "/ext could not be checked", "Finder"},
		{"rust_targets is a broken link", func(_ *config.Config, p *Probes) {
			p.Resolve = func(path string) (Location, error) {
				return Location{Path: path, Device: 1}, failAt("/ext/rust", syscall.ENOENT)(path)
			}
		}, Fail, rust, "/ext/rust does not exist", "Create the folder"},
		{"rust_targets is a file", func(_ *config.Config, p *Probes) { p.List = failAt("/ext/rust", syscall.ENOTDIR) }, Fail, rust, "is not a folder", "Correct the path"},
		{"rust_targets not writable", func(_ *config.Config, p *Probes) { p.Writable = failAt("/ext/rust", syscall.EACCES) }, Fail, rust, "does not look writable", "Sharing & Permissions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, p := healthy()
			tc.change(cfg, p)
			findings := check(cfg, *p)
			for _, f := range findings {
				if f.Level == tc.level && f.Subject == tc.subject && strings.Contains(f.Message, tc.message) &&
					strings.Contains(f.Fix, tc.fix) && (f.Fix == "") == (tc.level == OK) {
					return
				}
			}
			t.Errorf("no %s finding for %s with %q and %q in %+v", tc.level, tc.subject, tc.message, tc.fix, findings)
		})
	}
}

// The numbers of the internal disk must never be shown as if they were the drive's.
func TestCheck_LeftoverFolderIsNotCheckedFurther(t *testing.T) {
	cfg, p := healthy()
	setVolume(p, "/ext", func(v *Volume) { v.Mounted = false })
	var count int
	for _, f := range check(cfg, *p) {
		if strings.HasPrefix(f.Subject, "destinations.ext") {
			count++
		}
	}
	if count != 1 {
		t.Errorf("%d findings about a drive that isn't there, want 1", count)
	}
}

func TestCheck_VolumeWithoutExclusiveRename(t *testing.T) {
	const (
		folders = "diskmap apply can copy folders to it, but not single files, because the volume can't rename without the risk of replacing something. " +
			"It makes an empty folder at the target first and puts the copy in its place"
		others = "To copy those too, use a destination without this warning."
	)
	for name, tc := range map[string]struct {
		change       func(*Volume)
		message, fix string // of the warning, or empty for none
	}{
		"share without both": {func(v *Volume) { v.NoRenameExcl, v.NoHardLinks = true, true },
			folders + ". Folders with files that are hard links of each other can't be copied there either", others},
		"share with hard links": {func(v *Volume) { v.NoRenameExcl = true }, folders, others},
		"local drive": {func(v *Volume) { v.NoRenameExcl, v.NoHardLinks, v.Local, v.UUID = true, true, true, uuidA },
			"diskmap apply can't copy to it, because the volume can't rename without the risk of replacing something. Scanning it, diskmap present and plans still work",
			"To copy with diskmap apply, use a destination without this warning."},
		"only no hard links":        {func(v *Volume) { v.NoHardLinks = true }, "", ""},
		"has it, or doesn't say so": {func(*Volume) {}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, p := healthy()
			cfg.Destinations["nas"] = config.Destination{Root: "/mnt/archive"}
			setVolume(p, "/mnt/archive", func(v *Volume) {
				v.Mounted, v.MountPoint, v.FileSystem, v.Local, v.UUID = true, "/mnt/archive", "smbfs", false, ""
				tc.change(v)
			})
			findings := check(cfg, *p)
			var warned, want []Finding
			for _, f := range findings {
				if f.Level != OK {
					warned = append(warned, f)
				}
			}
			if tc.message != "" {
				want = []Finding{{Warn, "destinations.nas", tc.message, tc.fix}}
			}
			if !slices.Equal(warned, want) {
				t.Errorf("warnings %+v, want %+v", warned, want)
			}
			if code := Report(io.Discard, findings); code != 0 {
				t.Errorf("exit code %d, want 0", code)
			}
		})
	}
}

func TestCheck_OneFailureDoesNotStopTheRest(t *testing.T) {
	cfg, p := healthy()
	cfg.DataDir = ""
	cfg.Scan.Roots = []string{"/bad", "/good"}
	cfg.Destinations["gone"] = config.Destination{Root: "/gone"}
	cfg.Destinations["zlast"] = config.Destination{Root: "/zlast"}
	p.List = failAt("/bad", syscall.EACCES)
	p.Volume = func(path string) (Volume, error) {
		return Volume{Mounted: true, Total: 100 * gib, Free: 50 * gib}, failAt("/gone", syscall.ENOENT)(path)
	}
	var out bytes.Buffer
	Report(&out, check(cfg, *p))
	for _, want := range []string{"/good can be listed", "/ext/rust looks writable", "/gone is not connected", "/zlast looks writable"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, &out)
		}
	}
}

func TestCheck_HangingProbesBecomeUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		subject string
		hang    func(*Probes, func())
	}{
		"list":     {"scan.roots", func(p *Probes, wait func()) { p.List = func(string) error { wait(); return nil } }},
		"writable": {"data_dir", func(p *Probes, wait func()) { p.Writable = func(string) error { wait(); return nil } }},
		"volume": {"destinations.ext", func(p *Probes, wait func()) {
			p.Volume = func(string) (Volume, error) { wait(); return Volume{}, nil }
		}},
		"resolve": {"destinations.ext.rust_targets", func(p *Probes, wait func()) {
			p.Resolve = func(string) (Location, error) { wait(); return Location{}, nil }
		}},
		"same file": {"move logs", func(p *Probes, wait func()) {
			p.SameFile = func(string, string) (bool, error) { wait(); return true, nil }
		}},
		"full disk access": {"Full Disk Access", func(p *Probes, wait func()) { p.FullDiskAccess = func() error { wait(); return nil } }},
	} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			cfg, p := healthy()
			p.Timeout = 20 * time.Millisecond
			tc.hang(p, func() { <-release })
			start := time.Now()
			findings := check(cfg, *p)
			if took := time.Since(start); took > 2*time.Second {
				t.Errorf("took %v with a limit of %v", took, p.Timeout)
			}
			before := fmt.Sprint(findings)
			// The late answers arrive while the findings are printed, for the race detector to see.
			close(release)
			var out bytes.Buffer
			if code := Report(&out, findings); code != 0 {
				t.Errorf("exit code %d, want 0:\n%s", code, &out)
			}
			time.Sleep(20 * time.Millisecond)
			if after := fmt.Sprint(findings); after != before {
				t.Errorf("a late answer changed the findings:\n%s\n%s", before, after)
			}
			for _, f := range findings {
				if f.Level == Unknown && f.Subject == tc.subject && f.Fix != "" {
					return
				}
			}
			t.Errorf("no unknown finding for %s in\n%s", tc.subject, &out)
		})
	}
}

func TestReport_ExitCodeAndSummary(t *testing.T) {
	for _, tc := range []struct {
		levels  []Level
		code    int
		summary string
	}{
		{[]Level{OK, OK}, 0, "2 ok, 0 warn, 0 fail, 0 unknown"},
		{[]Level{OK, Warn}, 0, "1 ok, 1 warn, 0 fail, 0 unknown"},
		{[]Level{Unknown}, 0, "0 ok, 0 warn, 0 fail, 1 unknown"},
		{[]Level{Fail, OK, Warn, Unknown}, 1, "1 ok, 1 warn, 1 fail, 1 unknown"},
	} {
		var findings []Finding
		for _, l := range tc.levels {
			findings = append(findings, Finding{Level: l, Subject: "thing", Message: "message"})
		}
		var out bytes.Buffer
		if code := Report(&out, findings); code != tc.code {
			t.Errorf("%v: exit code %d, want %d", tc.levels, code, tc.code)
		}
		if !strings.HasSuffix(out.String(), "\n"+tc.summary+"\n") {
			t.Errorf("%v: summary missing in\n%s", tc.levels, &out)
		}
	}
}

func TestRun_UnusableConfigIsTheOnlyFinding(t *testing.T) {
	for name, tc := range map[string]struct{ body, message, fix string }{
		"missing":       {"", "there is no config file at ", "Copy config.example.toml"},
		"doesn't parse": {"data_dir = [", "load config ", "Correct this"},
		"relative path": {"[scan]\nroots = [\"some/dir\"]", "config scan.roots: path must be absolute", "Correct this"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			t.Setenv("DISKMAP_CONFIG", path)
			if tc.body != "" {
				write(t, path, tc.body)
			}
			// No probes, so that any further check would panic.
			var out bytes.Buffer
			if code := Report(&out, findings(Probes{Timeout: time.Minute})); code != 1 {
				t.Errorf("exit code %d, want 1", code)
			}
			if got := out.String(); !strings.HasPrefix(got, "fail     config: "+tc.message) || !strings.Contains(got, tc.fix) ||
				!strings.HasSuffix(got, "0 ok, 0 warn, 1 fail, 0 unknown\n") {
				t.Errorf("unexpected output:\n%s", got)
			}
		})
	}
}

func TestCheck_ScanRootOnAConnectedDrive(t *testing.T) {
	cfg, p := healthy()
	cfg.Scan.Roots = []string{"/Volumes/X/src"}
	setVolume(p, "/Volumes/X/src", func(v *Volume) { v.MountPoint = "/Volumes/X" })
	for _, f := range check(cfg, *p) {
		if f.Level != OK {
			t.Errorf("unexpected finding %+v", f)
		}
	}
}

func TestCheck_UnreadableFolderIsReportedOnce(t *testing.T) {
	cfg, p := healthy()
	p.List = failAt("/scan", syscall.EACCES)
	p.Volume = func(path string) (Volume, error) { return Volume{}, failAt("/scan", syscall.EACCES)(path) }
	n := 0
	for _, f := range check(cfg, *p) {
		if f.Subject == "scan.roots" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d findings for one unreadable folder, want 1", n)
	}
}

// The internal disk is also listed in /Volumes, as a link to the top folder.
func TestCheck_LinkInVolumesIsNotAnUnpluggedDrive(t *testing.T) {
	cfg, p := healthy()
	cfg.Scan.Roots = []string{"/Volumes/Internal/src"}
	p.Resolve = func(path string) (Location, error) {
		return Location{Path: strings.TrimPrefix(path, "/Volumes/Internal"), Device: 1}, nil
	}
	for _, f := range check(cfg, *p) {
		if f.Level != OK {
			t.Errorf("unexpected finding %+v", f)
		}
	}
}

func TestCheck_WrongVolumeIsNotCheckedFurther(t *testing.T) {
	cfg, p := healthy()
	setVolume(p, "/ext", func(v *Volume) { v.UUID = uuidB })
	for _, f := range check(cfg, *p) {
		if strings.HasPrefix(f.Subject, "destinations.ext") && f.Level == OK {
			t.Errorf("ok for the wrong volume: %+v", f)
		}
	}
}

func TestRun_ConfigThatNeverAnswers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("DISKMAP_CONFIG", path)
	if err := syscall.Mkfifo(path, 0o600); err != nil { // opening it waits for a writer
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code := Report(&out, findings(Probes{Timeout: 20 * time.Millisecond})); code != 1 || !strings.Contains(out.String(), "did not answer in time") {
		t.Errorf("exit code %d:\n%s", code, &out)
	}
	// Lets the reader that is still waiting finish.
	if w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		_ = w.Close()
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFindings_MirrorWithoutRoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	write(t, path, "[destinations.nas.mirror]\n'/a' = '/nas/a'")
	t.Setenv("DISKMAP_CONFIG", path)
	got := findings(Probes{Timeout: time.Minute})
	if len(got) != 1 || got[0].Level != Fail || !strings.Contains(got[0].Message, "destinations.nas.mirror: root is not set") {
		t.Errorf("findings %+v", got)
	}
}

func TestCheck_ListsProtectedPaths(t *testing.T) {
	cfg, p := healthy()
	cfg.Protect.Paths = []string{"/keep/a", "/keep/b"}
	p.SameFile = func(a, b string) (bool, error) { return a == b, nil }
	var got []string
	for _, f := range check(cfg, *p) {
		if f.Subject == "protect" && f.Level == OK {
			got = append(got, f.Message)
		}
	}
	if len(got) != 2 || !strings.HasPrefix(got[0], "/keep/a stays") || !strings.HasPrefix(got[1], "/keep/b stays") {
		t.Errorf("protected paths: %q", got)
	}
}

// healthyLinux is healthy as Linux reports it: the drive's UUID can't be read there.
func healthyLinux() (*config.Config, *Probes) {
	cfg, p := healthy()
	p.Linux, p.FullDiskAccess = true, nil
	setVolume(p, "/ext", func(v *Volume) { v.UUID, v.UUIDUnknown, v.FileSystem = "", true, "ext4" })
	return cfg, p
}

func TestCheck_HealthySetupOnLinux(t *testing.T) {
	cfg, p := healthyLinux()
	findings := check(cfg, *p)
	var unknown []string
	for _, f := range findings {
		switch f.Level {
		case OK:
		case Unknown:
			unknown = append(unknown, f.Subject+": "+f.Message)
		default:
			t.Errorf("unexpected finding %+v", f)
		}
	}
	want := []string{
		"Full Disk Access: exists only on macOS, so this check was not run",
		"destinations.ext: /ext is a connected ext4 file system. This system can't tell which drive it is, " +
			"so plan, apply and audit refuse it for now. volume_uuid was not compared",
	}
	if !slices.Equal(unknown, want) || len(findings) != 18 {
		t.Errorf("%d findings, unknown: %q", len(findings), unknown)
	}
	if code := Report(io.Discard, findings); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
}

func TestCheck_EachProblemOnLinux(t *testing.T) {
	const dest, rust = "destinations.ext", "destinations.ext.rust_targets"
	unmounted := func(root, at string) func(*config.Config, *Probes) {
		return func(c *config.Config, p *Probes) {
			setDest(c, func(d *config.Destination) { d.Root, d.RustTargets = root, root+"/rust" })
			setVolume(p, root, func(v *Volume) { v.Mounted, v.MountPoint = false, at })
		}
	}
	for _, tc := range []struct {
		name    string
		change  func(*config.Config, *Probes)
		level   Level
		subject string
		message string
		fix     string
	}{
		{"bind mount", unmounted("/mnt/archive", "/mnt/archive"), Fail, dest, "same file system as the folder above it", "separate drive is mounted"},
		{"the system's own disk", unmounted("/", "/"), Fail, dest, "/ is the top folder of this system", "separate drive is mounted"},
		{"plain folder", unmounted("/mnt/archive", "/"), Fail, dest, "not a connected drive. It only leads to the volume at /", "Mount the drive or share there"},
		{"folder on a mounted drive", unmounted("/mnt/archive/sub", "/mnt/archive"), Fail, dest, "not a connected drive", "on now, which is /mnt/archive."},
		{"root not set", func(c *config.Config, _ *Probes) { setDest(c, func(d *config.Destination) { d.Root = "" }) }, Fail, dest, "root is not set", "/mnt/archive"},
		{"maybe a share, without volume_uuid", func(c *config.Config, p *Probes) {
			setDest(c, func(d *config.Destination) { d.VolumeUUID = "" })
			setVolume(p, "/ext", func(v *Volume) { v.FileSystem, v.Local = "fuse", false })
		}, Unknown, dest, "connected fuse file system, which may be a network share. This system can't tell which drive it is", "needs no change"},
		{"full drive", func(_ *config.Config, p *Probes) { setVolume(p, "/ext", func(v *Volume) { v.Free = 0 }) }, Fail, dest, "is full", "Free up"},
		{"size not reported", func(_ *config.Config, p *Probes) { setVolume(p, "/ext", func(v *Volume) { v.Free, v.Total = 0, 0 }) }, Unknown, dest, "does not report", "df -h"},
		{"read-only drive", func(_ *config.Config, p *Probes) { p.Writable = failAt("/ext", syscall.EROFS) }, Fail, dest, "read-only volume", "system log"},
		{"subvolume inside root", func(_ *config.Config, p *Probes) {
			p.Resolve = func(path string) (Location, error) { return Location{Path: path, Device: uint64(len(path))}, nil }
		}, Fail, rust, "not inside /ext on the same file system", "btrfs subvolume"},
		{"scan root on an unmounted drive", func(c *config.Config, p *Probes) {
			c.Scan.Roots = []string{"/run/media/me/X"}
			setVolume(p, "/run/media/me/X", func(v *Volume) { v.MountPoint = "/run" })
		}, Warn, "scan.roots", "/run/media/me/X exists, but no drive is mounted there. It is on the volume at /run", "If a drive or share belongs there"},
		{"scan root in /media", func(c *config.Config, p *Probes) {
			c.Scan.Roots = []string{"/media/me/X"}
			setVolume(p, "/media/me/X", func(v *Volume) { v.MountPoint = "/" })
		}, Warn, "scan.roots", "/media/me/X exists, but no drive is mounted there", "If a drive or share belongs there"},
		{"data_dir in a plain folder in /mnt", func(c *config.Config, p *Probes) {
			c.DataDir = "/mnt/data"
			setVolume(p, "/mnt/data", func(v *Volume) { v.MountPoint = "/" })
		}, Fail, "data_dir", "/mnt/data exists, but no drive is mounted there", "use one outside /mnt"},
		{"not permitted", func(_ *config.Config, p *Probes) { p.List = failAt("/scan", syscall.EPERM) }, Fail, "scan.roots", "the system blocks access to /scan", "ls -ld"},
		{"permission denied", func(_ *config.Config, p *Probes) { p.List = failAt("/scan", syscall.EACCES) }, Fail, "scan.roots", "file permissions", "ls -ld. A FUSE file system may only let in the user who mounted it."},
		{"not writable", func(_ *config.Config, p *Probes) { p.Writable = failAt("/data", syscall.EACCES) }, Fail, "data_dir", "does not look writable", "ls -ld"},
		{"broken", func(_ *config.Config, p *Probes) { p.List = failAt("/scan", syscall.EIO) }, Fail, "scan.roots", "could not be checked", "terminal"},
		{"no answer", func(_ *config.Config, p *Probes) { p.List = failAt("/scan", errTimeout) }, Unknown, "scan.roots", "did not answer", "share still answers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, p := healthyLinux()
			tc.change(cfg, p)
			found := false
			findings := check(cfg, *p)
			if code := Report(io.Discard, findings); (code == 1) != (tc.level == Fail) {
				t.Errorf("exit code %d for %s", code, tc.level)
			}
			for _, f := range findings {
				for _, word := range []string{"Finder", "/Volumes", "System Settings", "add volume_uuid", "remove volume_uuid"} {
					if strings.Contains(f.Message+f.Fix, word) {
						t.Errorf("%q in %+v", word, f)
					}
				}
				if f.Subject == "scan.roots" && strings.Contains(f.Fix, "outside /mnt") {
					t.Errorf("advice to move a folder that is only read: %+v", f)
				}
				found = found || f.Level == tc.level && f.Subject == tc.subject && strings.Contains(f.Message, tc.message) && strings.Contains(f.Fix, tc.fix)
			}
			if !found {
				t.Errorf("no %s finding for %s with %q and %q in %+v", tc.level, tc.subject, tc.message, tc.fix, findings)
			}
		})
	}
}

// A drive can be mounted at /mnt itself, not only in a folder in it.
func TestCheck_DriveMountedAtMnt(t *testing.T) {
	cfg, p := healthyLinux()
	cfg.Scan.Roots = []string{"/mnt/src"}
	setVolume(p, "/mnt/src", func(v *Volume) { v.MountPoint = "/mnt" })
	for _, f := range check(cfg, *p) {
		if f.Level == Fail || f.Level == Warn {
			t.Errorf("unexpected finding %+v", f)
		}
	}
}

func TestConfigProblem_TimeoutOnLinux(t *testing.T) {
	t.Setenv("DISKMAP_CONFIG", "/conf/config.toml")
	f := configProblem(errTimeout, Probes{Linux: true})
	if !strings.Contains(f.Fix, "share still answers") || strings.Contains(f.Fix, "Finder") {
		t.Errorf("finding %+v", f)
	}
}

func TestMemory_LimitIsShownIfSet(t *testing.T) {
	cfg, p := healthy()
	limits := func() (found []Finding) {
		for _, f := range check(cfg, *p) {
			if f.Subject == "memory.limit" {
				found = append(found, f)
			}
		}
		return found
	}
	if found := limits(); len(found) != 0 {
		t.Errorf("without a limit: %+v", found)
	}
	cfg.Memory.Limit = 4 << 30
	if found := limits(); len(found) != 1 || found[0].Level != OK || !strings.HasPrefix(found[0].Message, "4.0 GiB of Go memory. ") {
		t.Errorf("found %+v", found)
	}
	for limit, want := range map[config.Size]Level{4 << 20: Warn, 16<<20 - 1: Warn, 16 << 20: OK} {
		cfg.Memory.Limit = limit
		if found := limits(); len(found) != 1 || found[0].Level != want || (found[0].Fix != "") != (want == Warn) {
			t.Errorf("%d: found %+v", limit, found)
		}
	}
}
