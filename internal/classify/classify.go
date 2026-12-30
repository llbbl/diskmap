// Package classify derives folder tags and project activity from an index. It never looks at
// the folders themselves.
package classify

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
)

// Request says what to classify and how.
type Request struct {
	Path  string      // the index itself, not a link to it
	File  fs.FileInfo // the only file to accept at Path, or nil for any
	Home  string      // the user's home folder
	Rules config.Rules
	Now   time.Time
}

// Phase is a step of a classification.
type Phase string

const (
	Reading Phase = "reading" // the folders and files of the index
	Storing Phase = "storing" // the results, in a copy that then replaces the index
)

// Progress is a snapshot of a running classification.
type Progress struct {
	Phase       Phase
	Rows, Total int64 // folders and files read
}

// Result describes a stored classification.
type Result struct {
	index.Classification
	Path                     string
	Projects, Stale, Unknown int                   // Unknown counts projects whose activity is unknown
	Tags                     map[index.TagKind]int // folders of each kind
	Unowned                  int                   // build output without a known project
	Elapsed                  time.Duration
}

// String sums up the result in one line.
func (r Result) String() string {
	return fmt.Sprintf("Classified in %s: %d projects (%d idle for more than %d days, %d with unknown activity), "+
		"%d build folders (%d without a known project), %d tool caches, %d user data folders, %d to review by hand",
		r.Elapsed.Round(time.Millisecond), r.Projects, r.Stale, r.Rules.StaleDays, r.Unknown,
		r.Tags[index.BuildOutput], r.Unowned, r.Tags[index.ToolCache], r.Tags[index.UserData], r.Tags[index.ManualReview])
}

// Command is what to run in a shell to classify the index at path.
func Command(path string) string {
	return "diskmap classify '" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

const progressEvery = 100 * time.Millisecond

// Run classifies one finished index and stores the result in it, replacing an earlier one.
// If it fails or ctx is cancelled, the index stays as it was. It calls progress, unless nil,
// about ten times a second; the work waits for each call.
func Run(ctx context.Context, req Request, progress func(Progress)) (Result, error) {
	start := time.Now()
	r, err := index.OpenFile(req.Path, req.File)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = r.Close() }() // it was only read
	if progress == nil {
		progress = func(Progress) {}
	}

	summary := r.Summary()
	if err := summary.CheckInternal(); err != nil {
		return Result{}, err
	}
	res := Result{Path: req.Path, Classification: index.Classification{EvaluatedAt: req.Now, AsOf: req.Now, Rules: req.Rules}}
	if end := summary.FinishedAt; !end.IsZero() && end.Before(req.Now) {
		res.AsOf = end
	}
	c := newClassifier(req.Home, res.AsOf, summary.Missing != nil)
	c.ended = !summary.FinishedAt.IsZero()
	if err := c.read(ctx, r, summary.Dirs+summary.Files, progress); err != nil {
		return Result{}, fmt.Errorf("read index: %w", err)
	}
	projects, tags := c.classify()
	if err := memlimit.Check(ctx); err != nil { // the last one, because storing has none
		return Result{}, err
	}

	progress(Progress{Storing, summary.Dirs + summary.Files, summary.Dirs + summary.Files})
	if err := r.Classify(ctx, res.Classification, projects, tags); err != nil {
		return Result{}, err
	}
	res.Projects, res.Tags = len(projects), map[index.TagKind]int{}
	for _, p := range projects {
		if p.Unknown != "" {
			res.Unknown++
		} else if res.Classification.Stale(p) {
			res.Stale++
		}
	}
	for _, t := range tags {
		res.Tags[t.Kind]++
		if t.Kind == index.BuildOutput && t.Project == 0 {
			res.Unowned++
		}
	}
	res.Elapsed = time.Since(start)
	return res, nil
}

type flags uint64

