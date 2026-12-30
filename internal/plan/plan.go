// Package plan works out which unused user data could be moved to archive storage, and where to.
// It only looks: nothing is written until Save, and that writes nothing but the plan itself.
package plan

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/walk"
)

const (
	format     = 3 // with an entry to adopt
	copyFormat = 2 // without one, so that an earlier diskmap reads it too
	// Margin is the free space that must be left on a destination.
	Margin = 1 << 30

	maxBeside = 99 // names that are tried beside a taken one
)

// Request says what to plan from.
type Request struct {
	Index    string      // the index itself, not a link to it
	File     fs.FileInfo // the only file to accept at Index, or nil for any
	Home     string      // the user's home folder
	Config   *config.Config
	LastUsed report.LastUsed                         // nil if the system has no such dates
	Volume   func(root string) (mount.Volume, error) // nil for mount.Lookup

	// Freed is what the caller removes before it copies, by the total size of the volume. It counts as free.
	Freed map[uint64]int64

	only     *Entry // the only one to look for, or nil for all
	checking bool   // a saved plan, so only the targets of the entries in adopts are compared
	adopts   map[string]bool
}

// Plan is what could be moved. The fields without a JSON name are only for the preview.
type Plan struct {
	Format       int            `json:"format"` // only of a file, set by Save
	ID           string         `json:"id"`
	Created      time.Time      `json:"created"`
	Index        string         `json:"index"`
	ScanID       string         `json:"scan_id"` // empty if the index is too old to have one
	ScanEnded    time.Time      `json:"scan_ended"`
	Destinations []*Destination `json:"destinations"` // only those of entries
	Entries      []Entry        `json:"entries"`      // to copy. A saved plan also has those of Seen, after them

	// Seen has what is already at its target, by names, kinds, sizes and times. The contents were not compared, so
	// this is a reason not to copy it, and never one to remove an original. Each has Adopt set.
	Seen         []Entry     `json:"-"`
	Undecided    []Candidate `json:"-"`
	Unjudged     int         `json:"-"` // large folders with missing contents or times, which the report can't name
	About        string      `json:"-"` // what the ages refer to
	AsOf         time.Time   `json:"-"` // the time that they are counted up to
	RulesChanged bool        `json:"-"` // the config has other rules than the index, which apply
	RecordNote   string      `json:"-"` // what the record of moves means for the entries, or empty

	lookup func(root string) (mount.Volume, error)
	file   fs.FileInfo // of the index that the plan was made from
	freed  map[uint64]int64
}

// Destination is a drive or share that entries would go to.
type Destination struct {
	Name       string `json:"name"`
	Root       string `json:"root"`
	VolumeUUID string `json:"volume_uuid,omitempty"` // if known

	Problem string `json:"-"` // why nothing is known about the volume, empty if all is well
	Free    int64  `json:"-"`
	Need    int64  `json:"-"` // for its entries, without Margin
	Short   bool   `json:"-"` // the entries don't fit

	expected string // the UUID in the config
	volume   mount.Volume
}

// Kind says what an entry covers.
type Kind string

const (
	Folder Kind = "folder" // with everything below it
	Files  Kind = "files"  // only the regular files directly in the folder
)

// Entry is one move. Its numbers are from the disk, not from the index.
type Entry struct {
	ID              string    `json:"id"` // the same in every plan with this move
	Source          string    `json:"source"`
	DestinationName string    `json:"destination_name"`
	Destination     string    `json:"destination"`
	Kind            Kind      `json:"kind"`
	Files           int64     `json:"files"`
	Folders         int64     `json:"folders"` // below the source
	Links           int64     `json:"links"`   // symlinks
	Logical         int64     `json:"logical_bytes"`
	Allocated       int64     `json:"allocated_bytes"`
	Newest          time.Time `json:"newest"`
	Contents        string    `json:"contents"` // a hash of the names, kinds, sizes and times of everything in it
	Reason          string    `json:"reason"`
	Warnings        []string  `json:"warnings"`
	Adopt           bool      `json:"adopt,omitempty"` // it is at its target already, to be read there and recorded, not copied

	IdleDays int64  `json:"-"`
	Named    int64  `json:"-"` // like Logical, but with every name of a hard link, as in moves.Move
	Needs    int64  `json:"-"` // the room to plan for, at least that of the sizes above
	Dir      int64  `json:"-"` // the folder in the index
	Indexed  string `json:"-"` // its path there, which can be another one for the same folder than Source

	from  source
	names []string // of the files, if Kind is Files
}

