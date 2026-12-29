package main

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/text"
)

const (
	backupTopic = "Time Machine exclusions"
	backupLimit = 5 * time.Second // for the whole finding, because each drive and lookup on its own can take that long
	maxExamples = 3
)

// timeMachine is a variable so that no test asks the real one.
var timeMachine = doctor.TimeMachine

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
	// Without a config, nothing else is checked.
	unloaded := slices.ContainsFunc(findings, func(f doctor.Finding) bool { return f.Subject == "config" && f.Level == doctor.Fail })
	if ask := timeMachine(); ask != nil && !unloaded {
		findings = append(findings, backupFinding(ask, backupLimit))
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

// backupFinding is never a failure, so it changes neither the status nor the exit code.
func backupFinding(ask doctor.AskExcluded, limit time.Duration) doctor.Finding {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	done := make(chan doctor.Finding, 1)
	// Reading from a dead share can't be cancelled, so this doesn't wait for the goroutine to end.
	go func() { done <- keptFinding(ctx, ask) }()
	select {
	case f := <-done:
		if ctx.Err() == nil {
			return f
		}
	case <-ctx.Done():
	}
	return doctor.Finding{Level: doctor.Unknown, Subject: backupTopic, Message: "not known, because there was no answer within " + limit.String(),
		Fix: `To wait longer, run "diskmap timemachine".`}
}

func keptFinding(ctx context.Context, ask doctor.AskExcluded) doctor.Finding {
	f := doctor.Finding{Level: doctor.OK, Subject: backupTopic}
	cfg, err := config.Load()
	if err != nil {
		f.Level, f.Message = doctor.Unknown, "not known: "+err.Error()
		return f
	}
	k := knownPlaces(ctx, cfg)
	rows := k.merge(doctor.BackupOf(ctx, cfg, k.paths(), ask))
	excluded, unknown := expected(rows, doctor.BackupExcluded), expected(rows, doctor.BackupUnknown)
	total := len(excluded) + len(unknown) + len(expected(rows, doctor.BackupIncluded))
	f.Message = "places that diskmap expects to be kept: " + humanize.Comma(int64(total)) +
		". Reported as excluded: " + examples(excluded) + ". Not known: " + examples(unknown)
	if len(k.notes) > 0 {
		f.Message += ". Some places could be missing from this"
	}
	const all = `For the full list, run "diskmap timemachine".`
	switch {
	case len(excluded) > 0:
		f.Level, f.Fix = doctor.Warn, backupReview+" "+all
	case len(unknown) > 0:
		f.Level, f.Fix = doctor.Unknown, all
	case len(k.notes) > 0:
		f.Level, f.Fix = doctor.Unknown, all
		f.Message += ": " + text.Clean(k.notes[0].Message)
	default:
		f.Message += ". " + backupSwitch
	}
	return f
}

// examples returns the number of rows with the first few of their paths.
func examples(rows []backupRow) string {
	var shown []string
	for _, row := range rows[:min(len(rows), maxExamples)] {
		why := row.Detail
		if row.Reason == doctor.ReasonToolFailed { // the detail is a raw error, which the full list has
			why = "Time Machine could not be asked or its answer can't be read"
		}
		example := text.Clean(row.Path)
		if why != "" {
			example += ", because " + text.Clean(why)
		}
		shown = append(shown, example)
	}
	count := humanize.Comma(int64(len(rows)))
	if len(shown) == 0 {
		return count
	}
	if more := len(rows) - len(shown); more > 0 {
		shown = append(shown, humanize.Comma(int64(more))+" more")
	}
	return count + " (" + strings.Join(shown, "; ") + ")"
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
