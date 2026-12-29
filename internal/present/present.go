// Package present finds out what the latest scan of a destination lists of the folders mirrored to it.
// Compare only reads indexes, so it works without the destination. Neither it nor Check is proof of a copy.
package present

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
)

// Note belongs in every result.
const Note = "This is a listing, as old as the two scans, and not a verified copy."

// State says what the scan of the destination has at the path that mirrors a file.
type State string

const (
	Present      State = "present"   // a regular file with the same size and time
	Differing    State = "differing" // something else, and Reason says what
	OnlyInternal State = "only-internal"
	Ambiguous    State = "ambiguous" // several names that differ only in case or Unicode form
	Unknown      State = "unknown"   // the scans don't say enough, and Reason says why
)

// States has all of them, in the order to show them in.
var States = []State{Present, Differing, OnlyInternal, Ambiguous, Unknown}

// Reason explains a state. For Unknown it can also be an index.Reason, that of the folder at the destination.
type Reason string

const (
	Size        Reason = "size"
	Time        Reason = "time"
	SizeAndTime Reason = "size-and-time"
	Kind        Reason = "other-kind"  // not a regular file
	BehindLink  Reason = "behind-link" // a symlink is where a folder should be, and scans don't follow it
	Undated     Reason = "undated"     // same size, but a time is not recorded
)

// Code says what limits the result.
type Code string

const (
	NoScan       Code = "no-destination-scan"
	Unreadable   Code = "destination-scan-unreadable"
	Older        Code = "destination-scan-older"
	Changed      Code = "destination-changed"
	Incomplete   Code = "destination-incomplete"
	NotScanned   Code = "mirror-not-scanned"
	InternalGaps Code = "internal-incomplete"
	Away         Code = "destination-unavailable" // only from Check
)

// Warning has a message that can hold any name, so it isn't safe to print yet.
type Warning struct {
	Code    Code
	Message string
}

// Row is a regular file in a mirrored folder. Copy is what the scan lists at the destination, or for
// Elsewhere the first candidate.
type Row struct {
	Original, Copy         string // full paths as scanned, Copy "" if there is none or several
	Size                   int64
	Modified, CopyModified time.Time // zero if unknown
	CopySize               int64     // only if CopyIsFile
	CopyIsFile             bool
	State                  State
	Reason                 Reason // "" if State says it all
	Candidates             int    // only in Elsewhere
	Side                   Side   // only in Checked, "" if both files are meant
	Why                    string // only in Checked: what is wrong with the file of Side, not safe to print yet
}

// Section has the sums of all files, and the first rows. The files directly in a folder come before
// those in its folders, each sorted by name.
type Section struct {
	Files, Bytes int64
	Rows         []Row
}

// add makes the row only if there is still room for it.
func (s *Section) add(limit int, size int64, row func() Row) {
	s.Files++
	s.Bytes += size
	if limit <= 0 || len(s.Rows) < limit {
		s.Rows = append(s.Rows, row())
	}
}

// Mirror is one mirrored folder. Every regular file in it is in one of the Sections, unless Problem is set.
type Mirror struct {
	From, To string // as in the config
	Problem  Code   // NoScan, Unreadable, Changed, NotScanned or Away if nothing was compared
	Sections map[State]*Section
	// Elsewhere has those of OnlyInternal whose name and size the scan also has at another path below To.
	// Empty files are left out, because they all look the same.
	Elsewhere Section
	Others    int64 // symlinks and special files in From, which are never compared
	Nested    int64 // folders in From that have a mirror of their own, and so are not compared here
	// Gaps and CopyGaps count the folders whose contents the scan of that side lacks, wholly or in part.
	Gaps, CopyGaps int64
	Checked        map[Outcome]*Section // the files that differ by Time again, nil without Check or with a Problem

	keep     bool   // collect pairs
	pairs    []pair // what to read
	copyRoot string // the scanned root that the copy is in
}

// Destination has the mirrors of one destination, sorted by path.
type Destination struct {
	Name, Root string
	Index      string        // the latest scan, "" if there is none
	Scan       index.Summary // of Index
	Mirrors    []Mirror
	Warnings   []Warning
}

// Request says what to compare.
type Request struct {
	Config *config.Config
	Index  string   // the internal index itself, not a link to it
	Names  []string // of destinations in the config
	Limit  int      // rows for each section, or 0 for all

	keep bool // the files to read
}

// Result is the comparison.
type Result struct {
	Internal     index.Summary
	Destinations []Destination
}

// ScanCommand is what to run in a shell to scan a destination.
func ScanCommand(name string) string {
	if strings.Trim(name, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
		name = "'" + strings.ReplaceAll(name, "'", `'\''`) + "'"
	}
	return "diskmap scan --destination " + name
}

