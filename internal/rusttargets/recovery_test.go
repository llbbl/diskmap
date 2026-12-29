package rusttargets

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/config"
)

// recoveryShard enables the extended suite and picks a part of it, for example "2/6".
const recoveryShard = "DISKMAP_RECOVERY_SHARD"

const recoverySeeds = 600

type point struct {
	step string
	n    int
}

func (p point) String() string {
	if p.step == "" {
		return "end"
	}
	return fmt.Sprintf("%s-%d", p.step, p.n)
}

// The last point is not a step: it stands for a crash while the original is being removed.
var points = []point{
	{"renamed", 1}, {"file", 2}, {"copied", 1},
	{"placed", 1}, {"linked", 1}, {"logged", 1}, {"logged", 2}, {"removal", 1},
}

// round is one run of the tool. Mutations are names from the table below, joined by "+".
type round struct {
	before string // applied before the run
	at     point  // where the run is interrupted
	live   string // applied there while the run goes on; without it the run dies there
}

type recoveryCase struct {
	name   string
	rounds []round
	random bool
}

type recovery struct {
	*fixture
	dir, target, old, entry string
	outside                 string // where mutations redirect paths to, beyond the drive

	original map[string]string // the target folder before the first run
	partial  string            // ID of the original once its removal has begun
	seen     map[string]bool   // content that has been anywhere but in staging
	dropped  map[string]bool   // content that a mutation overwrote or deleted in the original
	history  []string
	applied  map[string]int // shared by all cases of a shard
	mutated  bool
	done     bool
	fresh    int
}

