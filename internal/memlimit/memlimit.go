// Package memlimit stops a command that needs more Go memory than the config allows. Only code that can
// stop without leaving anything half done may ask it.
package memlimit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/memstats"
)

// ErrReached is in every error of Check.
var ErrReached = errors.New("memory limit reached")

// pause keeps a command that stays close to its limit from collecting garbage all the time.
const pause = time.Second

type key struct{}

type limiter struct {
	limit config.Size

	mu     sync.Mutex
	passed time.Time // when Check last found enough room, but only after a collection
}

// With returns a context in which Check enforces limit, or ctx itself if that is 0. It also sets Go's soft
// limit for the whole process, unless the environment has one.
func With(ctx context.Context, limit config.Size) context.Context {
	if limit <= 0 {
		return ctx
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(int64(limit))
	}
	return context.WithValue(ctx, key{}, &limiter{limit: limit})
}

// Check returns an error if Go holds more memory than the limit of ctx, not counting garbage.
func Check(ctx context.Context) error {
	l, _ := ctx.Value(key{}).(*limiter)
	if l == nil || memstats.Held() <= uint64(l.limit) {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := ctx.Err(); err != nil { // another goroutine can have stopped the command while this one waited
		return err
	}
	if time.Since(l.passed) < pause {
		return nil
	}
	debug.FreeOSMemory()
	held := memstats.Held()
	if held <= uint64(l.limit) {
		l.passed = time.Now()
		return nil
	}
	return fmt.Errorf("%w: %s of Go memory is in use, and memory.limit in the config is %s",
		ErrReached, humanize.IBytes(held), humanize.IBytes(uint64(l.limit)))
}
