package memlimit

import (
	"context"
	"errors"
	"math"
	"regexp"
	"runtime"
	"runtime/debug"
	"testing"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/memstats"
)

// restored puts the soft limit of the test itself back.
func restored(t *testing.T) (before int64) {
	before = debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	return before
}

func TestMemory_WithoutALimit(t *testing.T) {
	before := restored(t)
	for _, limit := range []config.Size{0, -1} {
		if With(t.Context(), limit) != t.Context() {
			t.Errorf("%d: another context", limit)
		}
	}
	if err := Check(t.Context()); err != nil {
		t.Error(err)
	}
	if now := debug.SetMemoryLimit(-1); now != before {
		t.Errorf("soft limit = %d, want %d", now, before)
	}
}

func TestMemory_SetsTheSoftLimitUnlessTheEnvironmentDoes(t *testing.T) {
	before := restored(t)
	for env, want := range map[string]int64{"": 1 << 40, "off": before} {
		t.Setenv("GOMEMLIMIT", env)
		debug.SetMemoryLimit(before)
		ctx := With(t.Context(), 1<<40)
		if now := debug.SetMemoryLimit(-1); now != want {
			t.Errorf("GOMEMLIMIT=%q: soft limit = %d, want %d", env, now, want)
		}
		if err := Check(ctx); err != nil {
			t.Error(err)
		}
	}
	if before != math.MaxInt64 {
		t.Log("the tests run with a soft limit")
	}
}

func TestMemory_Reached(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "off") // so that With leaves the soft limit of the tests alone
	ctx, cancel := context.WithCancel(With(t.Context(), 1))
	defer cancel()
	want := regexp.MustCompile(`^memory limit reached: [0-9.]+ [KMG]iB of Go memory is in use, and memory\.limit in the config is 1 B$`)
	for range 2 {
		if err := Check(ctx); !errors.Is(err, ErrReached) || !want.MatchString(err.Error()) {
			t.Errorf("err = %v", err)
		}
	}
	cancel()
	if err := Check(ctx); !errors.Is(err, context.Canceled) || errors.Is(err, ErrReached) {
		t.Errorf("once stopped: %v", err)
	}
}

func TestMemory_GarbageDoesNotCount(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "off")
	defer debug.SetGCPercent(debug.SetGCPercent(-1)) // so that only Check collects
	debug.FreeOSMemory()
	limit := memstats.Held() + 64<<20
	ctx := With(t.Context(), config.Size(limit))
	block := make([]byte, 128<<20)
	if err := Check(ctx); !errors.Is(err, ErrReached) {
		t.Errorf("err = %v", err)
	}
	runtime.KeepAlive(block)
	if held := memstats.Held(); held <= limit {
		t.Fatalf("%d bytes held, which is not above %d", held, limit)
	}
	if err := Check(ctx); err != nil {
		t.Error(err)
	}
	if held := memstats.Held(); held > limit {
		t.Errorf("%d bytes held after the check, more than %d", held, limit)
	}
}