// Each mutation reports whether it could be applied. What the tool must do afterwards is in check;
// the ones that destroy data or records themselves have a comment with the outcome that is expected.
var mutations = map[string]func(r *recovery) bool{
	// The older version of a file changed in the original may go: the user replaced it.
	"src-append": func(r *recovery) bool {
		return r.drop("debug/unique") && r.extend(filepath.Join(r.source(), "debug/unique"))
	},
	"src-delete": func(r *recovery) bool {
		return r.drop("debug/unique") && r.remove(filepath.Join(r.source(), "debug/unique"))
	},
	"src-add": func(r *recovery) bool {
		return isDir(r.source()) && r.create(filepath.Join(r.source(), "debug", r.unique("added")))
	},
	"src-chmod": func(r *recovery) bool { return os.Chmod(filepath.Join(r.source(), "debug"), removalMode) == nil },
	// Any copy left is now the only one, so even a staged one must stay, and no move may succeed.
	"src-gone": func(r *recovery) bool { return r.remove(r.source()) },
	"src-replaced": func(r *recovery) bool {
		return r.remove(r.source()) && r.create(filepath.Join(r.old, "CACHEDIR.TAG"))
	},
	"src-back": func(r *recovery) bool { return !exists(r.target) && os.Rename(r.old, r.target) == nil },

	// If the original lacks the file already, no move may succeed.
	"copy-delete":     func(r *recovery) bool { return r.remove(filepath.Join(r.copied(), "debug/unique")) },
	"copy-delete-tag": func(r *recovery) bool { return r.remove(filepath.Join(r.copied(), "CACHEDIR.TAG")) },
	"copy-gone":       func(r *recovery) bool { return isDir(r.copied()) && r.remove(r.copied()) },
	"copy-append":     func(r *recovery) bool { return r.extend(filepath.Join(r.copied(), "debug/unique")) },
	"copy-add": func(r *recovery) bool {
		return isDir(r.copied()) && r.create(filepath.Join(r.copied(), "release", r.unique("new")))
	},
	"copy-other": func(r *recovery) bool {
		dir := r.copied()
		return isDir(dir) && r.remove(dir) && r.create(filepath.Join(dir, "CACHEDIR.TAG"))
	},
	"copy-is-link": func(r *recovery) bool {
		dir := r.copied()
		return isDir(dir) && r.remove(dir) && os.Symlink(r.old, dir) == nil
	},
	"copy-has-link": func(r *recovery) bool {
		dir := filepath.Join(r.copied(), "debug")
		return isDir(dir) && r.remove(dir) && os.Symlink(filepath.Join(r.old, "debug"), dir) == nil
	},

	"entry-gone":    func(r *recovery) bool { return r.remove(r.entry) },
	"entry-extra":   func(r *recovery) bool { return isDir(r.entry) && r.create(filepath.Join(r.entry, "notes")) },
	"owner-missing": func(r *recovery) bool { return r.remove(filepath.Join(r.entry, ownerFile)) },
	"owner-empty":   func(r *recovery) bool { return os.Truncate(filepath.Join(r.entry, ownerFile), 0) == nil },
	"owner-extra":   func(r *recovery) bool { return r.extend(filepath.Join(r.entry, ownerFile)) },
	"owner-other":   func(r *recovery) bool { return r.own(owner{"/other/target", "1-1"}) },
	"owner-earlier": func(r *recovery) bool { return r.own(owner{r.target, "1-1"}) },
	"entry-outside": func(r *recovery) bool {
		return r.redirect(r.entry) && r.create(filepath.Join(r.outside, stagedData, "precious"))
	},
	"staging-outside": func(r *recovery) bool {
		return r.redirect(filepath.Dir(r.entry)) && r.create(filepath.Join(r.outside, filepath.Base(r.entry), stagedData, "precious"))
	},
	"data-outside": func(r *recovery) bool {
		return r.redirect(filepath.Join(r.entry, stagedData)) && r.create(filepath.Join(r.outside, "precious"))
	},
	"rust-outside": func(r *recovery) bool { return r.redirect(r.dest.RustTargets) },
	"rust-inside": func(r *recovery) bool {
		in := filepath.Join(r.ext, "inside")
		return isDir(r.dest.RustTargets) && os.Rename(r.dest.RustTargets, in) == nil && os.Symlink(in, r.dest.RustTargets) == nil
	},
	"rust-gone": func(r *recovery) bool { return r.remove(r.dest.RustTargets) },

	// A lost log must be written again before a move succeeds, unless the run had already written it.
	"log0-gone": func(r *recovery) bool { return r.remove(r.logs[0]) },
	"log1-gone": func(r *recovery) bool { return r.remove(r.logs[1]) },
	"log0-cut":  func(r *recovery) bool { return r.cut(r.logs[0]) },
	"log1-cut":  func(r *recovery) bool { return r.cut(r.logs[1]) },
	"logs-same": func(r *recovery) bool { return r.remove(r.logs[1]) && os.Symlink(r.logs[0], r.logs[1]) == nil },
	"logs-forged": func(r *recovery) bool {
		own, err := ownerOf(r.target, r.source())
		if err != nil {
			return false
		}
		rec := record{ID: own.ID, Source: r.target, Dest: r.final(), Files: 99, Bytes: 99}
		found, err := r.findMove(rec.ID, rec.Dest)
		return found == nil && err == nil && ensureLogged(r.logs[0], rec) == nil && ensureLogged(r.logs[1], rec) == nil
	},

	"link-gone": func(r *recovery) bool { return r.unlink() },
	"link-other": func(r *recovery) bool {
		other := filepath.Join(r.dest.RustTargets, "other")
		r.unlink()
		return !exists(r.target) && r.create(filepath.Join(other, "CACHEDIR.TAG")) && os.Symlink(other, r.target) == nil
	},
	"link-outside": func(r *recovery) bool {
		r.unlink()
		return !exists(r.target) && r.create(filepath.Join(r.outside, "file")) && os.Symlink(r.outside, r.target) == nil
	},
	"target-rebuilt": func(r *recovery) bool {
		r.unlink()
		return !exists(r.target) && r.create(filepath.Join(r.target, "CACHEDIR.TAG"))
	},
	"target-empty": func(r *recovery) bool {
		r.unlink()
		return !exists(r.target) && os.Mkdir(r.target, 0o755) == nil
	},

	"project-renamed": func(r *recovery) bool {
		dir := r.dir + "2"
		if exists(dir) || os.Rename(r.dir, dir) != nil {
			return false
		}
		r.dir = dir
		r.target, r.old = paths(dir)
		return true
	},
	"namesake": func(r *recovery) bool {
		if exists(filepath.Join(r.src, "zz")) {
			return false
		}
		r.project("zz/app")
		r.repo("zz/app")
		return true
	},
	"excluded": func(r *recovery) bool { r.exclude = []string{r.target}; return true },
	"readonly": func(r *recovery) bool { return os.Chmod(r.dir, 0o555) == nil },
	"no-room":  func(r *recovery) bool { r.free = func(string) (int64, error) { return 5, nil }; return true },
}

