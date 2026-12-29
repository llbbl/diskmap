package apply

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

func TestCheck_Approval(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/plan.json"
	must(t, os.WriteFile(path, []byte(`{"format": 2, "entries": [{"id": "1"}, {"id": "2"}]}`), 0o600))
	file := must1(plan.Read(t.Context(), path))
	changes := Line{Text: "The code changes when the file changes."}
	one, two := make([]moves.Move, 1), make([]moves.Move, 2)
	for name, tc := range map[string]struct {
		checked Checked
		want    []Line
		code    string
	}{
		"holds":             {Checked{Plan: &plan.Plan{}}, []Line{{}, {Text: "The plan still holds. Approval code: " + file.Code}, changes}, file.Code},
		"partly copied":     {Checked{Plan: &plan.Plan{}, Before: one}, []Line{{}, {Text: "The plan still holds. Approval code: " + file.Code}, changes}, file.Code},
		"only interrupted":  {Checked{Before: one, Interrupted: one}, []Line{{Text: "Approval code: " + file.Code}, changes}, file.Code},
		"everything copied": {Checked{Before: two}, []Line{{Text: "Everything in this plan was copied before."}, {Text: Untouched}}, ""},
	} {
		if lines, code := tc.checked.Approval(file); !slices.Equal(lines, tc.want) || code != tc.code {
			t.Errorf("%s: %+v, code %q", name, lines, code)
		}
	}
}

func TestCheck_Removals(t *testing.T) {
	t.Parallel()
	move := func(name, root string, state moves.State) moves.Move {
		return moves.Move{Source: "/homes/me/" + name, Root: root, Destination: root + "/" + name, VolumeUUID: "U-1", Kind: plan.Folder, State: state}
	}
	checked := Checked{Removable: []moves.Move{move("e", "/drive/other", moves.Verified), move("d", "/drive/there", moves.Removing),
		move("c", "/drive/away", moves.Verified), move("b", "/drive/away", moves.Verified), move("a", "/drive/done", moves.Done)}}
	lookups := map[string]int{}
	lines := checked.Removals("/homes/me", func(root string) (mount.Volume, error) {
		lookups[root]++
		switch root {
		case "/drive/there":
			return mount.Volume{Mounted: true, UUID: "U-1"}, nil
		case "/drive/other":
			return mount.Volume{Mounted: true, UUID: "U-2"}, nil
		}
		return mount.Volume{}, os.ErrNotExist
	})
	var away []string // the targets with a note below them
	for i, l := range lines {
		if strings.HasPrefix(l.Text, "The drive with this copy isn't") {
			away = append(away, lines[i-1].Text)
		}
	}
	if want := []string{"to /drive/away/b", "to /drive/away/c", "to /drive/other/e"}; !slices.Equal(away, want) {
		t.Errorf("notes at %q, want %q", away, want)
	}
	if want := map[string]int{"/drive/away": 1, "/drive/there": 1, "/drive/other": 1}; !maps.Equal(lookups, want) {
		t.Errorf("lookups %v, want %v", lookups, want)
	}
}

func TestRemoval_LinesReturnWhyItEnded(t *testing.T) {
	t.Parallel()
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	why, one := errors.New("why\x1b"), []Originals{{}}
	for name, tc := range map[string]struct {
		ctx  context.Context
		res  Removal
		err  error
		want string
	}{
		"refused":          {t.Context(), Removal{}, why, `nothing was removed: why\x1b`},
		"stopped before":   {stopped, Removal{}, context.Canceled, "nothing was removed: stopped: context canceled"},
		"stopped":          {stopped, Removal{Left: one}, context.Canceled, "stopped before the removal was finished: context canceled"},
		"left":             {t.Context(), Removal{Gone: one, Left: one}, why, "the removal isn't finished for 1 folder"},
		"failed at last":   {t.Context(), Removal{Gone: one}, why, `why\x1b`},
		"stopped too late": {stopped, Removal{Gone: one}, nil, ""},
	} {
		lines, err := tc.res.Lines(tc.ctx, "/homes/me", tc.err)
		got := ""
		if err != nil {
			got = err.Error()
		}
		if none := len(tc.res.Gone)+len(tc.res.Left) == 0; got != tc.want || none != (len(lines) == 0) {
			t.Errorf("%s: %q with %+v, want %q", name, got, lines, tc.want)
		}
	}
}