// Compare looks up the mirrored folders of the internal index in the latest scan of each destination.
func Compare(ctx context.Context, req Request) (*Result, error) {
	internal, err := index.Open(req.Index)
	if err != nil {
		return nil, err
	}
	defer func() { _ = internal.Close() }() // it was only read
	result := &Result{Internal: internal.Summary()}
	if err := result.Internal.CheckInternal(); err != nil {
		return nil, err
	}
	if !internal.HasModes() {
		return nil, errors.New("the current index doesn't say which entries are regular files, because an import or an earlier diskmap made it. Make a new one with \"diskmap scan\"")
	}
	scans, err := history.List(req.Config.DataDir)
	if err != nil {
		return nil, err
	}
	nested, err := mirrored(ctx, internal, req.Config)
	if err != nil {
		return nil, err
	}
	for _, name := range req.Names {
		conf := req.Config.Destinations[name]
		d := Destination{Name: name, Root: conf.Root}
		for _, from := range slices.Sorted(maps.Keys(conf.Mirror)) {
			d.Mirrors = append(d.Mirrors, Mirror{From: from, To: conf.Mirror[from], keep: req.keep})
		}
		if len(d.Mirrors) == 0 {
			result.Destinations = append(result.Destinations, d)
			continue
		}
		latest := slices.IndexFunc(scans, func(s history.Scan) bool { return s.Err == nil && s.Summary.Destination == name })
		if latest < 0 {
			d.missing(scans)
		} else {
			d.lookForNewer(scans, scans[latest].Path)
			if err := d.compare(ctx, internal, nested, scans[latest].Path, conf, req.Limit); err != nil {
				return nil, err
			}
		}
		result.Destinations = append(result.Destinations, d)
	}
	return result, ctx.Err()
}

func (d *Destination) warn(code Code, format string, args ...any) {
	d.Warnings = append(d.Warnings, Warning{code, fmt.Sprintf(format, args...)})
}

// fail says why none of the mirrors can be compared.
func (d *Destination) fail(code Code, format string, args ...any) {
	for i := range d.Mirrors {
		d.Mirrors[i].Problem = code
	}
	d.warn(code, format, args...)
}

// missing tells a destination that was never scanned from one whose scans may be among the unreadable
// indexes. Such an index doesn't say what it is a scan of.
func (d *Destination) missing(scans []history.Scan) {
	i := slices.IndexFunc(scans, func(s history.Scan) bool { return s.Err != nil })
	if i < 0 {
		d.fail(NoScan, "There is no scan of destination %s yet, so nothing was compared. Make one with: %s", d.Name, ScanCommand(d.Name))
		return
	}
	d.fail(Unreadable, "No scan of destination %s can be read, so nothing was compared. An index that can't be read could be one: %s. To make a new one, run: %s", d.Name, scans[i].Path, ScanCommand(d.Name))
}

// lookForNewer goes by when the scans started, which their names say.
func (d *Destination) lookForNewer(scans []history.Scan, used string) {
	for _, s := range scans {
		if s.Err != nil && index.NameTime(s.Path).After(index.NameTime(used)) {
			d.warn(Unreadable, "An index that is newer than the scan of destination %s used here can't be read, and could be a later scan of it: %s", d.Name, s.Path)
		}
	}
}

// isScanned reports whether the scan is of the destination in the config. A volume keeps its UUID if it
// is mounted somewhere else, and without one only the path tells.
func (d *Destination) isScanned(conf config.Destination) bool {
	root := strings.Join(d.Scan.Roots, ", ")
	scanned, configured := plan.Keys(root), plan.Keys(conf.Root)
	if conf.VolumeUUID != "" && !strings.EqualFold(conf.VolumeUUID, d.Scan.VolumeUUID) {
		d.fail(Changed, "The scan of destination %s is of a volume with the UUID %s, and the config has %s, so nothing was compared. To scan it again, run: %s",
			d.Name, cmp.Or(d.Scan.VolumeUUID, "unknown"), conf.VolumeUUID, ScanCommand(d.Name))
		return false
	}
	// A root inside the other is another folder of the same volume, not the volume mounted elsewhere.
	n := min(len(scanned), len(configured))
	inside := len(scanned) != len(configured) && slices.Equal(scanned[:n], configured[:n])
	if slices.Equal(scanned, configured) || conf.VolumeUUID != "" && !inside {
		return true
	}
	d.fail(Changed, "The scan of destination %s is of %s, and its root in the config is %s, so nothing was compared. If that path goes through a link, write the real path in the config. Otherwise run: %s",
		d.Name, root, conf.Root, ScanCommand(d.Name))
	return false
}

func (d *Destination) compare(ctx context.Context, internal *index.Reader, nested map[int64]bool, path string, conf config.Destination, limit int) error {
	there, err := index.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = there.Close() }() // it was only read
	d.Index, d.Scan = path, there.Summary()
	if d.Scan.FinishedAt.Before(internal.Summary().FinishedAt) {
		d.warn(Older, "The scan of destination %s is older than the internal scan, so it lacks what was copied there since.", d.Name)
	}
	if !d.isScanned(conf) {
		return nil
	}
	for i := range d.Mirrors {
		m := &d.Mirrors[i]
		rel, err := filepath.Rel(conf.Root, m.To)
		if err != nil {
			return err
		}
		if err := newComparer(internal, there, nested, m, limit).run(ctx, rel); err != nil {
			return err
		}
		switch {
		case m.Problem != "":
			d.warn(NotScanned, "The internal scan doesn't cover %s, so nothing in it was compared.", m.From)
			continue
		case m.Gaps > 0:
			d.warn(InternalGaps, "The internal scan lacks contents of %s in %s, which it could not read or left out. They are not in these numbers.", text.Count(m.Gaps, "folder"), m.From)
		}
		if m.CopyGaps > 0 {
			d.warn(Incomplete, "The scan of destination %s lacks contents of %s in %s or on the way to it, which it could not read or left out. Files that belong there are unknown.", d.Name, text.Count(m.CopyGaps, "folder"), m.To)
		}
	}
	return nil
}