var combinations = []string{
	// Without any record nothing shows that an original is partly removed: it may be put back or
	// moved as it is. A copy that is still there must stay.
	"log0-gone+log1-gone",
	"log0-cut+log1-cut",
	"link-gone+log0-gone+log1-gone",
	"link-gone+copy-gone",
	"link-gone+copy-gone+no-room",
	"link-gone+copy-delete",
	"link-gone+copy-delete-tag",
	"link-gone+copy-add",
	"link-gone+project-renamed",
}

func (r *recovery) unique(name string) string { r.fresh++; return fmt.Sprintf("%s-%d", name, r.fresh) }

func (r *recovery) source() string {
	if !isDir(r.old) && isDir(r.target) {
		return r.target
	}
	return r.old
}

func (r *recovery) copied() string {
	if isDir(r.final()) {
		return r.final()
	}
	return filepath.Join(r.entry, stagedData)
}

func (r *recovery) final() string { return filepath.Join(r.dest.RustTargets, "app") }

func (r *recovery) drop(rel string) bool {
	body, err := describe(filepath.Join(r.source(), rel))
	if err == nil {
		r.dropped[body] = true
	}
	return err == nil
}

func (r *recovery) create(path string) bool {
	return os.MkdirAll(filepath.Dir(path), 0o755) == nil && os.WriteFile(path, []byte(r.unique("mutation")), 0o644) == nil
}

func (r *recovery) extend(path string) bool {
	data, err := os.ReadFile(path)
	return err == nil && os.WriteFile(path, append(data, r.unique("late")...), 0o644) == nil
}

func (r *recovery) cut(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 30 && os.Truncate(path, 30) == nil
}

// remove takes path away as a whole or not at all, which deleting in a read-only folder would not.
func (r *recovery) remove(path string) bool {
	away := filepath.Join(r.base, "removed")
	return os.Rename(path, away) == nil && removeTree(away, nil) == nil
}

func (r *recovery) unlink() bool {
	_, err := os.Readlink(r.target)
	return err == nil && os.Remove(r.target) == nil
}

func (r *recovery) own(own owner) bool {
	out, err := json.Marshal(own)
	return err == nil && isDir(r.entry) && os.WriteFile(filepath.Join(r.entry, ownerFile), out, 0o644) == nil
}

func (r *recovery) redirect(path string) bool {
	return isDir(path) && !exists(r.outside) && os.Rename(path, r.outside) == nil && os.Symlink(r.outside, path) == nil
}

func (r *recovery) mutate(names string) bool {
	for name := range strings.SplitSeq(names, "+") {
		if !mutations[name](r) {
			return false
		}
	}
	r.applied[names]++
	r.mutated = true
	return true
}

// describe returns the type, mode and content of a path. Symlink modes depend on the filesystem.
func describe(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		link, err := os.Readlink(path)
		return "L:" + link, err
	case info.IsDir():
		return info.Mode().String(), nil
	}
	data, err := os.ReadFile(path)
	return info.Mode().String() + ":" + string(data), err
}

// view is what is on disk at one moment.
type view struct {
	nodes  map[string]string   // every path in and beside the fixture
	bodies map[string][]string // paths by file content, without the logs and the tool's own owner files
	source string              // the folder with the original, or "" if there is none
	id     string
	logged [2]bool // whether each log has a record of the original
}

