package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
)

func listMoves(args []string, out io.Writer) error {
	flags := newFlags("moves", usageMoves)
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() != 0 {
		return usageError{errors.New("usage: " + usageMoves)}
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	list, err := moves.Read(cfg.DataDir, cfg.Path)
	if err != nil {
		return errors.New(text.Clean(err.Error()))
	}
	if *asJSON {
		return writeJSON(out, movesJSON(list))
	}
	p := printer{home: home}
	for _, note := range list.Notes {
		p.WriteString("Warning: " + text.Clean(note) + "\n") // not wrapped, so that its paths can be copied
	}
	for _, m := range list.Moves {
		source, to := text.Clean(plan.Entry{Source: m.Source, Kind: m.Kind}.Place(home)), "to"
		if m.Adopted {
			source, to = "adopted  "+source, "at"
		}
		if m.Returning() {
			source = "copy back not finished  " + source
		}
		_, _ = fmt.Fprintf(&p, "%s  %-8s  %10s  %s  %s %s %s\n", time.Unix(0, m.At[moves.Copying]).Format("2006-01-02 15:04"),
			m.State, text.Size(m.Bytes), text.Clean(m.ID), source, to, text.Clean(m.Destination))
	}
	if len(list.Moves) == 0 {
		p.noMoves(list.Notes)
	} else {
		p.line(0, "To compare the copies with this record, run: diskmap audit")
	}
	_, err = io.WriteString(out, p.String())
	return err
}

func (p *printer) noMoves(notes []string) {
	if len(notes) > 0 {
		p.line(0, "The file that could be read has no moves.")
	} else {
		p.line(0, "Nothing was moved yet. Moves of rust-targets are not in this list.")
	}
}
