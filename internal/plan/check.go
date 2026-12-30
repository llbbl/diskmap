package plan

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

// maxFile is far more than a plan can need, because the report names at most a few hundred files.
const maxFile = 16 << 20

const makeNew = "Make a new plan with: diskmap plan --save"

// File is a saved plan. Anyone could have edited it, so all it is good for is Check.
type File struct {
	Hash string // SHA-256 of the file
	Code string // the start of Hash, which approves exactly these bytes
	plan Plan
}

// Refused has every reason why a saved plan no longer holds. Like the text of a plan, they can
// hold names from the disk or the file.
type Refused []string

func (r Refused) Error() string { return strings.Join(r, "\n") }

// Read reads a saved plan, but checks only its form.
func Read(ctx context.Context, path string) (*File, error) {
	f, err := Wait(ctx, func() (*File, error) { return read(path) })
	if err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("%s can't be used as a plan: %w", path, err)
	}
	return f, err
}

func read(path string) (*File, error) {
	// Without O_NONBLOCK, opening a pipe would wait for a writer.
	in, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, errors.New("it is a link, not the file itself")
	} else if err != nil {
		return nil, err
	}
	defer func() { _ = in.Close() }() // it was only read
	if st, err := in.Stat(); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(in, maxFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxFile {
		return nil, fmt.Errorf("it is larger than %s", text.Size(maxFile))
	}

	// Another format can have other fields, so its number comes first.
	var made struct {
		Format int `json:"format"`
	}
	if err := json.Unmarshal(data, &made); err != nil {
		return nil, err
	}
	switch {
	case made.Format > format:
		return nil, fmt.Errorf("it has format %d, from a newer diskmap. This one reads formats %d and %d", made.Format, copyFormat, format)
	case made.Format < copyFormat:
		return nil, fmt.Errorf("it has format %d, and this diskmap reads formats %d and %d. %s", made.Format, copyFormat, format, makeNew)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(data))
	f := &File{Hash: hash, Code: hash[:12]}
	if err := json.Unmarshal(data, &f.plan, json.RejectUnknownMembers(true)); err != nil {
		return nil, err
	}

	if len(f.plan.Entries) == 0 {
		return nil, errors.New("it has no entries")
	}
	seen := map[string]bool{}
	for _, e := range f.plan.Entries {
		if seen[e.ID] {
			return nil, fmt.Errorf("it has two entries with the ID %s", e.ID)
		}
		seen[e.ID] = true
		if e.Adopt && made.Format != format {
			return nil, fmt.Errorf("it has format %d, which can't have an entry to record. %s", made.Format, makeNew)
		}
	}
	clear(seen)
	for _, d := range f.plan.Destinations {
		if d == nil {
			return nil, errors.New("it has an empty destination")
		}
		if seen[d.Name] {
			return nil, fmt.Errorf("it has two destinations with the name %s", d.Name)
		}
		seen[d.Name] = true
	}
	return f, nil
}

// Entries returns the entries as they are in the file, which only Check can confirm.
func (f *File) Entries() []Entry { return slices.Clone(f.plan.Entries) }

// Without returns the file without some entries, but still with the code that approved all of them.
func (f *File) Without(leaveOut func(Entry) bool) *File {
	rest := *f
	rest.plan.Entries = slices.DeleteFunc(f.Entries(), leaveOut)
	return &rest
}

// CheckEntry checks one entry of a plan that Check returned again, in full, but without the time that
// it takes to look at all others.
func (f *File) CheckEntry(ctx context.Context, req Request, e Entry) (*Plan, error) {
	req.only = &e
	return f.Without(func(o Entry) bool { return o.ID != e.ID }).Check(ctx, req)
}

