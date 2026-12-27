package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/text"
)

// applyPlan only checks a saved plan so far.
func applyPlan(ctx context.Context, args []string, lastUsed report.LastUsed, volume volumeLookup, out io.Writer) error {
	flags := newFlags("apply", usageApply)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: " + usageApply)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	var checked *plan.Plan
	file, err := plan.Read(ctx, flags.Arg(0))
	if err == nil {
		checked, err = file.Check(ctx, plan.Request{Home: home, Config: cfg, LastUsed: lastUsed, Volume: volume})
	}
	var refused plan.Refused
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("the check was stopped, and nothing was moved: %w", ctx.Err())
	case errors.As(err, &refused):
		var why strings.Builder
		for _, reason := range refused {
			why.WriteString("\n  " + text.Clean(reason))
		}
		return errors.New("the plan no longer holds, so nothing was approved or moved:" + why.String())
	case err != nil:
		return errors.New(text.Clean(err.Error()))
	}
	p := printer{home: home}
	p.plan(checked)
	p.line(0, "\nThe plan still holds. Approval code: %s", file.Code)
	p.line(0, "The code changes when the file changes.")
	_, err = io.WriteString(out, p.String())
	return err
}
