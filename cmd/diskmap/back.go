package main

import (
	"context"
	"errors"
	"io"
	"math"
	"os"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/config"
)

// checkBack returns an error if the move can't be copied back, so that the exit code shows it.
func checkBack(ctx context.Context, args []string, volume volumeLookup, out io.Writer) error {
	flags := newFlags("back", usageBack)
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() != 1 {
		return usageError{errors.New("usage: " + usageBack)}
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	b, err := apply.CheckBack(ctx, cfg, volume, flags.Arg(0))
	result := backJSON(b)
	p := printer{home: home}
	p.lines(apply.Warnings(b.Notes))
	if err != nil {
		err = apply.Explain(ctx, "the check was stopped", err)
		result.Status, result.Error, result.Data = statusError, errorJSON(err), nil
	} else {
		p.lines(b.Lines(home))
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

type jsonBack struct {
	jsonMove
	FileCount  int64         `json:"file_count"`
	Refusals   []jsonMessage `json:"refusals"`
	MountPoint *string       `json:"mount_point"`
	FreeBytes  *int64        `json:"free_bytes"`
	NotKept    []string      `json:"not_kept"`
}

func backJSON(b apply.Back) envelope {
	data := jsonBack{jsonMove: moveJSON(b.Move), FileCount: b.Move.Files, Refusals: []jsonMessage{}, NotKept: append([]string{}, b.NotKept...)}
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