// Candidate is a row of the report that a person has to decide on.
type Candidate struct {
	report.Row
	Why     string
	Indexed string // the path in the index, which can be another one for the same folder than Path

	Found *Comparison // with what is at its target, or nil if nothing was compared
}

var errLarge = errors.New("a file over 100 MB was added, removed or replaced since its last use was looked up")

type fileID struct{ dev, ino uint64 }

func idOf(st *unix.Stat_t) fileID { return fileID{uint64(st.Dev), st.Ino} }

type route struct {
	name, target string
	keepsBoth    bool // a folder goes beside what has its name there
}

// reserved is a path that may not be moved, whatever is there when it is checked.
type reserved struct {
	keys []string
	keep
}

// keep says why something may not be moved.
type keep struct {
	what   string
	target bool // nothing may be moved into it either
}

// Keys returns the comparable names on the way to path. Both macOS paths of a file have the same.
func Keys(path string) []string {
	if n := len(index.DataVolume); len(path) > n && path[n] == '/' && strings.EqualFold(path[:n], index.DataVolume) {
		path = path[n:]
	}
	var keys []string
	for name := range strings.SplitSeq(path, "/") {
		if name != "" {
			keys = append(keys, NameKey(name))
		}
	}
	return keys
}

type planner struct {
	Request
	*Plan
	report    *report.Report
	protected map[fileID]keep
	reserved  []reserved              // the same by name, because a file can be replaced or show up later
	ways      []reserved              // what a protected path is read through: it stays, what is in it is free
	routes    map[fileID][]route      // by mirrored folder
	known     map[string]*Destination // by name
}

// Make checks the rows of unused user data on the disk and returns what could be moved. It
// changes nothing, reads no file contents and follows no links in the folders it checks.
func Make(ctx context.Context, req Request) (*Plan, error) {
	return Wait(ctx, func() (*Plan, error) { return prepare(ctx, req) })
}

// Wait returns soon after ctx is cancelled. A call to a lost network share can't be interrupted, so
// work can be left behind and must only read.
func Wait[T any](ctx context.Context, work func() (T, error)) (value T, err error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := work()
		done <- result{value, err}
	}()
	select {
	case r := <-done:
		if ctx.Err() == nil {
			return r.value, r.err
		}
		return value, ctx.Err()
	case <-ctx.Done():
	}
	select {
	case <-done:
	case <-time.After(time.Second):
	}
	return value, ctx.Err()
}

func prepare(ctx context.Context, req Request) (*Plan, error) {
	if req.Volume == nil {
		req.Volume = mount.Lookup
	}
	r, err := report.Open(ctx, report.Request{Path: req.Index, File: req.File, Home: req.Home, Rules: req.Config.Rules, LastUsed: req.LastUsed})
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }() // it was only read
	if req.only != nil {
		r.Only(req.only.Dir, req.only.Kind == Files)
	}
	path, err := filepath.Abs(req.Index)
	if err != nil {
		return nil, err
	}
	p := &planner{Request: req, report: r, protected: map[fileID]keep{}, routes: map[fileID][]route{}, known: map[string]*Destination{},
		Plan: &Plan{ID: rand.Text(), Created: time.Now(), Index: path, ScanID: r.Summary.ID, ScanEnded: r.Summary.FinishedAt,
			Destinations: []*Destination{}, Entries: []Entry{}, About: r.About(), AsOf: r.AsOf, RulesChanged: r.RulesChanged,
			Unjudged: r.Undecided, lookup: req.Volume, file: r.File(), freed: req.Freed}}
	if err := p.loadConfig(); err != nil {
		return nil, err
	}
	for offset := 0; ; offset += index.MaxPage {
		rows, err := r.Page(ctx, report.Unused, offset, index.MaxPage)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			indexed := row.Path
			if err := p.add(ctx, &row); ctx.Err() != nil {
				return nil, ctx.Err()
			} else if errors.Is(err, memlimit.ErrReached) {
				return nil, err
			} else if err != nil {
				c := Candidate{Row: row, Why: err.Error(), Indexed: indexed}
				if t, ok := errors.AsType[*takenError](err); ok {
					c.Found = t.found
				}
				p.Undecided = append(p.Undecided, c)
			}
		}
		if len(rows) < index.MaxPage {
			break
		}
	}
	// A drive can go away or be swapped during the checks.
	if err := p.refresh(ctx); err != nil {
		return nil, err
	}
	p.confirm()
	if err := memlimit.Check(ctx); err != nil {
		return nil, err
	}
	return p.Plan, nil
}

