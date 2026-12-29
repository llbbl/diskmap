package present

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
	"github.com/llbbl/diskmap/internal/transfer"
)

// CheckNote belongs in every result of Check, after Note.
const CheckNote = "Only files listed with the same size and another time were read, at both places. Those listed with the same size and time were not read. The same content now is not a verified copy."

// Outcome says what a check found out about a file that both scans list with the same size and another time.
type Outcome string

const (
	SameContent  Outcome = "same-content"
	OtherContent Outcome = "other-content"
	Stale        Outcome = "changed-since-scan" // or while it was read
	Unread       Outcome = "unreadable"
)

// Outcomes has all of them, in the order to show them in.
var Outcomes = []Outcome{SameContent, OtherContent, Stale, Unread}

// Side is the file that an outcome is about.
type Side string

const (
	Original Side = "original"
	Copy     Side = "copy"
)

// CheckRequest says what to compare and then read.
type CheckRequest struct {
	Request
	Volume   func(root string) (mount.Volume, error)
	Start    func(files, bytes int64) // gets what there is to read, at both places together, before any of it is read
	Progress func(n int)              // gets the size of each part that was read
}

// pair is a file whose copy only has another time. There can be millions, so the folders are strings that all files in them share.
type pair struct {
	dir, copyDir   string
	name, copyName string
	size           int64
	mtime          int64 // in seconds, like copyMtime
	copyMtime      int64
}

// Check is like Compare, and also reads the files that differ only by Time, at both places. A destination that
// isn't connected, or doesn't stay so, gets the Problem Away, or if it is the only one, Check fails. It writes nothing.
func Check(ctx context.Context, req CheckRequest) (*Result, error) {
	return plan.Wait(ctx, func() (*Result, error) { return check(ctx, req) })
}

func check(ctx context.Context, req CheckRequest) (*Result, error) {
	unusable := func(d *plan.Destination, why string) error {
		return errors.New(text.Clean(fmt.Sprintf("destination %s at %s can't be checked: %s", d.Name, d.Root, why)))
	}
	drives := map[string]*plan.Destination{}
	for _, name := range req.Names {
		conf := req.Config.Destinations[name]
		if len(conf.Mirror) == 0 {
			continue
		}
		drives[name] = plan.Connect(name, conf, req.Volume)
	}
	req.keep = true
	result, err := Compare(ctx, req.Request)
	if err != nil {
		return nil, err
	}
	var files, bytes int64
	for i := range result.Destinations {
		d := &result.Destinations[i]
		if drive := drives[d.Name]; drive != nil {
			// A config without a UUID takes any drive at the root, but the scan says which one it listed. A scan that Compare already refused keeps its own message.
			if scanned := d.Scan.VolumeUUID; drive.Problem == "" && d.Mirrors[0].Problem != Changed && scanned != "" && !strings.EqualFold(scanned, drive.VolumeUUID) {
				drive.Problem = plan.ProblemOtherVolume + cmp.Or(drive.VolumeUUID, "unknown")
			}
			if drive.Problem != "" && len(drives) == 1 {
				return nil, unusable(drive, drive.Problem)
			} else if drive.Problem != "" {
				d.away(drive.Problem)
			}
		}
		for _, m := range d.Mirrors {
			files += int64(len(m.pairs))
			for _, p := range m.pairs {
				bytes += 2 * p.size
			}
		}
	}
	req.Start(files, bytes)
	buf := make([]byte, 1<<20)
	for i := range result.Destinations {
		d := &result.Destinations[i]
		drive := drives[d.Name]
		if drive == nil || drive.Problem != "" {
			continue
		}
		for i := range d.Mirrors {
			if err := d.Mirrors[i].check(ctx, req, drive, buf); err != nil {
				return nil, err
			}
		}
		// Everything on a drive that was pulled out seems to have changed.
		if problem := drive.Recheck(req.Volume); problem != "" && len(drives) == 1 {
			return nil, unusable(drive, problem)
		} else if problem != "" {
			d.away(problem)
		}
	}
	return result, nil
}

// away drops what was found, because without the drive a listing must not look like the result of a check.
func (d *Destination) away(why string) {
	for i, m := range d.Mirrors {
		d.Mirrors[i] = Mirror{From: m.From, To: m.To}
	}
	d.Warnings = nil
	d.fail(Away, "Destination %s can't be checked, so nothing was compared: %s", d.Name, why)
}

// check only returns the error of ctx, or one about the scans.
func (m *Mirror) check(ctx context.Context, req CheckRequest, drive *plan.Destination, buf []byte) error {
	if m.Problem != "" {
		return nil
	}
	m.Checked = map[Outcome]*Section{}
	for _, o := range Outcomes {
		m.Checked[o] = &Section{}
	}
	for _, p := range m.pairs {
		// A link above the scanned root is new since the scan, so the way is checked from the top.
		here := filepath.Join(p.dir, p.name)
		// The volume can be mounted somewhere else than when it was scanned.
		there, err := filepath.Rel(m.copyRoot, filepath.Join(p.copyDir, p.copyName))
		if err != nil {
			return err
		}
		outcome, side, why := compareContents(ctx, req.Progress, buf,
			transfer.Listed{Root: "/", Path: here[1:], Size: p.size, Mtime: p.mtime},
			transfer.Listed{Root: drive.Root, Path: there, Dev: drive.Volume().Device, Size: p.size, Mtime: p.copyMtime})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m.Checked[outcome].add(req.Limit, p.size, func() Row {
			row := Row{Original: here, Copy: filepath.Join(drive.Root, there), Size: p.size, Modified: time.Unix(p.mtime, 0),
				CopySize: p.size, CopyModified: time.Unix(p.copyMtime, 0), CopyIsFile: true, State: Differing, Reason: Time, Side: side}
			if why != nil {
				row.Why = why.Error()
			}
			return row
		})
	}
	m.pairs = nil
	return nil
}

var open = transfer.Listed.Open // tests replace it to see what is opened

// compareContents reads nothing unless both files are still as they were listed. The side and the error are
// those of the first file with a problem.
func compareContents(ctx context.Context, progress func(int), buf []byte, original, copied transfer.Listed) (Outcome, Side, error) {
	failed := func(side Side, err error) (Outcome, Side, error) {
		if _, changed := errors.AsType[transfer.Changed](err); changed {
			return Stale, side, err
		}
		return Unread, side, err
	}
	here, err := open(original)
	if err != nil {
		return failed(Original, err)
	}
	defer here.Close()
	there, err := open(copied)
	if err != nil {
		return failed(Copy, err)
	}
	defer there.Close()
	var sums [2][sha256.Size]byte
	if sums[0], err = here.Sum(ctx, buf, progress); err != nil {
		return failed(Original, err)
	}
	if sums[1], err = there.Sum(ctx, buf, progress); err != nil {
		return failed(Copy, err)
	}
	if sums[0] != sums[1] {
		return OtherContent, "", nil
	}
	return SameContent, "", nil
}
