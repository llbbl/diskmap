package gduimport

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/index"
)

const small = `[1,2,{"timestamp":1700000000},[{"name":"/r"},{"name":"f","asize":1,"dsize":512},
{"name":"g","asize":2,"dsize":1024},[{"name":"locked","read_error":true}]]]`

type readFunc func(p []byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

// atEnd reads small and calls end just before it reports the end of the input.
func atEnd(end func()) io.Reader {
	in := strings.NewReader(small)
	return readFunc(func(p []byte) (int, error) {
		if in.Len() == 0 {
			end()
		}
		return in.Read(p)
	})
}

// contents maps each name in dir to a file's data or a symlink's target.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if to, err := os.Readlink(path); err == nil {
			found[e.Name()] = to
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		found[e.Name()] = string(data)
	}
	return found
}

func TestImport_CancelLeavesEarlierIndexesAlone(t *testing.T) {
	for name, input := range map[string]func(cancel func()) io.Reader{
		"while reading": func(cancel func()) io.Reader {
			reads := 0
			return readFunc(func(p []byte) (int, error) {
				reads++
				switch reads {
				case 1:
					return copy(p, `[1,2,{},[{"name":"/r"}`), nil
				case 3:
					cancel()
				case 100:
					return 0, errors.New("still reading long after the cancellation")
				}
				return copy(p, `,{"name":"f","dsize":512}`), nil
			})
		},
		"just before Finish": func(cancel func()) io.Reader { return atEnd(cancel) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := importFrom(t.Context(), strings.NewReader(small), 0, dir, nil); err != nil {
				t.Fatal(err)
			}
			before := contents(t, dir)
			time.Sleep(2 * time.Millisecond) // file names have millisecond timestamps
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err := importFrom(ctx, input(cancel), 0, dir, func(p index.Progress) {
				if p.Phase != index.Reading {
					t.Errorf("reported %s", p.Phase)
				}
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled", err)
			}
			if !maps.Equal(contents(t, dir), before) {
				t.Error("data_dir changed")
			}
		})
	}
}

func TestImport_IgnoresCancelOnceFinalizing(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res, err := importFrom(ctx, strings.NewReader(small), 0, dir, func(p index.Progress) {
		if p.Phase == index.Finalizing {
			cancel()
		}
	})
	if err != nil || ctx.Err() == nil {
		t.Fatalf("err = %v, cancelled = %v", err, ctx.Err())
	}
	if to, err := os.Readlink(filepath.Join(dir, "current.db")); err != nil || to != filepath.Base(res.Path) {
		t.Errorf("current.db leads to %q, %v, want %s", to, err, res.Path)
	}
}

func TestImport_ReportsPhasesAndCounts(t *testing.T) {
	dir, file := t.TempDir(), filepath.Join(t.TempDir(), "export.json")
	if err := os.WriteFile(file, []byte(small), 0o600); err != nil {
		t.Fatal(err)
	}
	var seen []index.Progress
	res, err := Import(t.Context(), Request{Path: file, DataDir: dir}, func(p index.Progress) { seen = append(seen, p) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Dirs != 2 || res.Files != 2 || res.Allocated != 1536 || res.Warnings != 1 || res.Elapsed <= 0 {
		t.Errorf("result = %+v", res)
	}
	for i, p := range seen {
		if i > 0 && (p.Elapsed < seen[i-1].Elapsed || p.Phase == index.Reading && seen[i-1].Phase == index.Finalizing) {
			t.Errorf("%+v came after %+v", p, seen[i-1])
		}
	}
	if len(seen) == 0 || seen[0].Phase != index.Reading {
		t.Fatalf("progress = %+v", seen)
	}
	last := seen[len(seen)-1]
	last.Elapsed = 0
	size := int64(len(small))
	if want := (index.Progress{Phase: index.Finalizing, Dirs: 2, Files: 2, Allocated: 1536, Warnings: 1,
		InputBytes: size, InputSize: size}); last != want {
		t.Errorf("last progress = %+v, want %+v", last, want)
	}
}

func TestImport_ReadsOnDuringASlowCallback(t *testing.T) {
	called, read := make(chan struct{}), make(chan struct{})
	// The reader and the callback each wait for the other, so they must run at the same time.
	wait := func(other chan struct{}) {
		select {
		case <-other:
		case <-time.After(10 * time.Second):
			t.Error("reading and the callback took turns")
		}
	}
	calls := 0
	_, err := importFrom(t.Context(), atEnd(func() { close(read); wait(called) }), 0, t.TempDir(), func(index.Progress) {
		if calls++; calls == 1 {
			close(called)
			wait(read)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
}