// confirm keeps in Seen only what is on a volume that is still the right one.
func (p *planner) confirm() {
	rest := slices.DeleteFunc(slices.Clone(p.Seen), func(e Entry) bool {
		d := p.known[e.DestinationName]
		if d.Problem == "" {
			return false
		}
		row := e.row()
		row.Dir, row.Allocated = e.Dir, e.Allocated
		p.Undecided = append(p.Undecided, Candidate{Row: row, Why: "its target can't be checked: " + d.Problem, Indexed: e.Indexed})
		return true
	})
	if len(rest) < len(p.Seen) {
		p.keep(slices.Concat(p.Entries, rest))
	}
}

// loadConfig finds out which folders the paths in the config lead to.
func (p *planner) loadConfig() error {
	if err := p.protectAll(p.Config.Scan.Exclude, WhyExcluded, false); err != nil {
		return err
	}
	for _, own := range []struct{ path, what string }{
		{p.Config.Path, "the config file"},
		{filepath.Dir(p.Config.Path), "the folder of the config file"},
		{p.Config.DataDir, "data_dir"},
	} {
		if own.path == "" {
			continue
		}
		if err := p.protect(own.path, keep{what: own.what}); err != nil {
			return err
		}
	}
	// Last, because it is the strictest and the last one counts for a folder that is in several.
	if err := p.protectAll(p.Config.Protect.Paths, WhyProtected, true); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(p.Config.Destinations)) {
		conf := p.Config.Destinations[name]
		for _, from := range slices.Sorted(maps.Keys(conf.Mirror)) {
			_, st, err := resolve(from)
			if walk.Gone(err) || errors.Is(err, errCloud) {
				continue // so nothing in it can be moved
			}
			if err != nil {
				return fmt.Errorf("mirrored folder %s: %w", from, err)
			}
			p.routes[idOf(&st)] = append(p.routes[idOf(&st)], route{name, conf.Mirror[from], conf.KeepsBoth(from)})
		}
	}
	return nil
}

// protectAll protects paths from the config, also where only case or Unicode form differs.
func (p *planner) protectAll(paths []string, why string, target bool) error {
	for _, path := range paths {
		found, err := lookalikes(path)
		if err != nil {
			return fmt.Errorf("%s%s: %w", path, why, err)
		}
		if !slices.Contains(found, path) {
			found = append(found, path)
		}
		for _, path := range found {
			if err := p.protect(path, keep{path + why, target}); err != nil {
				return err
			}
		}
	}
	return nil
}