func (r *recovery) look() view {
	r.t.Helper()
	v := view{nodes: map[string]string{}, bodies: map[string][]string{}}
	must(r.t, filepath.WalkDir(filepath.Dir(r.base), func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		node, err := describe(path)
		if err != nil {
			return err
		}
		v.nodes[path] = node
		if node[0] != '-' || slices.Contains(r.logs[:], path) {
			return nil
		}
		if filepath.Base(path) == ownerFile {
			var own owner
			_, data, _ := strings.Cut(node, ":")
			if json.Unmarshal([]byte(data), &own) == nil && own.ID != "1-1" {
				return nil
			}
		}
		v.bodies[node] = append(v.bodies[node], path)
		return nil
	}))
	for body, at := range v.bodies {
		if !r.staged(at) {
			r.seen[body] = true
		}
	}
	if src := r.source(); isDir(src) {
		own, err := ownerOf(r.target, src)
		must(r.t, err)
		v.source, v.id = src, own.ID
		for i, log := range r.logs {
			rec, err := findRecord(log, own.ID, "")
			must(r.t, err)
			v.logged[i] = rec != nil
		}
	}
	return v
}

// staged reports whether all paths are in staged copies, which the tool may discard.
func (r *recovery) staged(paths []string) bool {
	return !slices.ContainsFunc(paths, func(path string) bool {
		rel, ok := strings.CutPrefix(path, r.ext+"/")
		return !ok || !strings.Contains(rel, stagingName+"/") || !strings.Contains(rel, "/"+stagedData+"/")
	})
}

// onDrive reports whether one of the paths is in a copy that has its final name.
func (r *recovery) onDrive(paths []string) bool {
	return slices.ContainsFunc(paths, func(path string) bool {
		return config.Within(r.ext, path) && !r.staged([]string{path})
	})
}

func (r *recovery) problem(format string, args ...any) {
	r.t.Helper()
	r.t.Errorf("run %d: %s", len(r.history), strings.ReplaceAll(fmt.Sprintf(format, args...), r.base, ""))
}

// play does one round and checks it. It returns false if a mutation could not be applied or the
// run never got to the point where it should be interrupted.
func (r *recovery) play(c round) bool {
	r.t.Helper()
	ok := c.before == "" || r.mutate(c.before)
	before := r.look()
	first := before
	reached, live := c.at.step == "", false
	var wiped [2]bool // records that a mutation destroyed after the run had written them
	step, n := c.at.step, c.at.n
	if step == "removal" { // starts right after the last log is written
		step, n = "logged", 2
	}
	r.step = func(name string) {
		if name != step {
			return
		}
		if n--; n != 0 {
			return
		}
		reached = true
		if c.live == "" {
			panic(crash{name})
		}
		written := r.look().logged
		ok, live = r.mutate(c.live), true
		before = r.look()
		for i := range wiped {
			wiped[i] = name == "logged" && written[i] && !before.logged[i]
		}
	}
	r.out.Reset()
	crashed, err := func() (crashed bool, err error) {
		defer func() {
			if got := recover(); got != nil {
				if _, ok := got.(crash); !ok {
					panic(got)
				}
				crashed = true
			}
		}()
		return false, r.apply()
	}()
	r.step = func(string) {}
	r.history = append(r.history, fmt.Sprintf("%+v applied=%v reached=%v crashed=%v err=%v", c, ok, reached, crashed, err))
	r.check(first, before, r.look(), live, wiped)
	if c.at.step == "removal" && crashed {
		r.partial = before.id
		must(r.t, removeTree(r.entry, nil))
		r.halfRemove(r.old)
	}
	return ok && reached
}

