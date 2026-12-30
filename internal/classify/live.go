package classify

import (
	"maps"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// Live applies the rules of Run to some folders as they are now. They are added from the top
// folder of the disk down, and the first one has the parent 0.
type Live struct{ c *classifier }

// NewLive starts without any folders.
func NewLive(home string) *Live { return &Live{newClassifier(home, time.Now(), true)} }

// EvidenceFiles returns the names that say something about the folder they are in.
func EvidenceFiles() []string { return slices.Sorted(maps.Keys(evidenceFiles)) }

// Add adds what is called name in a folder, by its type in st_mode. It returns the ID of a new
// folder.
func (l *Live) Add(parent int64, name string, kind uint32) (int64, error) {
	if kind == unix.S_IFDIR {
		id := int64(len(l.c.nodes))
		return id, l.c.addDir(id, parent, name)
	}
	return 0, l.c.addFile(parent, 0, name)
}

// UserData reports whether a folder, or only the files directly in it, would still be user data
// that no project owns. It can be called once, after everything was added.
func (l *Live) UserData(dir int64, filesOnly bool) bool {
	l.c.classify()
	n := &l.c.nodes[dir]
	if n.has(tagged|inside|library|tooling|inGit|cacheFiles) || !n.has(inHome) || n.owner != 0 {
		return false
	}
	// A repository above counts even without a project, because its contents only work together.
	for id := n.parent; id != 0; id = l.c.nodes[id].parent {
		if above := &l.c.nodes[id]; above.has(hasGit) && !above.has(aboveHome) {
			return false
		}
	}
	if filesOnly {
		return !n.has(hasGit)
	}
	return !n.has(mixed)
}