// protect keeps path, what it leads to and what it is read through out of every entry. It doesn't look
// below a cloud placeholder, which would download it, so where a path leads from there is not kept.
func (p *planner) protect(path string, why keep) error {
	dir, st, err := resolve(filepath.Dir(path))
	var way []string
	to, _, _ := follow(path, &way)
	for _, at := range []string{path, filepath.Join(dir, filepath.Base(path)), to} {
		p.reserved = append(p.reserved, reserved{Keys(at), why})
	}
	for _, at := range way {
		p.ways = append(p.ways, reserved{Keys(at), keep{what: "something on the way to " + why.what}})
	}
	if err == nil && placeholder(&st) {
		err = errCloud
	}
	if err == nil {
		err = lstat(filepath.Join(dir, filepath.Base(path)), &st)
	}
	if err == nil {
		p.protected[idOf(&st)] = why
		_, st, err = resolve(path)
	}
	if err == nil {
		p.protected[idOf(&st)] = why
	} else if !walk.Gone(err) && !errors.Is(err, errCloud) {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// add makes an entry of a row, and gives the row its short path. An error says why it can't.
func (p *planner) add(ctx context.Context, row *report.Row) error {
	if row.Unknown != "" {
		return errors.New("last use unknown: " + report.Reason(row.Unknown))
	}
	const invalid = "its path or target is not valid UTF-8, so a plan can't store it"
	if !utf8.ValidString(row.Path) {
		return errors.New(invalid)
	}
	from, err := p.locate(row.Path, row.FilesOnly)
	if err != nil {
		return err
	}
	indexed := row.Path
	row.Path = from.path
	to, err := p.route(from)
	if err != nil {
		return err
	}
	if !utf8.ValidString(to.target) {
		return errors.New(invalid)
	}
	if config.Within(from.path, to.target) || config.Within(to.target, from.path) {
		return fmt.Errorf("it and its target %s are inside each other", to.target)
	}
	found, err := p.inspect(ctx, from)
	if err != nil {
		return err
	}
	if len(found.large) != row.LastUse.Files || len(found.large) != len(row.LastUse.Checked) {
		return errLarge
	}
	for _, c := range row.LastUse.Checked {
		if !found.large[c] {
			return errLarge
		}
	}
	live := *row
	live.Newest = found.newest
	e := Entry{Source: from.path, DestinationName: to.name, Destination: to.target, Kind: Folder,
		Files: found.files, Folders: found.folders, Links: found.links, Logical: found.logical, Allocated: found.allocated,
		Newest: found.newest, Contents: found.contents.Sum(), Named: found.named, IdleDays: max(0, p.report.AsOf.Unix()-found.newest.Unix()) / (24 * 60 * 60),
		Reason: live.ExplainUse(), Needs: found.needs, Warnings: p.warnings(found), Dir: row.Dir, Indexed: indexed, from: from, names: found.names}
	if row.FilesOnly {
		e.Kind = Files
	}
	err = p.place(ctx, e, found.in)
	if to.keepsBoth && e.Kind == Folder {
		return p.beside(ctx, e, found.in, err)
	}
	return err
}

// place adds e to the plan if it can go to its Destination, or if it is there already. in is what the source holds.
func (p *planner) place(ctx context.Context, e Entry, in map[string][]item) error {
	e.ID = fmt.Sprintf("%x", sha256.Sum256([]byte(string(e.Kind)+"\x00"+e.Source+"\x00"+e.Destination)))[:16]
	for _, other := range p.All() {
		if e.from.overlaps(other.from) {
			return fmt.Errorf("it overlaps with %s", other.Source)
		}
		if e.collides(other) {
			return fmt.Errorf("its target %s collides with that of %s", e.Destination, other.Source)
		}
	}
	if err := p.checkNames(e, e.Destination); err != nil {
		return err
	}
	d := p.destination(e.DestinationName)
	if d.Problem == "" {
		if d.volume.Device == e.from.id.dev {
			return fmt.Errorf(WhySameVolume+"%s", d.Name)
		}
		err := checkTarget(ctx, d, e)
		if t, ok := errors.AsType[*takenError](err); ok && t.folder && (!p.checking || p.adopts[e.ID]) && p.checkWay(e) == nil {
			c, failed := compare(ctx, d, e, in)
			if failed != nil && !errors.Is(failed, errUnclear) {
				return fmt.Errorf("its target can't be checked: %w", failed)
			}
			if c != nil && c.whole() {
				e.Adopt = true
				p.include(d, e)
				return nil
			}
			t.found = c
		}
		if err != nil {
			return err
		}
		if err := p.checkWay(e); err != nil {
			return err
		}
	}
	p.include(d, e)
	return nil
}

// beside tries other names next to the target of e if something else has that, as err from place says. The date in them comes
// from the files, not from the clock, so that a later check of the plan finds the same name.
func (p *planner) beside(ctx context.Context, e Entry, in map[string][]item, err error) error {
	isTaken := func(err error) bool { _, ok := errors.AsType[*takenError](err); return ok }
	at, refused := e.Destination, err
	// The root has no place beside it, and a protected target is no reason to go elsewhere.
	if !isTaken(err) || !config.Within(p.destination(e.DestinationName).Root, filepath.Dir(at)) || p.checkWay(e) != nil {
		return err
	}
	e.Warnings = append(e.Warnings, keptBeside(at))
	name := at + " (diskmap " + e.Newest.UTC().Format(time.DateOnly)
	e.Destination = name + ")"
	for n := 2; ; n++ {
		if err = p.place(ctx, e, in); !isTaken(err) {
			return err
		}
		if n > maxBeside {
			return refused
		}
		e.Destination = fmt.Sprintf("%s %d)", name, n)
	}
}

func (p *Plan) include(d *Destination, e Entry) {
	if !slices.Contains(p.Destinations, d) {
		p.Destinations = append(p.Destinations, d)
	}
	if e.Adopt {
		p.Seen = append(p.Seen, e)
		return
	}
	d.Need = sum(d.Need, e.Needs)
	p.Entries = append(p.Entries, e)
}

func (p *planner) warnings(found tree) []string {
	warnings := []string{}
	if found.hardLinked {
		warnings = append(warnings, WarnHardLinked)
	}
	if found.other > 0 {
		warnings = append(warnings, WarnLeftOut)
	}
	return warnings
}

// route finds the closest mirrored folder and returns the target below its mirror.
func (p *planner) route(from source) (route, error) {
	var best []route
	rel := ""
	for id, below := range from.above {
		found := p.routes[id]
		switch {
		case len(found) == 0 || best != nil && len(below) > len(rel):
		case best != nil && len(below) == len(rel):
			best = slices.Concat(best, found)
		default:
			best, rel = found, below
		}
	}
	switch len(best) {
	case 0:
		return route{}, errors.New(WhyNoMirror)
	case 1:
		return route{best[0].name, filepath.Join(best[0].target, rel), best[0].keepsBoth}, nil
	}
	var targets []string
	for _, r := range best {
		targets = append(targets, filepath.Join(r.target, rel))
	}
	slices.Sort(targets)
	return route{}, fmt.Errorf(WhySeveralMirrors+"%s", strings.Join(targets, ", "))
}

// destination looks up a volume, once for all rows.
func (p *planner) destination(name string) *Destination {
	if d := p.known[name]; d != nil {
		return d
	}
	d := Connect(name, p.Config.Destinations[name], p.lookup)
	p.known[name] = d
	return d
}

// Connect looks up the volume of a destination. Problem says why it can't be used, if so.
func Connect(name string, conf config.Destination, lookup func(root string) (mount.Volume, error)) *Destination {
	d := &Destination{Name: name, Root: conf.Root, expected: conf.VolumeUUID}
	v, err := lookup(d.Root)
	d.update(v, err)
	return d
}

// Recheck returns why the volume that Connect found can't be used any more, or "". The total size isn't
// compared, because that of a share can change during a long scan.
func (d *Destination) Recheck(lookup func(root string) (mount.Volume, error)) string {
	now := Connect(d.Name, config.Destination{Root: d.Root, VolumeUUID: d.expected}, lookup)
	if now.Problem == "" && (now.VolumeUUID != d.VolumeUUID || now.volume.Device != d.volume.Device) {
		return ProblemSwapped
	}
	return now.Problem
}

// Volume is what the last lookup without a Problem found.
func (d *Destination) Volume() mount.Volume { return d.volume }

// update takes what a lookup found. A problem stays, because the targets were not all checked.
func (d *Destination) update(v mount.Volume, err error) {
	known := d.volume.Total != 0
	switch {
	case d.Problem != "":
	case errors.Is(err, fs.ErrNotExist):
		d.Problem = ProblemNotConnected
	case err != nil:
		d.Problem = ProblemUnchecked + err.Error()
	case !v.Mounted:
		d.Problem = ProblemNotMounted
	case v.UUIDUnknown:
		d.Problem = ProblemUUIDUnknown
	case d.expected != "" && v.UUID == "":
		d.Problem = ProblemNoUUID
	case d.expected != "" && !strings.EqualFold(d.expected, v.UUID):
		d.Problem = ProblemOtherVolume + v.UUID
	case known && (v.Device != d.volume.Device || v.UUID != d.volume.UUID || v.Total != d.volume.Total):
		d.Problem = ProblemSwapped
	case v.Total == 0:
		d.Problem = ProblemNoSize
	default:
		d.VolumeUUID, d.volume, d.Free = v.UUID, v, int64(min(v.Free, math.MaxInt64))
	}
}

// refresh looks up all volumes again and finds out what doesn't fit.
func (p *Plan) refresh(ctx context.Context) error {
	type found struct {
		volume mount.Volume
		err    error
	}
	all, err := Wait(ctx, func() ([]found, error) {
		var all []found
		for _, d := range p.Destinations {
			v, err := p.lookup(d.Root)
			all = append(all, found{v, err})
		}
		return all, nil
	})
	if err != nil {
		return err
	}
	for i, d := range p.Destinations {
		d.update(all[i].volume, all[i].err)
	}
	p.fit()
	return nil
}

// fit finds out what doesn't fit, by what the last lookup found.
func (p *Plan) fit() {
	// Volumes of one APFS container, and shares of one pool, share their free space. All that shows
	// is the same total size. A false match asks for too much room, or lets what is freed on one drive hide that
	// another is short, and then the check before the copy stops the run, because that has no Freed.
	need := map[uint64]int64{}
	for _, d := range p.Destinations {
		need[d.volume.Total] = sum(need[d.volume.Total], d.Need)
	}
	for _, d := range p.Destinations {
		// A full drive is no reason against reading what is on it.
		d.Short = d.Problem == "" && len(p.To(d)) > 0 && need[d.volume.Total] > sum(d.Free, p.freed[d.volume.Total])-Margin
	}
}

// Without returns a new plan without some entries. It looks nothing up, which Save does anyway.
func (p *Plan) Without(leaveOut func(Entry) bool) *Plan {
	rest := *p
	rest.ID, rest.Created = rand.Text(), time.Now() // Save names the file by Created
	rest.Destinations = slices.Clone(p.Destinations)
	for i, d := range rest.Destinations {
		own := *d
		rest.Destinations[i] = &own
	}
	rest.keep(slices.DeleteFunc(p.All(), leaveOut))
	rest.fit()
	return &rest
}