const (
	exists flags = 1 << iota

	// From the path.
	homeDir
	aboveHome // the home folder or one above it
	library   // ~/Library or below it
	programs  // a folder with installed programs, such as ~/.vscode, /usr or an app, or below it
	cacheParent
	cacheFiles // the files directly in it are a cache too
	versionsParent
	tooling // the folder of a tool, a toolchain or other data of a tool, or below one
	inHome
	gitDir
	gitLogs
	inGit

	// From what is directly inside.
	hasGit
	gitFile // the .git is a file, as in a submodule or linked worktree
	hasGoMod
	hasPackageJSON
	hasCargo
	hasPyproject
	hasCacheTag
	hasVenvConfig
	hasFiles
	missing  // some or all of its contents
	unlisted // the same, and a .git could be one of them

	// Derived.
	tagged // matched a rule
	inside // below a tagged folder
	whole  // the scan started at the home folder or above it
	project
	gitBelow
	gitGap  // a .git here or below could be missing
	gap     // contents are missing here or below
	unseen  // the same, but only where a file could show activity
	veiled  // a repository here or above could be missing
	mixed   // something below isn't user data
	covered // by a user data tag here or above
)

const (
	foreign   = library | programs | tooling | inGit
	inherited = inHome | foreign
)

type node struct {
	parent int64
	newest int64 // unix seconds, 0 if unknown
	repo   int64 // the closest folder with a .git, 0 if none
	owner  int64 // the closest project, 0 if none
	rule   *rule
	flags  flags
}

func (n *node) has(f flags) bool { return n.flags&f != 0 }

// classifier keeps every folder in memory, but no files.
type classifier struct {
	nodes    []node // by folder ID; 0 is above all roots
	places   map[string]place
	paths    map[int64]string // of the folders that are in places
	evidence map[string]flags
	latest   int64           // later file times are wrong
	targets  map[int64]int64 // times of files named target, by folder
	recorded bool            // whether the index says which contents are missing
	ended    bool            // whether the index says when the scan ended
}

func newClassifier(home string, asOf time.Time, recorded bool) *classifier {
	c := &classifier{nodes: make([]node, 1), places: places(home), paths: map[int64]string{},
		evidence: map[string]flags{}, targets: map[int64]int64{}, latest: asOf.Add(24 * time.Hour).Unix(), recorded: recorded}
	for name, f := range evidenceFiles {
		c.evidence[key(name)] = f
	}
	return c
}

func (c *classifier) read(ctx context.Context, r *index.Reader, total int64, progress func(Progress)) error {
	var rows int64
	var last time.Time
	count := func() error {
		var err error
		if rows%1024 == 0 {
			if time.Since(last) >= progressEvery {
				last = time.Now()
				progress(Progress{Reading, rows, total})
			}
			err = memlimit.Check(ctx)
		}
		rows++
		return err
	}
	if err := r.EachDir(ctx, func(id, parent int64, name string) error {
		if err := count(); err != nil {
			return err
		}
		return c.addDir(id, parent, name)
	}); err != nil {
		return err
	}
	if err := r.EachMissing(ctx, func(dir int64, _ index.Reason, names []string) error {
		if !c.known(dir) {
			return fmt.Errorf("folder %d has missing contents, but isn't in the index", dir)
		}
		c.nodes[dir].flags |= missing
		if names == nil || slices.ContainsFunc(names, func(name string) bool { return key(name) == ".git" }) {
			c.nodes[dir].flags |= unlisted
		}
		return nil
	}); err != nil {
		return err
	}
	names := append(slices.Collect(maps.Keys(evidenceFiles)), "HEAD", "target", "node_modules")
	return r.EachFile(ctx, names, foldCase, func(dir, mtime int64, name string) error {
		if err := count(); err != nil {
			return err
		}
		return c.addFile(dir, mtime, name)
	})
}

func (c *classifier) known(id int64) bool {
	return id > 0 && id < int64(len(c.nodes)) && c.nodes[id].has(exists)
}

func (c *classifier) addDir(id, parent int64, name string) error {
	if id <= parent || parent != 0 && !c.known(parent) {
		return fmt.Errorf("folder %d has an invalid parent %d", id, parent)
	}
	if n := int(id) + 1 - len(c.nodes); n > 0 {
		c.nodes = append(c.nodes, make([]node, n)...)
	}
	var n node
	path := ""
	if parent == 0 {
		path = filepath.Clean(name)
		n = c.root(path)
	} else {
		if above, ok := c.paths[parent]; ok {
			path = filepath.Join(above, name)
		}
		n = c.enter(c.nodes[parent], path, name)
		if n.has(gitDir) {
			c.nodes[parent].flags |= hasGit
		}
	}
	n.parent = parent
	n.flags |= exists
	c.nodes[id] = n
	if _, ok := c.places[key(path)]; ok {
		c.paths[id] = path
	}
	return nil
}