// Check makes the plan again, from the index that the file names, and returns the part of the new
// plan that the file selects. Any selection is fine, whatever was in the file when it was saved,
// but the error is Refused if an entry isn't exactly the one in the new plan.
func (f *File) Check(ctx context.Context, req Request) (*Plan, error) {
	old := &f.plan
	if path, err := filepath.Abs(old.Index); err != nil || path != old.Index {
		return nil, Refused{"The path of its index was changed to " + old.Index + ". " + makeNew}
	}
	req.Index, req.File, req.checking, req.adopts = old.Index, nil, true, map[string]bool{}
	for _, e := range old.Entries {
		if e.Adopt {
			req.adopts[e.ID] = true
		}
	}
	made, err := Make(ctx, req)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, index.ErrUnreadable), errors.Is(err, index.ErrIncompatible), errors.Is(err, index.ErrUnclassified):
		return nil, Refused{fmt.Sprintf("Its index is gone or was replaced: %v. %s", err, makeNew)}
	case err != nil:
		return nil, err
	case made.ScanID != old.ScanID, !made.ScanEnded.Equal(old.ScanEnded):
		return nil, Refused{"Its index now has another scan: " + old.Index + ". " + makeNew}
	}

	var why Refused
	var kept []Entry
	for _, e := range old.Entries {
		now, reason := made.find(e)
		if slices.ContainsFunc(made.Destinations, func(d *Destination) bool { return d.Name == now.DestinationName && d.Problem != "" }) {
			now.Adopt = e.Adopt // nothing is known about its target, and complete refuses the plan for that
			if slices.Contains(e.Warnings, keptBeside(now.Destination)) {
				now.ID, now.Destination, now.Warnings = e.ID, e.Destination, e.Warnings
			}
		}
		if reason == "" {
			reason = e.changes(now)
		}
		if reason != "" {
			why = append(why, e.Place(req.Home)+": "+reason)
		} else {
			kept = append(kept, now)
		}
	}
	made.keep(kept)
	made.Undecided, made.Unjudged = nil, 0
	if len(kept) > 0 {
		if err = made.complete(ctx); err == nil {
			// Again, because the checks can take long enough for another scan to replace it.
			if err := index.CheckFile(made.Index, made.file); err != nil {
				return nil, Refused{fmt.Sprintf("%v. %s", err, makeNew)}
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	for _, d := range made.Destinations {
		i := slices.IndexFunc(old.Destinations, func(o *Destination) bool { return o.Name == d.Name })
		switch {
		case i < 0:
			why = append(why, "The file doesn't have the destination "+d.Name+" of its entries")
		case old.Destinations[i].Root != d.Root:
			why = append(why, fmt.Sprintf("Destination %s is now at %s, not at %s", d.Name, d.Root, old.Destinations[i].Root))
		case d.Problem == "" && old.Destinations[i].VolumeUUID != d.VolumeUUID:
			why = append(why, fmt.Sprintf("Destination %s is now the volume with the UUID %q, not %q", d.Name, d.VolumeUUID, old.Destinations[i].VolumeUUID))
		}
	}
	if err != nil {
		why = append(why, err.Error())
	}
	if len(why) > 0 {
		return nil, append(why, makeNew)
	}
	return made, nil
}

// find returns the entry that e is now, or why there is none.
func (p *Plan) find(e Entry) (now Entry, why string) {
	for _, same := range []func(Entry) bool{
		func(o Entry) bool { return o.ID == e.ID },
		func(o Entry) bool { return o.Source == e.Source }, // the ID depends on the target
	} {
		all := p.All()
		if i := slices.IndexFunc(all, same); i >= 0 {
			return all[i], ""
		}
	}
	for _, c := range p.Undecided {
		// A folder that could not be checked can still have the longer one of its two paths.
		if c.FilesOnly == (e.Kind == Files) && (c.Path == e.Source || c.Path == filepath.Join(index.DataVolume, e.Source)) {
			return now, "it is not in a plan made now: " + c.Why
		}
	}
	return now, "it is not in a plan made now, because the report doesn't list it as unused"
}

// changes says what differs in the saved fields, or nothing. The reason isn't compared: it is only
// text, and its local dates change with the time zone.
func (e Entry) changes(now Entry) string {
	var all []string
	differs := func(yes bool, what string) {
		if yes {
			all = append(all, what)
		}
	}
	differs(e.Source != now.Source, "its source is now "+now.Source)
	differs(e.Destination != now.Destination || e.DestinationName != now.DestinationName,
		fmt.Sprintf("its target is now %s on %s", now.Destination, now.DestinationName))
	differs(e.Kind != now.Kind, fmt.Sprintf("its kind is now %q", now.Kind))
	differs(e.Adopt && !now.Adopt, "it is no longer at its target, so it can't be recorded there")
	differs(!e.Adopt && now.Adopt, "it is at its target by now, so it can't be copied there")
	differs(e.Files != now.Files || e.Folders != now.Folders || e.Links != now.Links || e.Logical != now.Logical ||
		e.Allocated != now.Allocated || !e.Newest.Equal(now.Newest), fmt.Sprintf("its files changed, and are now %s, %s and %s with %s, %s allocated, the newest from %s",
		text.Count(now.Files, "file"), text.Count(now.Folders, "folder"), text.Count(now.Links, "link"),
		text.Size(now.Logical), text.Size(now.Allocated), now.Newest.Format("2006-01-02 15:04:05")))
	differs(len(all) == 0 && e.Contents != now.Contents, "its files changed: some have another name, size or time")
	differs(!slices.Equal(e.Warnings, now.Warnings), "its warnings changed")
	differs(len(all) == 0 && e.ID != now.ID, "its ID is now "+now.ID)
	return strings.Join(all, "; ")
}

// keep leaves only these entries of the plan, with the destinations that they need.
func (p *Plan) keep(entries []Entry) {
	known := p.Destinations
	p.Entries, p.Seen, p.Destinations = nil, nil, nil
	for _, d := range known {
		d.Need = 0
	}
	for _, e := range entries {
		i := slices.IndexFunc(known, func(d *Destination) bool { return d.Name == e.DestinationName })
		p.include(known[i], e)
	}
}
