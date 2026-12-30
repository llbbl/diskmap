package doctor

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/plan"
)

const (
	yes = "<integer>1</integer>"
	no  = "<integer>0</integer>"
)

// entry is one dict of the property list. An empty value leaves IsExcluded out.
func entry(path, value string) string {
	var name strings.Builder
	_ = xml.EscapeText(&name, []byte(path))
	if value != "" {
		value = "<key>IsExcluded</key>" + value
	}
	return "\t<dict>\n" + value + "<key>Path</key>\n<string>" + name.String() + "</string></dict>\n"
}

func plist(entries ...string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<array>
` + strings.Join(entries, "") + "</array>\n</plist>\n")
}

// answerNo says for each path that it is not excluded, as the tool does even for a missing one.
func answerNo(_ context.Context, paths []string) ([]byte, error) {
	var entries []string
	for _, path := range paths {
		entries = append(entries, entry(path, no))
	}
	return plist(entries...), nil
}

// record keeps the arguments of each call to p.Excluded.
func record(p *Probes, answer func(context.Context, []string) ([]byte, error)) *[][]string {
	var calls [][]string
	p.Excluded = func(ctx context.Context, paths []string) ([]byte, error) {
		calls = append(calls, slices.Clone(paths))
		return answer(ctx, paths)
	}
	return &calls
}

// backupTree returns a new folder with the given files, and probes that look at the real disk.
func backupTree(t *testing.T, files ...string) (string, Probes) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		write(t, filepath.Join(base, file), "content")
	}
	p := system()
	p.Linux, p.Timeout = false, time.Minute
	p.Excluded = nil // so that a test can't run the real tool
	return base, p
}

func wantBackup(t *testing.T, got Backup, status BackupStatus, reason BackupReason) {
	t.Helper()
	if got.Status != status || got.Reason != reason || (got.Detail == "") != (reason == "") {
		t.Errorf("got %+v, want %s %s", got, status, reason)
	}
}

func TestBackupOf_MixedAnswers(t *testing.T) {
	names := []string{"in", "out", "with space & <mark>", "größe/日本", "two\nlines", "no answer", "no value", "odd", "twice"}
	base, p := backupTree(t, names...)
	var paths []string
	for _, name := range names {
		paths = append(paths, filepath.Join(base, name))
	}
	calls := record(&p, func(context.Context, []string) ([]byte, error) {
		return plist(entry("/home/me/never asked", yes), entry(paths[8], yes), entry(paths[7], "<integer>2</integer>"), entry(paths[6], ""),
			entry(paths[4], no), entry(paths[3], yes), entry(paths[2], no), entry(paths[1], yes), entry(paths[8], no), entry(paths[0], no)), nil
	})
	before := snapshot(t, base)
	got := backupOf(t.Context(), &config.Config{}, append(paths, paths[1]), p)
	if after := snapshot(t, base); !maps.Equal(before, after) {
		t.Errorf("the tree changed\nbefore %v\nafter  %v", before, after)
	}
	for i, want := range []struct {
		status BackupStatus
		reason BackupReason
	}{
		{BackupIncluded, ""}, {BackupExcluded, ""}, {BackupIncluded, ""}, {BackupExcluded, ""}, {BackupIncluded, ""},
		{BackupUnknown, ReasonUnmatched}, {BackupUnknown, ReasonUnmatched}, {BackupUnknown, ReasonUnmatched}, {BackupUnknown, ReasonUnmatched},
		{BackupExcluded, ""},
	} {
		wantBackup(t, got[i], want.status, want.reason)
		if path := append(paths, paths[1])[i]; got[i].Path != path || got[i].Resolved != path {
			t.Errorf("result %d is for %+v, want %s", i, got[i], path)
		}
	}
	if want := slices.Sorted(slices.Values(paths)); len(*calls) != 1 || !slices.Equal((*calls)[0], want) {
		t.Errorf("asked about %q, want each path once", *calls)
	}
}

func TestParseExcluded(t *testing.T) {
	for name, tc := range map[string]struct {
		out  string
		want map[string]BackupStatus
		fail bool
	}{
		"integers":          {string(plist(entry("/a", yes), entry("/b", no))), map[string]BackupStatus{"/a": BackupExcluded, "/b": BackupIncluded}, false},
		"booleans":          {string(plist(entry("/a", "<true/>"), entry("/b", "<false/>"))), map[string]BackupStatus{"/a": BackupExcluded, "/b": BackupIncluded}, false},
		"text as the value": {string(plist(entry("/a", "<string>1</string>"))), map[string]BackupStatus{"/a": BackupUnknown}, false},
		"empty integer":     {string(plist(entry("/a", "<integer/>"))), map[string]BackupStatus{"/a": BackupUnknown}, false},
		"no path":           {string(plist("<dict><key>IsExcluded</key>"+yes+"</dict>", "<string>/a</string>", "<dict/>")), nil, false},
		"key without value": {string(plist("<dict><key>Path</key><string>/a</string><key>IsExcluded</key></dict>")), map[string]BackupStatus{"/a": BackupUnknown}, false},
		"no entries":        {string(plist()), nil, false},
		"repeated answer":   {string(plist("<dict><key>IsExcluded</key>"+yes+"<key>IsExcluded</key>"+no+"<key>Path</key><string>/a</string></dict>", entry("/b", no))), map[string]BackupStatus{"/a": BackupUnknown, "/b": BackupIncluded}, false},
		"repeated path":     {string(plist("<dict><key>Path</key><string>/b</string><key>Path</key><string>/a</string><key>IsExcluded</key>" + no + "</dict>")), map[string]BackupStatus{"/a": BackupUnknown}, false},
		"cut off":           {strings.TrimSuffix(string(plist(entry("/a", no), entry("/b", no))), "</string></dict>\n</array>\n</plist>\n"), map[string]BackupStatus{"/a": BackupIncluded}, true},
		"empty":             {"", nil, true},
		"text":              {"/a is not excluded", nil, true},
		"another document":  {"<html><array>" + entry("/a", no) + "</array></html>", nil, true},
		"not a list":        {"<plist>" + entry("/a", no) + "</plist>", nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseExcluded([]byte(tc.out))
			if !maps.Equal(got, tc.want) || (err != nil) != tc.fail {
				t.Errorf("got %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}

func TestBackupOf_ToolFails(t *testing.T) {
	base, p := backupTree(t, "a", "b")
	paths := []string{filepath.Join(base, "a"), filepath.Join(base, "b")}
	for name, tc := range map[string]struct {
		out    []byte
		err    error
		first  BackupStatus
		reason BackupReason // of the paths without an answer
	}{
		"non-zero exit": {plist(entry(paths[0], no)), errors.New("exit status 64"), BackupUnknown, ReasonToolFailed},
		"absent":        {nil, fs.ErrNotExist, BackupUnknown, ReasonToolFailed},
		"no output":     {nil, nil, BackupUnknown, ReasonToolFailed},
		"cut off":       {[]byte("<plist><array>" + entry(paths[0], no) + "<dict><key>Pa"), nil, BackupIncluded, ReasonToolFailed},
	} {
		t.Run(name, func(t *testing.T) {
			record(&p, func(context.Context, []string) ([]byte, error) { return tc.out, tc.err })
			got := backupOf(t.Context(), &config.Config{}, paths, p)
			if tc.first == BackupIncluded {
				wantBackup(t, got[0], BackupIncluded, "")
			} else {
				wantBackup(t, got[0], BackupUnknown, tc.reason)
			}
			wantBackup(t, got[1], BackupUnknown, tc.reason)
		})
	}
}

func TestBackupOf_ToolTimesOut(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	for name, hang := range map[string]func(context.Context){
		"killed": func(ctx context.Context) { <-ctx.Done() },
		"stuck":  func(context.Context) { <-release },
	} {
		t.Run(name, func(t *testing.T) {
			cfg, p := healthy()
			p.SameFile = func(a, b string) (bool, error) { return a == b, nil }
			p.Timeout = 50 * time.Millisecond
			p.Excluded = func(ctx context.Context, _ []string) ([]byte, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Error("the call has no deadline")
				}
				hang(ctx)
				return nil, errors.New("signal: killed")
			}
			wantBackup(t, backupOf(t.Context(), cfg, []string{"/home/me/a"}, *p)[0], BackupUnknown, ReasonNoAnswer)
		})
	}
}

func TestBackupOf_FailedChunkKeepsTheOthers(t *testing.T) {
	cfg, p := healthy()
	p.SameFile = func(a, b string) (bool, error) { return a == b, nil }
	var paths []string
	for i := range 2*maxExcluded + 50 {
		paths = append(paths, fmt.Sprintf("/home/me/%03d", i))
	}
	calls := record(p, func(ctx context.Context, chunk []string) ([]byte, error) {
		if slices.Contains(chunk, paths[maxExcluded]) {
			return nil, errors.New("exit status 1")
		}
		return answerNo(ctx, chunk)
	})
	for i, b := range backupOf(t.Context(), cfg, paths, *p) {
		if i/maxExcluded == 1 {
			wantBackup(t, b, BackupUnknown, ReasonToolFailed)
		} else {
			wantBackup(t, b, BackupIncluded, "")
		}
	}
	if len(*calls) != 3 || len((*calls)[0]) != 200 || len((*calls)[1]) != 200 || len((*calls)[2]) != 50 {
		t.Errorf("%d calls", len(*calls))
	}
}

func TestBackupOf_NeverAskedAbout(t *testing.T) {
	const good = "/home/me/good"
	for _, tc := range []struct {
		name   string
		path   string
		change func(*config.Config, *Probes)
		reason BackupReason
	}{
		{"missing", "/home/me/a", func(_ *config.Config, p *Probes) {
			p.SameFile = func(a, _ string) (bool, error) { return a == good, nil }
		}, ReasonMissing},
		{"in a file", "/home/me/a", func(_ *config.Config, p *Probes) { failVolume(p, "/home/me/a", syscall.ENOTDIR) }, ReasonMissing},
		{"missing on a connected drive", "/Volumes/X/a", func(_ *config.Config, p *Probes) {
			setVolume(p, "/Volumes/X", func(v *Volume) { v.MountPoint = "/Volumes/X" })
			failVolume(p, "/Volumes/X/a", syscall.ENOENT)
		}, ReasonMissing},
		{"unreadable", "/home/me/a", func(_ *config.Config, p *Probes) {
			p.SameFile = func(a, _ string) (bool, error) { return a == good, failAt("/home/me/a", syscall.EACCES)(a) }
		}, ReasonUnreadable},
		{"no answer", "/home/me/a", func(_ *config.Config, p *Probes) { failVolume(p, "/home/me/a", errTimeout) }, ReasonNoAnswer},
		{"relative", "me/a", nil, ReasonUnreadable},
		{"like an option", "-a", nil, ReasonUnreadable},
		{"control character", "/home/me/a\x01", nil, ReasonUnmatched},
		{"invalid UTF-8", "/home/me/a\xff", nil, ReasonUnmatched},

		{"leftover mount folder", "/Volumes/X", nil, ReasonNotConnected},
		{"in a leftover mount folder", "/Volumes/X/a", nil, ReasonNotConnected},
		{"missing in a leftover mount folder", "/Volumes/X/a", func(_ *config.Config, p *Probes) { failVolume(p, "/Volumes/X/a", syscall.ENOENT) }, ReasonNotConnected},
		{"link to a leftover mount folder", "/home/me/a", leadsTo("/Volumes/X/a"), ReasonNotConnected},

		{"destination gone", "/ext/a", func(_ *config.Config, p *Probes) { failVolume(p, "/ext", syscall.ENOENT) }, ReasonNotConnected},
		{"destination is a plain folder", "/ext/a", func(_ *config.Config, p *Probes) { setVolume(p, "/ext", func(v *Volume) { v.Mounted = false }) }, ReasonNotConnected},
		{"destination is another volume", "/ext/a", func(_ *config.Config, p *Probes) { setVolume(p, "/ext", func(v *Volume) { v.UUID = uuidB }) }, ReasonNotConnected},
		{"destination without an answer", "/ext/a", func(_ *config.Config, p *Probes) { failVolume(p, "/ext", errTimeout) }, ReasonNoAnswer},
		{"destination unreadable", "/ext/a", func(_ *config.Config, p *Probes) { failVolume(p, "/ext", syscall.EIO) }, ReasonUnreadable},
		{"link to another volume", "/home/me/a", func(c *config.Config, p *Probes) {
			leadsTo("/ext/a")(c, p)
			setVolume(p, "/ext", func(v *Volume) { v.UUID = uuidB })
		}, ReasonNotConnected},
		{"link to another volume with another spelling of the root", "/home/me/a", func(_ *config.Config, p *Probes) {
			setVolume(p, "/ext", func(v *Volume) { v.UUID = uuidB })
			p.Resolve = func(path string) (Location, error) {
				return Location{Path: map[string]string{"/ext": "/real", "/home/me/a": "/real/a", good: good}[path]}, nil
			}
		}, ReasonNotConnected},
		{"broken link to a destination that is gone", "/home/me/a", func(_ *config.Config, p *Probes) {
			failVolume(p, "/ext", syscall.ENOENT)
			brokenLink(p, "/ext/a")
		}, ReasonNotConnected},
		{"broken link to a destination without an answer", "/home/me/a", func(_ *config.Config, p *Probes) {
			failVolume(p, "/ext", errTimeout)
			brokenLink(p, "/ext/a")
		}, ReasonNoAnswer},
		{"broken link to a share without an answer", "/home/me/a", func(_ *config.Config, p *Probes) {
			failVolume(p, "/Volumes/X", errTimeout)
			brokenLink(p, "/Volumes/X/a")
		}, ReasonNoAnswer},
		{"link that gives no answer", "/home/me/a", func(_ *config.Config, p *Probes) {
			failVolume(p, "/home/me/a", syscall.ENOENT)
			p.Readlink = func(string) (string, error) { return "", errTimeout }
		}, ReasonNoAnswer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, p := healthy()
			p.SameFile = func(a, b string) (bool, error) { return a == b, nil }
			p.Readlink = func(string) (string, error) { return "", syscall.EINVAL }
			if tc.change != nil {
				tc.change(cfg, p)
			}
			calls := record(p, answerNo)
			got := backupOf(t.Context(), cfg, []string{tc.path, good}, *p)
			wantBackup(t, got[0], BackupUnknown, tc.reason)
			wantBackup(t, got[1], BackupIncluded, "")
			if len(*calls) != 1 || !slices.Equal((*calls)[0], []string{good}) {
				t.Errorf("asked about %q", *calls)
			}
		})
	}
}

func failVolume(p *Probes, at string, err error) {
	before := p.Volume
	p.Volume = func(path string) (Volume, error) {
		if path == at {
			return Volume{}, err
		}
		return before(path)
	}
}

// leadsTo makes /home/me/a a link to target.
func leadsTo(target string) func(*config.Config, *Probes) {
	return func(_ *config.Config, p *Probes) {
		p.Resolve = func(path string) (Location, error) {
			if path == "/home/me/a" {
				path = target
			}
			return Location{Path: path, Device: 1}, nil
		}
	}
}

func TestBackupOf_AsksWhereALinkLeads(t *testing.T) {
	base, p := backupTree(t, "drive/rust/app/file")
	link, target := filepath.Join(base, "target"), filepath.Join(base, "drive", "rust", "app")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Destinations: map[string]config.Destination{"external": {Root: filepath.Join(base, "drive")}}}
	setVolume(&p, filepath.Join(base, "drive"), func(v *Volume) { v.Mounted, v.UUIDUnknown = true, false })
	calls := record(&p, func(_ context.Context, paths []string) ([]byte, error) { return plist(entry(target, yes)), nil })
	got := backupOf(t.Context(), cfg, []string{link}, p)
	if want := (Backup{Path: link, Resolved: target, Status: BackupExcluded}); got[0] != want {
		t.Errorf("got %+v, want %+v", got[0], want)
	}
	if len(*calls) != 1 || !slices.Equal((*calls)[0], []string{target}) {
		t.Errorf("asked about %q", *calls)
	}
}

func TestBackupOf_ChangedDuringTheCall(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(base string, p *Probes) error
		reason BackupReason
	}{
		"removed": {func(base string, _ *Probes) error { return os.Remove(filepath.Join(base, "link")) }, ReasonMissing},
		"link changed": {func(base string, _ *Probes) error {
			link := filepath.Join(base, "link")
			return errors.Join(os.Remove(link), os.Symlink(filepath.Join(base, "b"), link))
		}, ReasonUnmatched},
		"drive unplugged": {func(base string, p *Probes) error {
			failVolume(p, filepath.Join(base, "drive"), fs.ErrNotExist)
			return nil
		}, ReasonNotConnected},
	} {
		t.Run(name, func(t *testing.T) {
			base, p := backupTree(t, "drive/a", "b")
			drive, link := filepath.Join(base, "drive"), filepath.Join(base, "link")
			if err := os.Symlink(filepath.Join(drive, "a"), link); err != nil {
				t.Fatal(err)
			}
			setVolume(&p, drive, func(v *Volume) { v.Mounted, v.UUIDUnknown = true, false })
			live := p
			p.Volume = func(path string) (Volume, error) { return live.Volume(path) }
			record(&p, func(ctx context.Context, paths []string) ([]byte, error) {
				if err := tc.change(base, &live); err != nil {
					return nil, err
				}
				return answerNo(ctx, paths)
			})
			cfg := &config.Config{Destinations: map[string]config.Destination{"external": {Root: drive}}}
			got := backupOf(t.Context(), cfg, []string{link, filepath.Join(base, "b")}, p)
			wantBackup(t, got[0], BackupUnknown, tc.reason)
			wantBackup(t, got[1], BackupIncluded, "")
		})
	}
}

func TestBackupOf_LinuxAsksNothing(t *testing.T) {
	cfg, _ := healthy()
	// No probes, so that any question would panic.
	for _, b := range backupOf(t.Context(), cfg, []string{"/home/me/a", "/mnt/archive"}, Probes{Linux: true}) {
		wantBackup(t, b, BackupUnknown, ReasonNotSupported)
	}
}

func TestBackupOf_Cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg, p := healthy()
	calls := record(p, answerNo)
	wantBackup(t, backupOf(ctx, cfg, []string{"/home/me/a"}, *p)[0], BackupUnknown, ReasonNoAnswer)
	if len(*calls) != 0 {
		t.Errorf("asked about %q", *calls)
	}
}

func TestExcludedCommand(t *testing.T) {
	cmd := excludedCommand(t.Context(), []string{"/home/me/a b", "/mnt/archive"})
	if want := []string{"/usr/bin/tmutil", "isexcluded", "-X", "/home/me/a b", "/mnt/archive"}; cmd.Path != want[0] || !slices.Equal(cmd.Args, want) {
		t.Errorf("runs %s with %q", cmd.Path, cmd.Args)
	}
	if cmd.WaitDelay == 0 {
		t.Error("a killed run could still wait for its output")
	}
}

// brokenLink makes /home/me/a a link to target, which is missing.
func brokenLink(p *Probes, target string) {
	failVolume(p, "/home/me/a", syscall.ENOENT)
	p.Readlink = func(path string) (string, error) {
		if path == "/home/me/a" {
			return target, nil
		}
		return "", syscall.EINVAL
	}
}

// The tool can look while the folder is missing, and would then say that it is not excluded.
func TestBackupOf_RebuiltFolder(t *testing.T) {
	base, p := backupTree(t, "build/file", "new/file", "same/file")
	build, same := filepath.Join(base, "build"), filepath.Join(base, "same")
	record(&p, func(ctx context.Context, paths []string) ([]byte, error) {
		// Both folders exist at once, so that the new one can't get the inode of the old one.
		if err := errors.Join(os.Rename(build, filepath.Join(base, "old")), os.Rename(filepath.Join(base, "new"), build)); err != nil {
			return nil, err
		}
		return answerNo(ctx, paths)
	})
	got := backupOf(t.Context(), &config.Config{}, []string{build, same}, p)
	wantBackup(t, got[0], BackupUnknown, ReasonUnmatched)
	wantBackup(t, got[1], BackupIncluded, "")
}

func TestBackupOf_AnotherDriveAtTheSamePath(t *testing.T) {
	cfg, p := healthy()
	p.SameFile = func(a, b string) (bool, error) { return a == b, nil }
	at := Location{Path: "/ext/a", Device: 1, Inode: 2}
	p.Resolve = func(path string) (Location, error) {
		if path == "/ext/a" {
			return at, nil
		}
		return Location{Path: path}, nil
	}
	record(p, func(ctx context.Context, paths []string) ([]byte, error) {
		at.Device = 3
		return answerNo(ctx, paths)
	})
	got := backupOf(t.Context(), cfg, []string{"/ext/a", "/home/me/a"}, *p)
	wantBackup(t, got[0], BackupUnknown, ReasonUnmatched)
	wantBackup(t, got[1], BackupIncluded, "")
}

func TestBackupOf_FileWithTwoNames(t *testing.T) {
	base, p := backupTree(t, "a", "b", "folder/sub/file")
	if err := os.Link(filepath.Join(base, "a"), filepath.Join(base, "folder", "other")); err != nil {
		t.Fatal(err)
	}
	calls := record(&p, answerNo)
	b, folder := filepath.Join(base, "b"), filepath.Join(base, "folder")
	got := backupOf(t.Context(), &config.Config{}, []string{filepath.Join(base, "a"), b, folder}, p)
	wantBackup(t, got[0], BackupUnknown, ReasonUnmatched)
	wantBackup(t, got[1], BackupIncluded, "")
	wantBackup(t, got[2], BackupIncluded, "") // the links of a folder are not names
	if !strings.Contains(got[0].Detail, "other names") || len(*calls) != 1 || !slices.Equal((*calls)[0], []string{b, folder}) {
		t.Errorf("detail %q, asked about %q", got[0].Detail, *calls)
	}
}

func TestBackupOf_DriveThatCannotBeRecognized(t *testing.T) {
	for detail, change := range map[string]func(*Volume){
		plan.ProblemNoUUID: func(v *Volume) { v.UUID = "" },
		plan.ProblemNoSize: func(v *Volume) { v.Total = 0 },
	} {
		cfg, p := healthy()
		setVolume(p, "/ext", change)
		got := backupOf(t.Context(), cfg, []string{"/ext/a"}, *p)
		wantBackup(t, got[0], BackupUnknown, ReasonNoAnswer)
		if !strings.HasSuffix(got[0].Detail, detail) {
			t.Errorf("detail %q, want %q", got[0].Detail, detail)
		}
	}
}

// slow makes each look at a volume that dead picks take the whole time limit, and counts those looks.
func slow(p *Probes, dead func(path string) bool) *int {
	count := 0
	before := p.Volume
	p.SameFile = func(a, b string) (bool, error) { return a == b, nil }
	p.Volume = func(path string) (Volume, error) {
		if dead(path) {
			count++
			return Volume{}, errTimeout
		}
		return before(path)
	}
	return &count
}

func TestBackupOf_DeadShareIsLookedAtOnce(t *testing.T) {
	for name, folder := range map[string]string{"destination": "/ext", "other share": "/Volumes/X"} {
		t.Run(name, func(t *testing.T) {
			cfg, p := healthy()
			count := slow(p, func(path string) bool { return strings.HasPrefix(path, folder) })
			record(p, answerNo)
			var paths []string
			for i := range 100 {
				paths = append(paths, fmt.Sprintf("%s/sub/%d", folder, i))
			}
			got := backupOf(t.Context(), cfg, append(paths, "/home/me/good"), *p)
			for _, b := range got[:100] {
				wantBackup(t, b, BackupUnknown, ReasonNoAnswer)
			}
			wantBackup(t, got[100], BackupIncluded, "")
			if *count != 1 {
				t.Errorf("waited %d times, want once", *count)
			}
		})
	}
}

func TestBackupOf_StopsAfterTooManySilentLinks(t *testing.T) {
	cfg, p := healthy()
	count := slow(p, func(path string) bool { return strings.HasPrefix(path, "/home/me/link") })
	record(p, answerNo)
	paths := []string{"/home/me/good"}
	for i := range 100 {
		paths = append(paths, fmt.Sprintf("/home/me/link%d", i))
	}
	got := backupOf(t.Context(), cfg, append(paths, "/home/me/late"), *p)
	wantBackup(t, got[0], BackupIncluded, "") // also after the second look
	for _, b := range got[1:] {
		wantBackup(t, b, BackupUnknown, ReasonNoAnswer)
	}
	if *count != maxSilent {
		t.Errorf("waited %d times, want %d", *count, maxSilent)
	}
}

func TestBackupOf_CancelStopsTheTool(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg, p := healthy()
	p.SameFile = func(a, b string) (bool, error) { return a == b, nil }
	p.Excluded = func(run context.Context, _ []string) ([]byte, error) {
		cancel()
		select {
		case <-run.Done():
		case <-time.After(10 * time.Second):
			t.Error("the run went on after the cancel")
		}
		return nil, errors.New("signal: killed")
	}
	wantBackup(t, backupOf(ctx, cfg, []string{"/home/me/a"}, *p)[0], BackupUnknown, ReasonNoAnswer)
}