// root goes down to a root through the folders above it, which aren't in the index. The root
// takes the rule of the first one that matches, if its name alone is enough. A part of a toolchain isn't one.
func (c *classifier) root(path string) node {
	at := ""
	if filepath.IsAbs(path) {
		at = "/"
	}
	n := c.enter(node{}, at, "")
	for part := range strings.SplitSeq(strings.Trim(path, "/"), "/") {
		if n.rule != nil && n.rule.evidence == 0 && !n.rule.tooling() {
			break
		}
		at = filepath.Join(at, part)
		n = c.enter(n, at, part)
	}
	return n
}

// enter returns the folder called name inside another one. path is empty if it doesn't matter.
func (c *classifier) enter(from node, path, name string) node {
	n := node{flags: from.flags & inherited}
	if from.has(cacheParent) {
		n.rule = otherCache
	}
	if from.has(versionsParent) {
		if r := c.places[key(filepath.Dir(path))].versions; isVersion(r.name, key(name)) {
			n.rule = r
			n.flags |= tooling
		}
	}
	if p, ok := c.places[key(path)]; ok {
		n.flags |= p.flags
		if p.flags&homeDir != 0 {
			n.flags |= inHome
		}
		if p.rule != nil || p.flags&cacheParent != 0 { // a folder of caches is not one itself
			n.rule = p.rule
		}
	}
	if n.has(homeDir) || key(path) == key(dataVolume) {
		n.flags &^= programs // the data volume is below /System
	}
	if from.has(homeDir) && strings.HasPrefix(name, ".") {
		n.flags |= programs
	}
	name = key(name)
	if strings.HasSuffix(name, ".app") {
		n.flags |= programs
	}
	switch {
	case n.has(inGit): // a branch can be called node_modules
		if from.has(gitDir) && name == "logs" {
			n.flags |= gitLogs
		}
	case name == ".git":
		n.flags |= gitDir | inGit
	case n.rule == nil:
		n.rule = buildRules[name]
	}
	return n
}

func (c *classifier) addFile(dir, mtime int64, name string) error {
	if !c.known(dir) {
		return fmt.Errorf("a file is in folder %d, which isn't in the index", dir)
	}
	n := &c.nodes[dir]
	n.flags |= hasFiles
	if mtime > c.latest {
		mtime = 0
	}
	name = key(name)
	if n.has(inGit) {
		if !n.has(gitLogs) || name != key("HEAD") {
			return nil
		}
	} else if name != "" {
		n.flags |= c.evidence[name]
		switch name {
		case ".git", "node_modules":
			return nil
		case "target":
			c.targets[dir] = mtime
			return nil
		}
	}
	n.newest = later(n.newest, mtime)
	return nil
}

// later returns the later time. 0 means unknown, and times before 1970 are negative.
func later(a, b int64) int64 {
	if a == 0 || b == 0 {
		return a + b
	}
	return max(a, b)
}

// classify relies on every folder having a greater ID than its parent.
func (c *classifier) classify() ([]index.Project, []index.Tag) {
	// A moved Cargo target is a link, and the move is no sign of activity.
	for dir, mtime := range c.targets {
		if n := &c.nodes[dir]; !n.has(hasCargo) {
			n.newest = later(n.newest, mtime)
		}
	}
	for id := len(c.nodes) - 1; id > 0; id-- {
		n := &c.nodes[id]
		if n.has(missing) {
			n.flags |= gap
		}
		if n.has(unlisted) {
			n.flags |= gitGap
		}
		if n.has(hasGit) {
			n.flags |= gitBelow
		}
		c.nodes[n.parent].flags |= n.flags & (gap | gitGap | gitBelow)
	}
	for id := 1; id < len(c.nodes); id++ {
		c.match(int64(id))
	}
	for id := 1; id < len(c.nodes); id++ {
		n := &c.nodes[id]
		n.owner = c.nodes[n.parent].owner
		if n.has(project) {
			n.owner = int64(id)
		}
	}
	for id := len(c.nodes) - 1; id > 0; id-- {
		c.rollUp(&c.nodes[id])
	}
	return c.collect()
}

