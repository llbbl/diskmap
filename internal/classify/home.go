package classify

import (
	"path/filepath"
	"time"
)

// BelowHome reports whether root is inside the home folder, and not in ~/Library. A project
// above such a root isn't in the index and could own what looks like user data.
func BelowHome(home, root string) bool {
	n := newClassifier(home, time.Time{}, false).root(filepath.Clean(root))
	return n.has(inHome) && !n.has(aboveHome|library)
}

// HomeOrAbove returns a function that reports whether a clean path is the home folder or above
// it, under any of the names that the home folder has.
func HomeOrAbove(home string) func(path string) bool {
	known := places(home)
	return func(path string) bool { return known[key(path)].flags&aboveHome != 0 }
}

// Decisive reports whether a file with this name can change what its folder is classified as.
func Decisive(name string) bool {
	for file := range evidenceFiles {
		if key(file) == key(name) {
			return true
		}
	}
	return false
}
