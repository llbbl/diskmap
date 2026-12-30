package tui

import (
	"testing"

	"github.com/llbbl/diskmap/internal/apply"
	record "github.com/llbbl/diskmap/internal/moves"
	moves "github.com/llbbl/diskmap/internal/plan"
)

func TestApply_PlanWithWhatIsAlreadyThere(t *testing.T) {
	for name, tc := range map[string]struct {
		copies bool
		work   string
	}{
		"next to a copy": {true, "copy the entries, and to read and record what is already there"},
		"alone":          {false, "read and record what is already there"},
	} {
		t.Run(name, func(t *testing.T) {
			a, p, _ := setupCopy(t)
			res, _ := everything("/home/me")
			seen := entry("album")
			seen.Adopt, seen.DestinationName, seen.Files = true, "nas", 3
			res.Plan.Seen = []moves.Entry{seen}
			if !tc.copies {
				res.Plan.Entries = nil
			}
			a.checker = fake(res, nil)
			a.press("r")
			a.shows("Already at the destination, not verified: 1 folder", res.Plan.SeenNote(), "at /mnt/archive/album on nas, 3 files", "Press c to "+tc.work+". The originals stay.")
			if tc.copies {
				a.hides(moves.Nothing)
				a.shows("To nas at /mnt/archive")
			} else {
				a.hides("To nas at /mnt/archive")
				a.shows(moves.Nothing)
			}

			a.press("c")
			a.shows("Press y to "+tc.work+", as diskmap apply does. Esc goes back.", "What is already there is read and compared on both sides, and nothing is written to it.")
			a.press("esc")
			next := a.startCopying(p)
			for _, step := range []struct {
				phase apply.Phase
				want  string
			}{{apply.Copying, "1.0 MiB of 4.0 MiB read at the source"}, {apply.Reading, "1.0 MiB of 4.0 MiB read at the destination"}, {apply.Copied, "Compared and recorded"}} {
				p.req.Progress(apply.Progress{Entry: seen, Phase: step.phase, Bytes: 1 << 20})
				next = a.send(next())
				a.shows("Comparing ~/Documents/album, 4.0 MiB", "with what is at /mnt/archive/album", step.want, "Copied or recorded so far: ")
			}
			p.res = apply.Result{Adopted: []moves.Entry{seen}}
			close(p.resume)
			a.settle(next)
			a.shows("Read and recorded 1 folder with 4.0 MiB, not copied. Both sides have the same contents.")
			a.hides("Nothing was copied.")
		})
	}
}

func TestApply_CopiedBack(t *testing.T) {
	a, _, _ := setupCopy(t)
	res, _ := everything("/home/me")
	res.Before = []record.Move{
		{Source: "/home/me/one", Destination: "/mnt/archive/one", Kind: moves.Folder, State: record.Returned, ReturningAt: 1},
		{Source: "/home/me/two", Destination: "/mnt/archive/two", Kind: moves.Folder, State: record.Done, ReturningAt: 1},
	}
	a.checker = fake(res, nil)
	a.press("r")
	a.shows("Copied back, or a copy back began. This plan doesn't copy these again, and removes nothing at their original place:",
		"/home/me/one", "/home/me/two", "A copy back to the original place began and isn't recorded as finished.")
}