// match finds tagged folders, repositories and projects. The outermost tagged folder wins,
// and nothing inside it is a project.
func (c *classifier) match(id int64) {
	n := &c.nodes[id]
	p := &c.nodes[n.parent]
	if p.has(tagged | inside) {
		n.flags |= inside
		return
	}
	if r := n.rule; r != nil && !r.tooling() {
		ok := r.evidence == 0 || n.has(r.evidence)
		if r.beside {
			// These names are common, so a repository below, or contents that could hide one, rule it out.
			ok = p.has(r.evidence) && !p.has(aboveHome) && !n.has(gitBelow|gitGap)
		}
		if ok {
			n.flags |= tagged
			return
		}
	}
	n.repo = p.repo
	n.flags |= p.flags & (whole | veiled)
	if n.parent == 0 && n.has(aboveHome) {
		n.flags |= whole
	}
	// A stray package.json or a .git for settings in the home folder would claim everything in
	// it. In ~/Library, toolchains and folders with programs is code that isn't the user's.
	if n.has(aboveHome | foreign) {
		return
	}
	if n.has(unlisted) {
		n.flags |= veiled
	}
	if n.has(hasGit) && (!n.has(gitFile) || p.repo == 0) {
		n.repo = id
	}
	if n.has(markers) {
		if n.repo != 0 {
			c.nodes[n.repo].flags |= project
		} else {
			n.flags |= project
		}
	}
}

func (c *classifier) rollUp(n *node) {
	p := &c.nodes[n.parent]
	if n.has(missing) && (!n.has(inGit) || n.has(gitDir|gitLogs)) {
		n.flags |= unseen
	}
	if n.has(inside) {
		return
	}
	if n.has(tagged | project | library | tooling | mixed | cacheFiles) {
		p.flags |= mixed
	}
	if !n.has(tagged) {
		p.flags |= n.flags & unseen
		p.newest = later(p.newest, n.newest)
	}
}

func (c *classifier) collect() (projects []index.Project, tags []index.Tag) {
	for i := 1; i < len(c.nodes); i++ {
		id, n := int64(i), &c.nodes[i]
		p := &c.nodes[n.parent]
		tag := index.Tag{Dir: id, Incomplete: !c.recorded || n.has(gap)}
		switch {
		case !n.has(exists) || n.has(inside):
		case n.has(tagged), n.rule != nil && n.rule.tooling():
			tag.Kind, tag.Rule = n.rule.kind, n.rule.name
			if tag.Kind == index.BuildOutput {
				tag.Project = p.owner
			}
			tags = append(tags, tag)
		case n.has(project):
			projects = append(projects, c.project(id))
		case n.has(cacheFiles):
			if n.has(hasFiles) {
				tag.Kind, tag.Rule, tag.Incomplete = index.ToolCache, index.OwnFiles, !c.recorded || n.has(missing)
				tags = append(tags, tag)
			}
		case n.owner != 0 || !n.has(inHome) || n.has(library|tooling|inGit):
		case p.has(covered):
			n.flags |= covered
		case !n.has(mixed):
			n.flags |= covered
			tag.Kind, tag.Rule = index.UserData, "folder"
			tags = append(tags, tag)
		case n.has(hasFiles):
			tag.Kind, tag.Rule, tag.Incomplete = index.UserData, index.OwnFiles, !c.recorded || n.has(missing)
			tags = append(tags, tag)
		}
	}
	return projects, tags
}

func (c *classifier) project(id int64) index.Project {
	n := &c.nodes[id]
	p := index.Project{Dir: id}
	for _, k := range projectKinds {
		if n.has(k.marker) {
			p.Kind = k.kind
			break
		}
	}
	owned := n.repo != 0 && !n.has(gitFile) // no repository above can claim it
	switch {
	case !c.recorded || !c.ended:
		p.Unknown = index.NotRecorded
	case n.has(unseen), n.has(veiled) && !owned:
		p.Unknown = index.Incomplete
	case !n.has(whole) && !owned:
		p.Unknown = index.Enclosed
	case n.newest == 0:
		p.Unknown = index.Undated
	default:
		p.LastActivity = time.Unix(n.newest, 0)
	}
	return p
}
