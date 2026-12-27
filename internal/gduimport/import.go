package gduimport

import (
	"context"
	"io"
	"os"
	"sync/atomic"

	"github.com/llbbl/diskmap/internal/index"
)

// Request says what to import and where the index goes.
type Request struct {
	Path    string // a gdu JSON export
	DataDir string // must exist
}

// Result describes a published import.
type Result = index.Built

// Import builds an index from an export and makes it current. See index.Build for how it
// treats ctx and progress.
func Import(ctx context.Context, req Request, progress func(index.Progress)) (Result, error) {
	in, err := os.Open(req.Path)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = in.Close() }()
	var size int64
	if st, err := in.Stat(); err == nil && st.Mode().IsRegular() {
		size = st.Size()
	}
	return importFrom(ctx, in, size, req.DataDir, progress)
}

func importFrom(ctx context.Context, in io.Reader, size int64, dataDir string, progress func(index.Progress)) (Result, error) {
	c := index.Counts{InputSize: size}
	return index.Build(ctx, dataDir, &c, progress, func(w *index.Writer) (index.Scan, error) {
		return read(&input{ctx, in, &c.InputBytes}, w, &c)
	})
}

// input counts the bytes read and fails once ctx is cancelled.
type input struct {
	ctx context.Context
	in  io.Reader
	n   *atomic.Int64
}

func (i *input) Read(p []byte) (int, error) {
	if err := i.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := i.in.Read(p)
	i.n.Add(int64(n))
	return n, err
}