// check compares the disk from after the last mutation of a run with the disk after the run.
// first is the disk from before the run.
func (r *recovery) check(first, before, after view, live bool, wiped [2]bool) {
	r.t.Helper()
	for body, at := range before.bodies {
		now := after.bodies[body]
		if len(now) == 0 {
			// Staging holds the tool's own copies. Content that was elsewhere before is discarded
			// with them only if a mutation took it out of the original.
			if !r.staged(at) || r.seen[body] && !r.dropped[body] {
				r.problem("lost %.60q, which was at %v", body, at)
			}
		} else if r.onDrive(first.bodies[body]) && !r.staged(at) && r.staged(now) {
			r.problem("%.60q was placed by an earlier run and is now in staging, where it gets discarded", body)
		}
	}

	all := maps.Clone(before.nodes)
	maps.Copy(all, after.nodes)
	for path := range all {
		// A path redirected during a run is found out at the end of it, so only the content outside
		// the drive is safe then, which the first check covers.
		if r.mayChange(path) || live && config.Within(r.outside, path) {
			continue
		}
		if was, now := before.nodes[path], after.nodes[path]; was != now {
			r.problem("changed %s, which is not part of a move: %.60q is now %.60q", path, was, now)
		}
	}
	for _, log := range r.logs {
		if !strings.HasPrefix(after.nodes[log], before.nodes[log]) {
			r.problem("%s lost earlier lines", log)
		}
	}

	if after.id == r.partial && after.source == r.target && before.source == r.old && before.logged != [2]bool{} {
		r.problem("a partly removed original became target again")
	}

	done := false
	for line := range strings.Lines(r.out.String()) {
		if fields := strings.Fields(line); fields[0] == "done" {
			target := fields[3]
			done = done || target == r.target
			r.checkDone(target, before, after, wiped)
		}
	}
	if before.source != "" && after.id != before.id && !done {
		r.problem("the original is gone, but no finished move was reported")
	}
	r.done = r.done || done
}

// mayChange reports whether path is one that moves are supposed to change.
func (r *recovery) mayChange(path string) bool {
	if config.Within(r.ext, path) || slices.Contains(r.logs[:], path) {
		return true
	}
	rel, ok := strings.CutPrefix(path, r.src+"/")
	return ok && slices.ContainsFunc(strings.Split(rel, "/"), func(name string) bool {
		return name == "target" || name == "target"+oldSuffix
	})
}

// checkDone checks a move that was reported as finished.
func (r *recovery) checkDone(target string, before, after view, wiped [2]bool) {
	r.t.Helper()
	link, err := os.Readlink(target)
	if err != nil {
		r.problem("done, but there is no link: %v", err)
		return
	}
	copied, err := filepath.EvalSymlinks(link)
	if err != nil || !isDir(copied) || !config.Within(r.ext, copied) {
		r.problem("done, but %s is not a folder on the drive (%v)", link, err)
		return
	}
	ours := target == r.target
	for i, log := range r.logs {
		recs, err := readLog(log)
		must(r.t, err)
		if !wiped[i] && !slices.ContainsFunc(recs, func(rec record) bool {
			return rec.Dest == link && (!ours || rec.ID == before.id)
		}) {
			r.problem("done, but %s has no record of it", log)
		}
	}
	if !ours {
		return
	}
	if before.source == "" {
		r.problem("done, but there was nothing to move")
		return
	}
	want := map[string]string{}
	for path, node := range before.nodes {
		if rel, ok := strings.CutPrefix(path, before.source+"/"); ok {
			want[rel] = node
		}
	}
	if before.id == r.partial && before.logged != [2]bool{} {
		for rel, node := range r.original {
			if !r.dropped[node] {
				want[rel] = node
			}
		}
	}
	for rel, node := range want {
		got, ok := after.nodes[filepath.Join(copied, rel)]
		// Removal changes the modes of folders in the original first.
		if !ok || node[0] != 'd' && got != node {
			r.problem("done, but %s is not in the copy as it was", rel)
		}
	}
}

