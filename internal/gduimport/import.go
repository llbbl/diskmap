package gduimport

import (
	"context"
	"errors"
	"io"
	"os"
	"sync/atomic"
	"time"

	"github.com/llbbl/diskmap/internal/index"
)

const progressEvery = 100 * time.Millisecond

// Request says what to import and where the index goes.
type Request struct {
	Path    string // a gdu JSON export
	DataDir string // must exist
}

// Result describes a published import.
type Result struct {
	index.Result
	Warnings int64 // folders gdu could not read, whose contents are missing
	Elapsed  time.Duration
}

// counts is updated by the reader while progress reads it.
type counts struct {
	dirs, files, allocated, unreadable, input atomic.Int64
}

// Import builds an index from an export and makes it current. Until the Finalizing phase,
// cancelling ctx stops the reader, removes the unfinished index and returns an error that
// matches ctx.Err(). Import calls progress, unless nil, about ten times a second and never
// after it returns; the work goes on during a call, but the next phase and the return wait
// for it, so the callback must hand the snapshot over without blocking.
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
	start := time.Now()
	var c counts
	// during runs work and reports progress until it returns.
	during := func(phase index.Phase, work func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			work()
		}()
		tick := time.NewTicker(progressEvery)
		defer tick.Stop()
		for {
			if progress != nil {
				progress(index.Progress{
					Phase: phase, Elapsed: time.Since(start),
					Dirs: c.dirs.Load(), Files: c.files.Load(), Allocated: c.allocated.Load(),
					Warnings: c.unreadable.Load(), InputBytes: c.input.Load(), InputSize: size,
				})
			}
			select {
			case <-tick.C:
			case <-done:
				return
			}
		}
	}

	w, err := index.Create(dataDir)
	if err != nil {
		return Result{}, err
	}
	var scan index.Scan
	during(index.Reading, func() { scan, err = read(&input{ctx, in, &c.input}, w, &c) })
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return Result{}, errors.Join(err, w.Abort())
	}
	res := Result{Warnings: c.unreadable.Load()}
	during(index.Finalizing, func() { res.Result, err = w.Finish(scan) })
	if err != nil {
		return Result{}, err
	}
	res.Elapsed = time.Since(start)
	return res, nil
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
