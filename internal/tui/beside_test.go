package tui

import (
	"errors"
	"os"
	"testing"

	tea "charm.land/bubbletea/v2"

	moves "github.com/llbbl/diskmap/internal/plan"
)

func TestPreview_KeptBeside(t *testing.T) {
	a, _, _ := setupPlan(t, "Documents/old")
	a.press("p")
	a.send(tea.WindowSizeMsg{Width: 600, Height: 60})
	e := &a.preview.plan.Entries[0]
	e.Destination = "/mnt/nas/old\x1b (diskmap 2020-05-31)"
	e.Warnings = []string{moves.WarnKeptBeside + "/mnt/nas/old\x1b, so this is kept beside it"}
	a.shows("(1 warning)")
	a.seekRow("~/Documents/old")
	a.shows(`to /mnt/nas/old\x1b (diskmap 2020-05-31)`, `Warning: something that isn't known to be the same is already at /mnt/nas/old\x1b, so this is kept beside it.`)
}

func TestPreview_LeavesOutWhatIsRecorded(t *testing.T) {
	a, _, target := setupReal(t, "old")
	a.press("a", "enter", "c", "y")
	a.shows("Copied and checked 1 folder")
	conf := os.Getenv("DISKMAP_CONFIG")
	body, err := os.ReadFile(conf)
	if err := errors.Join(err, os.WriteFile(conf, append(body, "[destinations.nas.taken]\n\"~/Documents\" = \"keep-both\"\n"...), 0o600)); err != nil {
		t.Fatal(err)
	}
	sparse(t, target+"/diskmap-test/old/.DS_Store", 6, 1)
	a.settle(a.loadPreview(map[string]bool{}))
	a.send(tea.WindowSizeMsg{Width: 600, Height: 60})
	if p := a.preview.plan; p == nil || len(p.All()) != 0 || p.RecordNote == "" {
		t.Errorf("%+v, %v", p, a.preview.err)
	}
}
