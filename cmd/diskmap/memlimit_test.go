package main

import (
	"errors"
	"io"
	"maps"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/memlimit"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/walk"
)

const reached = `memory limit reached: [0-9.]+ [KM]iB of Go memory is in use, and memory\.limit in the config is 1 B`

// limited adds lines under [memory] to the config of a test, in place of earlier ones.
func limited(t *testing.T, lines string) {
	t.Helper()
	path := os.Getenv("DISKMAP_CONFIG")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before, _, _ := strings.Cut(string(body), "\n[memory]\n")
	if err := os.WriteFile(path, []byte(before+"\n[memory]\n"+lines+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// limitedCommands work on what planned makes, with a second scan for diff.
var limitedCommands = [][]string{
	{"report"}, {"files"}, {"dev"}, {"diff"}, {"duplicates", "--min-size", "1 B"}, {"duplicates", "--min-size", "1 B", "--check"}, {"plan"}, {"classify"}, {"scan"},
}

func TestMemory_AByteStopsEachCommand(t *testing.T) {
	base := planned(t, "Documents/old")
	if err := scanFolders(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	before := contents(t, base+"/data")
	limited(t, "limit = '1 B'")
	starts := map[string]string{"classify": "not classified, and nothing was changed: ", "scan": "scan stopped: "}
	for _, args := range limitedCommands {
		out, stderr, code := diskmap(t, args...)
		end := ""
		if args[0] == "scan" {
			end = `\. The unfinished index was removed and earlier ones are unchanged`
		}
		want := regexp.MustCompile("(?m)^diskmap: " + starts[args[0]] + `(.*: )?` + reached + end + `\n\z`)
		if out != "" || code != 1 || !want.MatchString(stderr) {
			t.Errorf("%v: exit code %d, printed %q, stderr %q", args, code, out, stderr)
		}
		if after := contents(t, base+"/data"); !maps.Equal(before, after) {
			t.Fatalf("%v changed data_dir: %q", args, list(t, base+"/data"))
		}
		if args[0] == "scan" || args[0] == "classify" {
			continue
		}
		out, _, code = diskmap(t, append([]string{args[0], "--json"}, args[1:]...)...)
		got := decoded(t, out)
		failed, _ := got["error"].(map[string]any)
		message, _ := failed["message"].(string)
		if code != 1 || got["status"] != statusError || got["command"] != args[0] || got["data"] != nil || failed["code"] != codeFailed ||
			!regexp.MustCompile(reached+"$").MatchString(message) {
			t.Errorf("%v with --json: exit code %d, printed %s", args, code, out)
		}
	}
}

func TestMemory_AGenerousLimitChangesNothing(t *testing.T) {
	planned(t, "Documents/old")
	if err := scanFolders(t.Context(), nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, args := range limitedCommands {
		limited(t, "")
		want, wantErr, _ := diskmap(t, args...)
		limited(t, "limit = '1 TiB'")
		out, stderr, code := diskmap(t, args...)
		if args[0] == "scan" || args[0] == "classify" { // they print times and make an index
			want, wantErr = out, ""
		}
		if out != want || out == "" || stderr != wantErr || code != 0 {
			t.Errorf("%v: exit code %d, stderr %q, printed\n%swant\n%s", args, code, stderr, out, want)
		}
	}
}

func TestMemory_ReachedWhileANewIndexIsClassified(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "off") // so that the soft limit of the tests stays
	root, data := setupScan(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	made, err := walk.Scan(t.Context(), walk.Request{Roots: []string{root}, OneFilesystem: true, DataDir: data}, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := contents(t, data)
	err = classifyNew(memlimit.With(t.Context(), 1), "scan", cfg, made.Result, io.Discard)
	if !errors.Is(err, memlimit.ErrReached) || !strings.Contains(err.Error(), "the new index is available, but its classification is pending: ") ||
		!strings.HasSuffix(err.Error(), "run: diskmap classify '"+made.Path+"'") {
		t.Errorf("err = %v", err)
	}
	if path, err := currentIndex(data); err != nil || path != made.Path {
		t.Errorf("current index %s, %v, want %s", path, err, made.Path)
	}
	if _, err := classification(t, data); !errors.Is(err, index.ErrUnclassified) {
		t.Errorf("classification: %v", err)
	}
	if after := contents(t, data); !maps.Equal(before, after) {
		t.Errorf("data_dir changed: %q", list(t, data))
	}
}

func TestMemory_NoPlanIsSaved(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "off") // so that the soft limit of the tests stays
	base := planned(t, "Documents/old")
	replace(t, os.Getenv("DISKMAP_CONFIG"), base+"/drive", drive)
	save := func(limit string) (string, error) {
		limited(t, "limit = '"+limit+"'")
		var out strings.Builder
		err := printPlan(t.Context(), []string{"--save"}, longAgo, connected, &out)
		return out.String(), err
	}
	if out, err := save("1 B"); !errors.Is(err, memlimit.ErrReached) || out != "" || len(list(t, base+"/data/plans*")) != 0 {
		t.Errorf("err = %v, printed %q, left %q", err, out, list(t, base+"/data/plans*"))
	}
	if out, err := save("1 TiB"); err != nil || len(list(t, base+"/data/plans")) != 1 {
		t.Errorf("err = %v, printed %q", err, out)
	}
}

func TestMemory_OtherCommandsIgnoreTheLimit(t *testing.T) {
	_, path, volume := copyable(t, "Documents/old")
	file, err := plan.Read(t.Context(), path)
	if err := errors.Join(err, applyPlan(t.Context(), []string{path, "--approve", file.Code}, longAgo, volume, io.Discard)); err != nil {
		t.Fatal(err)
	}
	commands := []string{"history", "moves", "audit"}
	type output struct {
		out, stderr string
		code        int
	}
	run := func(command string) output {
		out, stderr, code := diskmap(t, command)
		return output{out, stderr, code}
	}
	outputs := map[string]output{}
	for _, command := range commands {
		outputs[command] = run(command)
	}
	says(t, outputs["moves"].out, "~/Documents/old")
	says(t, outputs["audit"].out, "1 move with ") // its drive is not a mounted one
	if got := outputs["history"]; got.code != 0 || got.out == "" {
		t.Errorf("history: %+v", got)
	}
	limited(t, "limit = '1 B'")
	for _, command := range commands {
		if got := run(command); got != outputs[command] {
			t.Errorf("%s: got %+v, want %+v", command, got, outputs[command])
		}
	}
}

func TestMemory_MistakesAreRefused(t *testing.T) {
	data := t.TempDir()
	setup(t, data, "")
	before, after := indexed(t, data, scanEnd, nil), indexed(t, data, scanEnd+1, nil)
	for lines, want := range map[string]string{
		"limt = '4 GiB'":  "config: unknown setting memory.limt. The memory limit goes in limit under [memory]\n",
		"limit = '4 big'": "\"4 big\" is not a size such as \"500 MB\" or \"1 GiB\"\n",
		"limit = ":        "diskmap: load config " + os.Getenv("DISKMAP_CONFIG") + ": toml: ",
	} {
		limited(t, lines)
		for _, args := range [][]string{{"scan"}, {"classify"}, {"report"}, {"duplicates"}, {"plan"}, {"diff"}, {"diff", before, after}} {
			if out, stderr, code := diskmap(t, args...); out != "" || code != 1 || !strings.Contains(stderr, want) {
				t.Errorf("%v: exit code %d, printed %q, stderr %q", args, code, out, stderr)
			}
		}
	}
}

func TestMemory_DiffOfTwoPathsNeedsNoOtherSetting(t *testing.T) {
	data := t.TempDir()
	setup(t, data, "")
	before, after := indexed(t, data, scanEnd, nil), indexed(t, data, scanEnd+1, nil)
	replace(t, os.Getenv("DISKMAP_CONFIG"), data, "relative")
	compared(t, before, after)
	if err := os.Remove(os.Getenv("DISKMAP_CONFIG")); err != nil {
		t.Fatal(err)
	}
	compared(t, before, after)
}

func TestMemory_DoctorShowsTheLimit(t *testing.T) {
	setupScan(t)
	limited(t, "limit = '4 GiB'")
	if out, _, _ := diskmap(t, "doctor"); !strings.Contains(out, "\nok       memory.limit: 4.0 GiB of Go memory. scan, ") {
		t.Errorf("printed\n%s", out)
	}
}
