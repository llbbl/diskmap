package apply

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// recoveryShard enables the extended suite and picks a part of it, for example "2/6".
const recoveryShard = "DISKMAP_RECOVERY_SHARD"

// attack is a removal that is killed, or during which something changes, and then two more runs.
type attack struct {
	*world
	source, target, last string
	recorded             map[string]uint64 // inodes of the originals, by path below the source
	mine                 map[string]string // content that must stay, by path
	removed, taken       map[string]bool   // by diskmap, and by a change
	state                moves.State
	at                   int // the step at which act runs
	act                  func()
	kept, frozen         bool // the config protects the source, and did so before this run
}

// Each change reports whether it could be made.
var attacks = map[string]func(a *attack) bool{
	"nothing": func(*attack) bool { return true },
	"original rewritten": func(a *attack) bool {
		if !exists(a.source + "/" + a.last) {
			return false
		}
		rewrite(a.t, a.source+"/"+a.last)
		a.mine[a.source+"/"+a.last] = "z"
		return true
	},
	"original replaced": func(a *attack) bool {
		if !exists(a.source + "/" + a.last) {
			return false
		}
		must(a.t, os.Remove(a.source+"/"+a.last), os.WriteFile(a.source+"/"+a.last, []byte("mine"), 0o600))
		a.taken[a.last], a.mine[a.source+"/"+a.last] = true, "mine"
		return true
	},
	"original added": func(a *attack) bool {
		folder := filepath.Dir(a.source + "/" + a.last)
		if !exists(folder) {
			return false
		}
		must(a.t, os.WriteFile(folder+"/new", []byte("mine"), 0o600))
		a.mine[folder+"/new"] = "mine"
		return true
	},
	"folder is a link to outside": func(a *attack) bool { return a.lead(filepath.Dir(a.source + "/" + a.last)) },
	"source is a link to outside": func(a *attack) bool { return a.lead(a.source) },
	"copy rewritten": func(a *attack) bool {
		rewrite(a.t, a.target+"/"+a.last)
		return true
	},
	"copy removed": func(a *attack) bool {
		must(a.t, os.Remove(a.target+"/"+a.last))
		return true
	},
	"copy replaced by one that looks the same": func(a *attack) bool {
		swap(a.t, a.target+"/"+a.last)
		rewrite(a.t, a.target+"/"+a.last)
		return true
	},
	"copy is the original": func(a *attack) bool {
		if !exists(a.source + "/" + a.last) {
			return false
		}
		must(a.t, os.Remove(a.target+"/"+a.last), os.Link(a.source+"/"+a.last, a.target+"/"+a.last))
		return true
	},
	"drive replaced": func(a *attack) bool {
		must(a.t, os.Rename(a.drive, a.drive+"2"), os.Mkdir(a.drive, 0o755))
		return true
	},
	"drive replaced by one with the same names": func(a *attack) bool {
		must(a.t, os.Rename(a.drive, a.drive+"2"), os.CopyFS(a.drive, os.DirFS(a.base+"/fake")))
		return true
	},
	"record replaced": func(a *attack) bool {
		must(a.t, os.Remove(a.data+"/moves.db"), os.WriteFile(a.data+"/moves.db", []byte("mine"), 0o600))
		return true
	},
	"record gone": func(a *attack) bool {
		must(a.t, os.Remove(a.data+"/moves.db"))
		return true
	},
	"record not writable": func(a *attack) bool {
		must(a.t, os.Chmod(a.base+"/conf/moves.db", 0o400))
		return true
	},
	"source protected": func(a *attack) bool {
		a.protect(a.source)
		a.kept = true
		return true
	},
	"second run": func(a *attack) bool {
		// Before the lock, the other run may do all of it.
		before, locked := maps.Clone(a.removed), a.steps[len(a.steps)-1] != "approved"
		_, err := Remove(a.t.Context(), a.request(), a.code())
		if a.act != nil && locked && (err == nil || !maps.Equal(before, a.removed)) {
			a.t.Errorf("the second run: %v", err)
		}
		return true
	},
}

// lead moves a folder out of the source and puts a link to it in its place.
func (a *attack) lead(folder string) bool {
	if st, err := os.Lstat(folder); err != nil || !st.IsDir() {
		return false
	}
	away := a.base + "/away"
	must(a.t, os.Rename(folder, away), os.Symlink(away, folder))
	for path := range a.recorded {
		if rel, err := filepath.Rel(folder, a.source+"/"+path); err == nil && filepath.IsLocal(rel) && path != "link" && exists(away+"/"+rel) {
			a.mine[away+"/"+rel] = "x"
		}
	}
	return true
}

func (a *attack) step(name string) {
	a.steps = append(a.steps, name)
	if path, ok := strings.CutPrefix(name, "removed "); ok {
		a.removed[path] = true
		if a.frozen {
			a.t.Errorf("%q was removed although it is protected", path)
		}
		copied, err := os.ReadFile(a.target + "/" + path) // through the link too, which leads to a
		if err != nil || string(copied) != "x" {
			a.t.Errorf("%q was removed, and its copy has %q, %v", path, copied, err)
		}
	}
	if a.at--; a.at == 0 {
		a.act()
	}
}

