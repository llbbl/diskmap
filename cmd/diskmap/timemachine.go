package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/text"
)

const (
	backupNote = `"Included" means that Time Machine does not report the path as excluded right now. ` +
		"It can say that of a path that it never copies, such as a system folder. It does not mean that a backup exists, ran or can be restored."
	backupLimits = "This is only about these paths. Something inside an included folder can still be excluded."
	backupSwitch = "diskmap can't tell whether Time Machine is turned on."

	modePaths = "paths"
	modeKnown = "known"
)

// notSupportedError marks a command that this system can't run.
type notSupportedError string

func (e notSupportedError) Error() string { return string(e) }

func printBackups(ctx context.Context, args []string, ask doctor.AskExcluded, out io.Writer) error {
	flags := newFlags("timemachine", usageTimeMachine)
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if ask == nil {
		return notSupportedError(doctor.NoTimeMachine)
	}
	var paths []string
	for i, arg := range flags.Args() {
		if i > 0 && strings.HasPrefix(arg, "--") { // package flag stops at the first path
			return usageError{errors.New("flags go before the paths, and a path that starts with -- needs ./ in front. usage: " + usageTimeMachine)}
		}
		if arg == "" { // such as from an unset variable, which must not mean the working directory
			return usageError{errors.New("a path is empty. usage: " + usageTimeMachine)}
		}
		path, err := filepath.Abs(arg)
		if err != nil {
			return err
		}
		paths = append(paths, path)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	mode := modePaths
	var notes []string
	if len(paths) == 0 {
		mode = modeKnown
		paths, notes = knownPlaces(cfg)
	}
	found := doctor.BackupOf(ctx, cfg, paths, ask)
	if ctx.Err() != nil {
		return fmt.Errorf("the check stopped: %w", ctx.Err())
	}
	if *asJSON {
		return writeJSON(out, backupsJSON(mode, found, notes))
	}
	p := printer{home: home}
	p.backups(mode, found, notes)
	_, err = io.WriteString(out, p.String())
	return err
}

// knownPlaces returns each place in the config and each copy of a finished move once, and what is wrong
// with the record of moves.
func knownPlaces(cfg *config.Config) (places, notes []string) {
	all := append([]string{cfg.Path}, cfg.Protect.Paths...)
	for _, name := range slices.Sorted(maps.Keys(cfg.Destinations)) {
		d := cfg.Destinations[name]
		for _, source := range slices.Sorted(maps.Keys(d.Mirror)) {
			all = append(all, source, d.Mirror[source])
		}
		if d.RustTargets != "" {
			all = append(all, d.RustTargets)
		}
	}
	list, err := moves.Read(cfg.DataDir, cfg.Path)
	if notes = list.Notes; err != nil {
		notes = append(notes, err.Error())
	}
	for _, m := range list.Moves {
		if m.State == moves.Done {
			all = append(all, m.Destination)
		}
	}
	for _, path := range all {
		if !slices.Contains(places, path) {
			places = append(places, path)
		}
	}
	return places, notes
}

func countBackups(found []doctor.Backup) map[doctor.BackupStatus]int {
	counts := map[doctor.BackupStatus]int{}
	for _, b := range found {
		counts[b.Status]++
	}
	return counts
}

func (p *printer) backups(mode string, found []doctor.Backup, notes []string) {
	for _, note := range notes {
		p.WriteString("Warning: " + text.Clean(note) + "\n") // not wrapped, so that its paths can be copied
	}
	p.line(0, "%s", backupNote)
	if mode == modeKnown {
		p.line(0, "These are the config file, protected paths, mirrored folders and their targets, Rust target folders, and the copies of finished moves.")
	}
	p.WriteString("\n")
	shown := func(path string) string { return text.Clean(text.Short(p.home, path)) }
	width := 0 // of the column before the reasons, which only a longer path pushes aside
	for _, b := range found {
		if b.Status == doctor.BackupUnknown {
			width = min(max(width, ansi.StringWidth(shown(b.Path))), 40)
		}
	}
	for _, b := range found {
		path, why, asked := shown(b.Path), "", ", which is what was asked about"
		if b.Status == doctor.BackupUnknown {
			why = strings.Repeat(" ", max(0, width-ansi.StringWidth(path))+4) + text.Clean(b.Detail)
			asked = "" // some of these never got as far as a question
		}
		_, _ = fmt.Fprintf(p, "  %-8s  %s%s\n", b.Status, path, why)
		if b.Resolved != "" && b.Resolved != b.Path {
			p.WriteString(strings.Repeat(" ", 14) + "leads to " + shown(b.Resolved) + asked + "\n")
		}
	}
	counts := countBackups(found)
	p.WriteString("\n")
	p.line(0, "%d included, %d excluded, %d unknown", counts[doctor.BackupIncluded], counts[doctor.BackupExcluded], counts[doctor.BackupUnknown])
	p.line(0, "%s", backupLimits)
	p.line(0, "%s", backupSwitch)
}
