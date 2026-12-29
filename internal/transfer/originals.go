package transfer

import (
	"iter"

	"github.com/llbbl/diskmap/internal/moves"
)

// Originals compares each recorded file and link with what is at the source now, as Remove does before it reads any.
// The error is nil if it is still the one that was copied. Nothing but folders is opened.
func Originals(source string, files []moves.File) iter.Seq2[moves.File, error] {
	return func(yield func(moves.File, error) bool) {
		r := &remover{copier: &copier{}, job: Job{Source: source}, names: map[uint64]int{}}
		for _, f := range files {
			if f.Kind != moves.Folder {
				r.names[f.Ino]++
			}
		}
		// If this fails, so does the way to every file.
		if above, name, err := r.origin("."); err == nil {
			if st, err := lstatAt(above, name); err == nil {
				r.dev = uint64(st.Dev)
			}
			shut(above)
		}
		for _, f := range files {
			if f.Kind != moves.Folder && !yield(f, r.recorded(f)) {
				return
			}
		}
	}
}