func (c recoveryCase) run(t *testing.T, applied map[string]int) (executed bool) {
	f := newFixture(t)
	r := &recovery{fixture: f, dir: f.project("app"), entry: f.staged("app"), outside: filepath.Join(f.base, "outside"),
		original: map[string]string{}, seen: map[string]bool{}, dropped: map[string]bool{}, applied: applied}
	r.target, r.old = paths(r.dir)
	write(t, filepath.Join(r.target, "debug", "unique"), "only here")
	write(t, filepath.Join(filepath.Dir(f.base), "beside", "keep"), "not part of the fixture")
	want := f.snapshot(r.target)
	for path, node := range r.look().nodes {
		if rel, ok := strings.CutPrefix(path, r.target+"/"); ok {
			r.original[rel] = node
		}
	}
	defer func() {
		if t.Failed() {
			t.Log(strings.ReplaceAll(strings.Join(r.history, "\n"), r.base, ""))
		}
	}()

	for _, round := range c.rounds {
		if !r.play(round) && !c.random {
			return false
		}
	}
	for range 2 {
		r.play(round{})
	}
	if c.random {
		return r.mutated
	}
	if !r.mutated {
		if !r.done {
			t.Error("the move was never finished")
		}
		f.assertUnchanged("the copy", r.final(), want)
		if exists(r.old) || exists(r.entry) {
			t.Error("the original or the staging entry was left behind")
		}
	}
	return true
}

// recoveryCases returns every case in a fixed order that spreads the slow ones over the shards.
func recoveryCases(names []string) []recoveryCase {
	var cases []recoveryCase
	add := func(name string, rounds ...round) { cases = append(cases, recoveryCase{name: name, rounds: rounds}) }
	steps := points[:len(points)-1]
	for _, first := range append([]point{{}}, points...) {
		for _, second := range append([]point{{}}, steps...) {
			for _, name := range append([]string{""}, names...) {
				if first.step != "" { // die, change something, maybe die again
					add(fmt.Sprintf("%v_%s_%v", first, name, second), round{at: first}, round{before: name, at: second})
				}
				if first.step != "removal" && second.step != "" && name != "" { // maybe die, change something during a run
					rounds := []round{{at: first}, {at: second, live: name}}
					if first.step == "" {
						rounds = rounds[1:]
					}
					add(fmt.Sprintf("%v_%s-during_%v", first, name, second), rounds...)
				}
			}
		}
	}
	for seed := range uint64(recoverySeeds) {
		rng := rand.New(rand.NewPCG(seed, 0))
		rounds := []round{{at: points[rng.IntN(len(points))]}}
		for range 2 + rng.IntN(3) {
			next := round{at: steps[rng.IntN(len(steps))]}
			if rng.IntN(3) > 0 {
				next.before = names[rng.IntN(len(names))]
			}
			if rng.IntN(2) == 0 {
				next.live = names[rng.IntN(len(names))]
			}
			rounds = append(rounds, next)
		}
		cases = append(cases, recoveryCase{fmt.Sprintf("seed-%d", seed), rounds, true})
	}
	rand.New(rand.NewPCG(0, 0)).Shuffle(len(cases), func(i, j int) { cases[i], cases[j] = cases[j], cases[i] })
	return cases
}

func TestRecovery(t *testing.T) {
	value := os.Getenv(recoveryShard)
	if value == "" {
		t.Skip("extended suite; set " + recoveryShard + ", for example to 1/6")
	}
	var shard, shards int
	if _, err := fmt.Sscanf(value, "%d/%d", &shard, &shards); err != nil || shard < 1 || shard > shards {
		t.Fatalf("%s = %q, want for example 1/6", recoveryShard, value)
	}
	names := append(slices.Sorted(maps.Keys(mutations)), combinations...)
	applied := map[string]int{}
	var total, executed, seeds int
	for i, c := range recoveryCases(names) {
		if i%shards != shard-1 {
			continue
		}
		total++
		t.Run(c.name, func(t *testing.T) {
			if c.run(t, applied) {
				executed++
				if c.random {
					seeds++
				}
			}
		})
	}
	// Printed rather than logged, because a passing test shows its log only with -v.
	fmt.Printf("recovery shard %s: executed=%d inapplicable=%d, including %d random cases from seeds 0-%d\n",
		value, executed, total-executed, seeds, recoverySeeds-1)
	if executed == 0 {
		t.Error("no case was executed")
	}
	for _, name := range names {
		if applied[name] == 0 {
			t.Errorf("mutation %s was never applied", name)
		}
	}
}
