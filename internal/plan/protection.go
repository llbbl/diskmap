package plan

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// checkLimit is for all protected paths of a report together. Tests change it.
var checkLimit = 10 * time.Second

// guarded has the names of one protected path from the config.
type guarded struct {
	reserved, ways []reserved
	special        [][]string // of the reserved ones, those known to be no regular files
}

// Protection looks up where the paths lead, and returns a function that finds the one of them that a
// file or folder is, is in or holds. That function only compares names, so it also works for what is gone.
// A path that can't be checked is only known by its own name, and problems has a line about it.
func Protection(ctx context.Context, paths []string) (protected func(path string, filesOnly bool) string, problems []string, err error) {
	if len(paths) == 0 {
		return nil, nil, nil
	}
	limited, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	all, errs := make([]guarded, len(paths)), make([]error, len(paths))
	var group sync.WaitGroup
	for i, path := range paths { // at the same time, so that one without an answer takes no time from the others
		group.Go(func() {
			all[i], errs[i] = wait(limited, func() (guarded, error) { return lookUp(path) })
		})
	}
	group.Wait()
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	for i, path := range paths {
		all[i].reserved = append(all[i].reserved, reserved{keys: Keys(path)})
		if errs[i] != nil {
			problems = append(problems, fmt.Sprintf("%s, which the config protects, can't be checked (%s). Rows are marked by its name only.", path, cause(errs[i])))
		}
	}
	return func(path string, filesOnly bool) string {
		keys := Keys(path)
		for i, g := range all {
			if g.covers(keys, filesOnly) {
				return paths[i]
			}
		}
		return ""
	}, problems, nil
}

func cause(err error) string {
	var errno unix.Errno
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "no answer in time"
	case errors.As(err, &errno):
		return errno.Error()
	}
	return err.Error()
}

// lookUp returns what it found out before an error too.
func lookUp(path string) (guarded, error) {
	p := &planner{protected: map[fileID]keep{}}
	err := p.protectAll([]string{path}, WhyProtected, true)
	g := guarded{reserved: p.reserved, ways: p.ways}
	if err != nil {
		return g, err
	}
	if to, st, err := resolve(path); err == nil && kindOf(&st) != unix.S_IFREG {
		g.special = append(g.special, Keys(to))
	}
	dir, st, err := resolve(filepath.Dir(path))
	if err != nil || placeholder(&st) {
		return g, nil
	}
	at := filepath.Join(dir, filepath.Base(path))
	if err := lstat(at, &st); err == nil && kindOf(&st) != unix.S_IFREG {
		g.special = append(g.special, Keys(path), Keys(at))
	}
	return g, nil
}

// covers reports whether what has these names is protected or holds something protected.
func (g guarded) covers(keys []string, filesOnly bool) bool {
	for _, r := range g.reserved {
		n := min(len(r.keys), len(keys))
		if !slices.Equal(r.keys[:n], keys[:n]) {
			continue
		}
		// The files directly in a folder don't include a folder or link next to them.
		if !filesOnly || len(r.keys) == n || len(r.keys) == n+1 &&
			!slices.ContainsFunc(g.special, func(other []string) bool { return slices.Equal(other, r.keys) }) {
			return true
		}
	}
	return !filesOnly && slices.ContainsFunc(g.ways, func(r reserved) bool {
		return len(keys) <= len(r.keys) && slices.Equal(r.keys[:len(keys)], keys)
	})
}
