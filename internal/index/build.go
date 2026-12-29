package index

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

const progressEvery = 100 * time.Millisecond

// Counts is updated by the source of the rows while Build reports it. See Progress.
type Counts struct {
	Dirs, Files, Allocated, Warnings, InputBytes atomic.Int64
	Protected                                    atomic.Int64 // folders, which are not in Warnings
	InputSize                                    int64        // set before Build
}

// Built describes a published index and the work behind it.
type Built struct {
	Result
	Warnings  int64 // folders that could not be read, whose contents are missing
	Protected int64 // folders that the system keeps everyone out of, whose contents are missing too
	// Unreadable holds a few of the folders in Warnings, each with the error. A gdu import has none
	// here, because an export doesn't say what went wrong.
	Unreadable []string
	Elapsed    time.Duration
}

// Build creates an index in dataDir from the rows that source sends, and publishes it as Finish does.
// source must stop early when ctx is cancelled, and return only after all its senders have.
//
// Until the Finalizing phase, cancelling ctx removes the unfinished index and returns an
// error that matches ctx.Err(). Build calls progress, unless nil, about ten times a second
// and never after it returns; the work goes on during a call, but the next phase and the
// return wait for it, so the callback must hand the snapshot over without blocking.
func Build(ctx context.Context, dataDir string, c *Counts, progress func(Progress), source func(*Writer) (Scan, error)) (Built, error) {
	start := time.Now()
	// during runs work and reports progress until it returns.
	during := func(phase Phase, work func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			work()
		}()
		tick := time.NewTicker(progressEvery)
		defer tick.Stop()
		for {
			if progress != nil {
				progress(Progress{
					Phase: phase, Elapsed: time.Since(start),
					Dirs: c.Dirs.Load(), Files: c.Files.Load(), Allocated: c.Allocated.Load(),
					Warnings: c.Warnings.Load(), InputBytes: c.InputBytes.Load(), InputSize: c.InputSize,
				})
			}
			select {
			case <-tick.C:
			case <-done:
				return
			}
		}
	}

	w, err := Create(dataDir)
	if err != nil {
		return Built{}, err
	}
	var scan Scan
	during(Reading, func() { scan, err = source(w) })
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return Built{}, errors.Join(err, w.Abort())
	}
	res := Built{Warnings: c.Warnings.Load(), Protected: c.Protected.Load()}
	during(Finalizing, func() { res.Result, err = w.Finish(scan) })
	if err != nil {
		return Built{}, err
	}
	res.Elapsed = time.Since(start)
	return res, nil
}
