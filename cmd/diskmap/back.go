package main

import (
	"context"
	"errors"
	"io"
	"math"
	"os"

	"github.com/charmbracelet/x/term"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
)

// moveBack checks whether a move can be copied back, or if the code for that is given, does it. It returns an error if the
// move can't be copied back, so that the exit code shows it.
func moveBack(ctx context.Context, args []string, volume volumeLookup, out io.Writer) error {
	flags := newFlags("back", usageBack)
	var approve *string // an empty code is wrong, not missing
	flags.Func("approve", "copy the move back, if `code` is the approval code that the check printed", func(s string) error {
		approve = &s
		return nil
	})
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	id, count := flags.Arg(0), flags.NArg()
	if count > 1 { // package flag stops at the ID
		if err := flags.Parse(flags.Args()[1:]); err != nil {
			return usageError{err}
		}
		count = 1 + flags.NArg()
	}
	if wantsJSON(args) && approve != nil {
		return usageError{errors.New("--json is only for the check, not for --approve. Nothing was copied")}
	}
	if count != 1 {
		return usageError{errors.New("usage: " + usageBack)}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if approve != nil {
		limit, err := config.MemoryLimit()
		if err != nil {
			return apply.Explain(ctx, "stopped", err)
		}
		return copyBack(ctx, apply.Request{Home: home, Volume: volume, MemoryLimit: limit}, id, *approve, out)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	b, err := apply.CheckBack(ctx, cfg, volume, id)
	result := backJSON(b)
	p := printer{home: home}
	p.lines(apply.Warnings(b.Notes))
	if err != nil {
		err = apply.Explain(ctx, "the check was stopped", err)
		result.Status, result.Error, result.Data = statusError, errorJSON(err), nil
	} else {
		use := map[string]string{apply.RunCopy: "To copy this back, run:", apply.RunFinish: "To finish it, run:", apply.RunCleanUp: "To remove it, run:"}[b.Next]
		p.withCode(b.Lines(home), b.Code, use, "  diskmap back "+b.Move.ID+" --approve ")
		if len(b.Obstacles) > 0 {
			err = errors.New("this move can't be copied back now")
			result.Status = statusProblems
		}
	}
	if *asJSON {
		if err = errors.Join(err, writeJSON(out, result)); err != nil {
			return shownError{err}
		}
		return nil
	}
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

func copyBack(ctx context.Context, req apply.Request, id, code string, out io.Writer) error {
	file, _ := out.(*os.File)
	shown := copying{out: out, home: req.Home, live: file != nil && term.IsTerminal(file.Fd())}
	req.Progress = shown.progress
	b, err := apply.CopyBack(ctx, req, id, code)
	shown.clear()
	p := printer{home: req.Home}
	p.lines(apply.Warnings(b.Notes))
	p.lines(b.Outcome(err))
	if err != nil {
		err = apply.Explain(ctx, "stopped", err)
	}
	_, failed := io.WriteString(out, p.String())
	return errors.Join(err, failed)
}

type jsonBack struct {
	jsonMove
	Next       *string       `json:"next"`
	FileCount  int64         `json:"file_count"`
	Refusals   []jsonMessage `json:"refusals"`
	MountPoint *string       `json:"mount_point"`
	FreeBytes  *int64        `json:"free_bytes"`
	NotKept    []string      `json:"not_kept"`
}

func backJSON(b apply.Back) envelope {
	data := jsonBack{jsonMove: moveJSON(b.Move), Next: orNull(b.Next), FileCount: b.Move.Files, Refusals: []jsonMessage{}, NotKept: append([]string{}, b.NotKept...)}
	for _, o := range b.Obstacles {
		data.Refusals = append(data.Refusals, jsonMessage{o.Code, o.Reason + " " + o.Advice})
	}
	if b.To != nil {
		free := int64(min(b.To.Free, math.MaxInt64))
		data.MountPoint, data.FreeBytes = orNull(b.To.MountPoint), &free
	}
	warnings := recordWarnings(b.Notes)
	for _, w := range b.Warnings {
		warnings = append(warnings, jsonMessage{w.Code, w.Reason + " " + w.Advice})
	}
	return envelope{Command: "back", Status: statusOK, Data: data, Warnings: warnings}
}
