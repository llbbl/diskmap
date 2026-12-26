package index

import "time"

// Phase is a step of building an index.
type Phase string

const (
	Reading    Phase = "reading"    // rows are still arriving
	Finalizing Phase = "finalizing" // totals, SQLite indexes and publication, can't be cancelled
)

// Progress is a snapshot of a running operation that builds an index.
type Progress struct {
	Phase       Phase
	Elapsed     time.Duration
	Dirs, Files int64
	// Allocated counts every hard link, so it can exceed the finished index's total.
	Allocated int64
	Warnings  int64 // folders whose contents are missing because they could not be read
	// InputBytes is how much of an export was read. InputSize is 0 if unknown.
	InputBytes, InputSize int64
}