func newAttack(t *testing.T, kind plan.Kind) *attack {
	t.Helper()
	a := &attack{world: copied(t, kind), last: "b", recorded: map[string]uint64{}, mine: map[string]string{}, removed: map[string]bool{}, taken: map[string]bool{},
		state: moves.Verified}
	a.source, a.target = a.entry(0)
	paths := []string{"a", "b"}
	if kind == plan.Folder {
		paths, a.last = []string{"a", "link", "sub/b"}, "sub/b"
	} else {
		a.mine[a.source+"/sub/b"] = "x"
	}
	for _, path := range paths {
		var st unix.Stat_t
		must(t, unix.Lstat(a.source+"/"+path, &st))
		a.recorded[path] = st.Ino
	}
	must(t, os.CopyFS(a.base+"/fake", os.DirFS(a.drive)))
	rewrite(t, a.base+"/fake/0/"+a.last)
	hook = a.step // the fixture puts both back
	transferHook = func(step, path string) { a.step(step + " " + path) }
	return a
}

// check compares what is there after a run with what may be there.
func (a *attack) check(when string) {
	a.t.Helper()
	for path, want := range a.mine {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			a.t.Errorf("%s: %s has %q, %v, want %q", when, path, got, err, want)
		}
	}
	list, err := moves.Read(a.data, a.base+"/conf/config.toml")
	must(a.t, err)
	state := list.Moves[0].State
	if state < a.state || state == moves.Failed {
		a.t.Errorf("%s: the move was %s and is %s", when, a.state, state)
	}
	a.state = state
	for path, ino := range a.recorded {
		var st unix.Stat_t
		there := unix.Lstat(a.source+"/"+path, &st) == nil && st.Ino == ino
		if !there && !a.removed[path] && !a.taken[path] {
			a.t.Errorf("%s: %q is gone", when, path)
		}
		if there && state == moves.Done {
			a.t.Errorf("%s: the move is done, but %q is still there", when, path)
		}
	}
}

func TestRemovalRecovery(t *testing.T) {
	value := os.Getenv(recoveryShard)
	if value == "" {
		t.Skip("extended suite; set " + recoveryShard + ", for example to 1/6")
	}
	var shard, shards int
	if _, err := fmt.Sscanf(value, "%d/%d", &shard, &shards); err != nil || shard < 1 || shard > shards {
		t.Fatalf("%s = %q, want for example 1/6", recoveryShard, value)
	}
	steps := map[plan.Kind][]string{}
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		t.Run(string(kind), func(t *testing.T) {
			a := newAttack(t, kind)
			_, err := Remove(t.Context(), a.request(), a.code())
			must(t, err)
			a.check("without a change")
			steps[kind] = a.steps
		})
	}
	made := map[string]int{}
	var number, executed, inapplicable int
	for _, kind := range []plan.Kind{plan.Folder, plan.Files} {
		for i, step := range steps[kind] {
			for _, name := range slices.Sorted(maps.Keys(attacks)) {
				for _, killed := range []bool{false, true} {
					if number++; number%shards != shard-1 {
						continue
					}
					t.Run(fmt.Sprintf("%s/%d %s/%s, killed %t", kind, i+1, step, name, killed), func(t *testing.T) {
						if newAttack(t, kind).run(i+1, name, killed) {
							made[name]++
							executed++
						} else {
							inapplicable++
						}
					})
				}
			}
		}
	}
	// Printed rather than logged, because a passing test shows its log only with -v.
	fmt.Printf("removal shard %s: executed=%d inapplicable=%d\n", value, executed, inapplicable)
	for name := range attacks {
		if made[name] == 0 {
			t.Errorf("%q was never made", name)
		}
	}
}

func (a *attack) run(at int, name string, killed bool) (made bool) {
	req, code, change := a.request(), a.code(), attacks[name]
	a.at = at
	if killed {
		a.act = func() { panic(crash{}) }
	} else {
		a.act = func() { made = change(a) }
	}
	func() {
		defer func() {
			if got := recover(); got != nil && got != (crash{}) {
				panic(got)
			}
		}()
		_, _ = Remove(a.t.Context(), req, code) // whether it may fail depends on the change
	}()
	if a.at > 0 {
		a.t.Fatalf("step %d never came, but %q", at, a.steps)
	}
	a.act = nil
	a.check("after the first run")
	finishes := killed && name == "nothing" && a.kinds[0] == plan.Folder && exists(a.source)
	if killed {
		made = change(a)
	}
	a.frozen = a.kept
	for i := range 2 {
		_, _ = Remove(a.t.Context(), req, code)
		a.check(fmt.Sprintf("after run %d", i+2))
	}
	if finishes && a.state != moves.Done {
		a.t.Errorf("the move is still %s", a.state)
	}
	return made
}
