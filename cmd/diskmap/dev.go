package main

import (
	"context"
	"errors"
	"io"

	"github.com/llbbl/diskmap/internal/report"
)

func printDev(ctx context.Context, args []string, out io.Writer) error {
	flags := newFlags("dev", usageDev)
	all := flags.Bool("all", false, "show every row, not only the largest of each category")
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() > 1 {
		return usageError{errors.New("usage: " + usageDev)}
	}
	return writeReport(ctx, flags.Args(), *all, *asJSON, report.Request{Inventory: true}, out)
}

func (p *printer) inventory(ctx context.Context, r *report.Report) error {
	title, lines, notes := r.InventoryText(r.Inventory())
	if r.BelowHome {
		notes = append(notes, report.InventoryBelowHomeNote)
	}
	p.line(0, "\n%s", title)
	for _, line := range lines {
		p.WriteString("  " + line + "\n")
	}
	for _, note := range notes {
		p.line(2, "%s", note)
	}
	for _, s := range report.InventorySections {
		if r.Total(s, 0).Rows == 0 {
			continue
		}
		if err := p.section(ctx, r, s); err != nil {
			return err
		}
	}
	unused, err := r.MaybeUnused(ctx)
	if err != nil {
		return err
	}
	if title, lines := r.MaybeUnusedText(unused); len(lines) > 0 {
		p.line(0, "\n%s", title)
		for _, line := range lines {
			p.line(2, "%s", line)
		}
	}
	p.line(0, "\n%s", report.InventoryNote)
	return nil
}
