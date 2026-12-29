package main

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/text"
)

func checkSetup(args []string) error {
	flags := newFlags("doctor", usageDoctor)
	withLinks := flags.Bool("links", false, "also look for broken symlinks among those in the current index")
	all := flags.Bool("all", false, "with --links, show every symlink found, not only the first of each section")
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() != 0 {
		return usageError{errors.New("usage: " + usageDoctor)}
	}
	if *all && !*withLinks {
		return usageError{errors.New("--all needs --links. usage: " + usageDoctor)}
	}
	var findings []doctor.Finding
	var links *doctor.Links
	if *withLinks {
		limit := topRows
		if *all {
			limit = 0
		}
		if err := stoppable(func(ctx context.Context) (err error) {
			findings, links, err = doctor.CheckLinks(ctx, limit)
			return err
		}); err != nil {
			return err
		}
	} else {
		findings = doctor.Check()
	}
	var code int
	if *asJSON {
		var result envelope
		result, code = doctorJSON(findings, links)
		if err := writeJSON(os.Stdout, result); err != nil {
			return err
		}
	} else if code = doctor.Report(os.Stdout, findings); links != nil {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		p := printer{home: home}
		p.links(links)
		if _, err := io.WriteString(os.Stdout, p.String()); err != nil {
			return err
		}
	}
	// The findings already say what is wrong, so there is no error to print after them.
	if code != 0 {
		os.Exit(code)
	}
	return nil
}

func (p *printer) links(l *doctor.Links) {
	p.WriteString("\nSymlinks in the index " + text.Clean(l.Index) + "\n")
	p.line(2, "Scanned %s. The symlinks listed then were looked at just now.", minute(l.FinishedAt))
	p.line(2, "Fine: %s", humanize.Comma(l.Fine))
	p.line(2, "Changed since the scan, so gone or no longer a symlink: %s", humanize.Comma(l.Changed))
	p.line(2, "Could not be checked: %s", humanize.Comma(l.Unreadable))
	p.linkRows("Target on a drive or share that is not connected or gives no answer", l.Away)
	p.linkRows("Broken, because nothing is at the target", l.Broken)
}

func (p *printer) linkRows(title string, s doctor.LinkSection) {
	p.line(2, "%s: %s", title, humanize.Comma(s.Total))
	for _, row := range s.Rows {
		p.WriteString("    " + text.Clean(text.Short(p.home, row.Path)) + " -> " + text.Clean(row.Target) + "\n")
	}
	if more := s.Total - int64(len(s.Rows)); more > 0 {
		p.line(4, "and %s more", humanize.Comma(more))
	}
}

type jsonLinks struct {
	Index              jsonPath        `json:"index"`
	FinishedAt         *time.Time      `json:"finished_at"`
	TotalCount         int64           `json:"total_count"`
	FineCount          int64           `json:"fine_count"`
	ChangedCount       int64           `json:"changed_count"`
	UnreadableCount    int64           `json:"unreadable_count"`
	TargetNotConnected jsonLinkSection `json:"target_not_connected"`
	Broken             jsonLinkSection `json:"broken"`
}

type jsonLinkSection struct {
	TotalCount int64      `json:"total_count"`
	Truncated  bool       `json:"truncated"`
	Rows       []jsonLink `json:"rows"`
}

type jsonLink struct {
	Link   jsonPath `json:"link"`
	Target jsonPath `json:"target"`
}

func linksJSON(l *doctor.Links) *jsonLinks {
	if l == nil {
		return nil
	}
	section := func(s doctor.LinkSection) jsonLinkSection {
		rows := []jsonLink{}
		for _, row := range s.Rows {
			rows = append(rows, jsonLink{newJSONPath(row.Path), newJSONPath(row.Target)})
		}
		return jsonLinkSection{s.Total, s.Total > int64(len(rows)), rows}
	}
	return &jsonLinks{newJSONPath(l.Index), jsonTime(l.FinishedAt), l.Total(), l.Fine, l.Changed, l.Unreadable, section(l.Away), section(l.Broken)}
}
