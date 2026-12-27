package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
)

// classification opens the current index of data and returns what is stored in it.
func classification(t *testing.T, data string) (index.Classification, error) {
	t.Helper()
	path, err := currentIndex(data)
	if err != nil {
		t.Fatal(err)
	}
	r, err := index.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	return r.Classification()
}

func TestScan_ClassificationFailureKeepsTheIndex(t *testing.T) {
	for name, run := range map[string]func(t *testing.T) (data string, err error){
		"scan": func(t *testing.T) (string, error) {
			_, data := setupScan(t)
			t.Setenv("HOME", "")
			return data, scanFolders(t.Context(), nil, io.Discard)
		},
		"import": func(t *testing.T) (string, error) {
			data := t.TempDir()
			file := setup(t, data, export)
			t.Setenv("HOME", "")
			return data, importGDU(t.Context(), []string{file}, io.Discard)
		},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := run(t)
			path, currentErr := currentIndex(data)
			if currentErr != nil {
				t.Fatal(currentErr)
			}
			if err == nil || !strings.Contains(err.Error(), "the new index is available, but its classification is pending") ||
				!strings.HasSuffix(err.Error(), "run: diskmap classify '"+path+"'") {
				t.Errorf("err = %v", err)
			}
			if _, err := classification(t, data); !errors.Is(err, index.ErrUnclassified) {
				t.Errorf("classification: %v", err)
			}
			t.Setenv("HOME", t.TempDir())
			if err := classifyIndex(t.Context(), []string{path}, io.Discard); err != nil {
				t.Errorf("retry: %v", err)
			}
			if _, err := classification(t, data); err != nil {
				t.Errorf("after the retry: %v", err)
			}
		})
	}
}

func TestClassify_UsesTheCurrentIndexAndTheConfig(t *testing.T) {
	root, data := setupScan(t)
	if err := classifyIndex(t.Context(), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "diskmap scan") {
		t.Errorf("without an index: %v", err)
	}
	for _, name := range []string{"a/go.mod", "a/node_modules/x"} {
		path := filepath.Join(root, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	if err := scanFolders(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if c, err := classification(t, data); err != nil || c.Rules.StaleDays != 90 {
		t.Errorf("after a scan: %+v, %v", c, err)
	}

	config, err := os.OpenFile(os.Getenv("DISKMAP_CONFIG"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = config.WriteString("[rules]\nstale_days = 7\n")
	if err := errors.Join(err, config.Close()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {filepath.Join(data, "current.db")}} {
		var out strings.Builder
		if err := classifyIndex(t.Context(), args, &out); err != nil {
			t.Fatal(err)
		}
		path, err := currentIndex(data)
		if err != nil {
			t.Fatal(err)
		}
		if got := out.String(); !strings.Contains(got, ": 1 projects (0 idle for more than 7 days, 1 with unknown activity), 1 build folders (0 without") ||
			!strings.HasSuffix(got, path+"\n") {
			t.Errorf("%q: output = %q", args, got)
		}
		if c, err := classification(t, data); err != nil || c.Rules.StaleDays != 7 {
			t.Errorf("%q: %+v, %v", args, c, err)
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := classifyIndex(ctx, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "classification stopped, and the index is unchanged") {
		t.Errorf("cancelled: %v", err)
	}
}

// cancelWriter cancels once the summary of the new index is written.
type cancelWriter struct {
	strings.Builder
	cancel func()
}

func (w *cancelWriter) Write(p []byte) (int, error) {
	w.cancel()
	return w.Builder.Write(p)
}

func TestImport_StoppedCleansUp(t *testing.T) {
	data := t.TempDir()
	file := setup(t, data, export)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := importGDU(ctx, []string{file}, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "import stopped. The unfinished index was removed") {
		t.Errorf("while reading: %v", err)
	}
	if got := list(t, data); len(got) != 0 {
		t.Errorf("left behind: %q", got)
	}

	ctx, cancel = context.WithCancel(t.Context())
	out := &cancelWriter{cancel: cancel}
	err = importGDU(ctx, []string{file}, out)
	if err == nil || !strings.Contains(err.Error(), "the new index is available, but its classification is pending: stopped") {
		t.Errorf("while classifying: %v", err)
	}
	if !strings.HasSuffix(out.String(), "The request to stop came too late, so the import completed.\n") {
		t.Errorf("output = %q", out)
	}
	if got := list(t, data); len(got) != 2 {
		t.Errorf("files = %q, want the index and the link", got)
	}
}

func TestClassify_StoppedSaysSoWhateverTheError(t *testing.T) {
	_, data := setupScan(t)
	if err := scanFolders(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", "") // an error that doesn't name the cancellation
	ctx, cancel := context.WithCancel(t.Context())
	if err := classifyIndex(ctx, nil, io.Discard); err == nil || strings.Contains(err.Error(), "stopped") {
		t.Errorf("not stopped: %v", err)
	}
	cancel()
	if err := classifyIndex(ctx, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "classification stopped, and the index is unchanged") {
		t.Errorf("stopped: %v", err)
	}
	if _, err := classification(t, data); err != nil {
		t.Error(err)
	}
}

func TestClassifyNew_LeavesWhatReplacedTheIndexAlone(t *testing.T) {
	for name, replace := range map[string]func(path, other string) error{
		"another index": func(path, other string) error { return os.Rename(other, path) },
		"a link to an older index": func(path, other string) error {
			return errors.Join(os.Remove(path), os.Symlink(other, path))
		},
		"a link to nothing": func(path, other string) error {
			return errors.Join(os.Remove(path), os.Symlink(other+".gone", path))
		},
		"nothing": func(path, _ string) error { return os.Remove(path) },
	} {
		for _, stopped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, stopped %v", name, stopped), func(t *testing.T) {
				data := t.TempDir()
				setup(t, data, "")
				other := indexed(t, data, scanEnd, nil)
				if err := classifyIndex(t.Context(), nil, io.Discard); err != nil {
					t.Fatal(err)
				}
				cfg, err := config.Load()
				if err != nil {
					t.Fatal(err)
				}
				cfg.Rules.StaleDays = 1000
				w, err := index.Create(data)
				if err != nil {
					t.Fatal(err)
				}
				if err := w.AddDir(index.Dir{ID: 1, Name: "/r"}); err != nil {
					t.Fatal(err)
				}
				res, err := w.Finish(index.Scan{Source: "walk", Roots: []string{"/r"}})
				if err != nil {
					t.Fatal(err)
				}
				if err := replace(res.Path, other); err != nil {
					t.Fatal(err)
				}
				sums := func() map[string]string {
					files := map[string]string{}
					for _, path := range []string{other, res.Path} {
						data, err := os.ReadFile(path)
						files[path] = fmt.Sprint(string(data), err)
					}
					return files
				}
				before := sums()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if stopped {
					cancel()
				}
				err = classifyNew(ctx, "scan", cfg, res, io.Discard)
				if !errors.Is(err, index.ErrReplaced) || strings.Contains(err.Error(), "diskmap classify") {
					t.Errorf("err = %v", err)
				}
				if !maps.Equal(sums(), before) {
					t.Error("another index changed")
				}
			})
		}
	}
}

// A link that the user names is followed.
func TestClassify_FollowsALink(t *testing.T) {
	data := t.TempDir()
	setup(t, data, "")
	path := indexed(t, data, scanEnd, nil)
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := classifyIndex(t.Context(), []string{link}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := classification(t, data); err != nil {
		t.Error(err)
	}
}
