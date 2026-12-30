package main

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/duplicates"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/report"
)

type jsonTotal struct {
	TotalCount     int   `json:"total_count"`
	AllocatedBytes int64 `json:"allocated_bytes"`
}

func totalJSON(t report.Total) jsonTotal { return jsonTotal{t.Rows, t.Allocated} }

type jsonSplitTotal struct {
	jsonTotal
	ProtectedBytes int64 `json:"protected_bytes"`
}

func splitJSON(t report.Total) jsonSplitTotal { return jsonSplitTotal{totalJSON(t), t.Protected} }

type jsonSection struct {
	jsonSplitTotal
	Truncated bool  `json:"truncated"`
	Rows      []any `json:"rows"`
}

type jsonEstimated struct {
	jsonSection
	Estimate *jsonEstimate `json:"estimate"`
}

type jsonEstimate struct {
	ReclaimableBytes int64    `json:"reclaimable_bytes"`
	KeptByLinksBytes int64    `json:"kept_by_links_bytes"`
	Unsure           []string `json:"unsure"`
}

type jsonScanned struct {
	Index      jsonPath   `json:"index"`
	FinishedAt *time.Time `json:"finished_at"`
	AgesUntil  *time.Time `json:"ages_until"`
}

type jsonReport struct {
	jsonScanned
	Rules   jsonRules     `json:"rules"`
	Stale   jsonEstimated `json:"stale"`
	Active  jsonTotal     `json:"active"`
	Unclear jsonUnclear   `json:"unclear"`
	Caches  jsonEstimated `json:"caches"`
	Unused  jsonUnused    `json:"unused"`
	Review  jsonSection   `json:"review"`
}

type jsonRules struct {
	StaleDays      int64 `json:"stale_days"`
	NASAfterDays   int64 `json:"nas_after_days"`
	MinUnusedBytes int64 `json:"min_unused_bytes"`
}

type jsonUnclear struct {
	jsonSection
	Reasons []jsonReason `json:"reasons"`
}

type jsonReason struct {
	Reason index.Unknown `json:"reason"`
	jsonTotal
}

// jsonUse says what is known about the last use of the rows, and what was left out for a recent one.
type jsonUse struct {
	WithLastUse     jsonSplitTotal `json:"with_last_use"`
	WithoutLastUse  jsonSplitTotal `json:"without_last_use"`
	UsedRecently    jsonTotal      `json:"used_recently"`
	ChangedRecently jsonTotal      `json:"changed_recently"`
}

type jsonUnused struct {
	jsonEstimated
	jsonUse
	UndecidedCount int `json:"undecided_count"`
}

type jsonRow struct {
	jsonPath
	AllocatedBytes int64     `json:"allocated_bytes"`
	ProtectedBy    *jsonPath `json:"protected_by"`
	Message        string    `json:"message"`
}

type jsonFolder struct {
	jsonRow
	FilesOnly  bool `json:"files_only"`
	Incomplete bool `json:"incomplete"`
}

type jsonBuild struct {
	jsonFolder
	Holds           []string       `json:"holds"`
	LastActivityAt  *time.Time     `json:"last_activity_at"`
	IdleDays        *int64         `json:"idle_days"`
	ActivityUnknown *index.Unknown `json:"activity_unknown"`
}

type jsonCache struct {
	jsonFolder
	InUse   bool    `json:"in_use"`
	Command *string `json:"command"`
}

type jsonUnusedFolder struct {
	jsonFolder
	NewestFileAt   *time.Time     `json:"newest_file_at"`
	AgeDays        int64          `json:"age_days"`
	LastUsedAt     *time.Time     `json:"last_used_at"`
	LastUseUnknown *index.Unknown `json:"last_use_unknown"`
	LargeFileCount int            `json:"large_file_count"`
	DatedFileCount int            `json:"dated_file_count"`
}

type jsonLargeFile struct {
	jsonRow
	ModifiedAt         *time.Time     `json:"modified_at"`
	AgeDays            int64          `json:"age_days"`
	LastUsedAt         *time.Time     `json:"last_used_at"`
	LastUseUnknown     *index.Unknown `json:"last_use_unknown"`
	MirrorDestinations []string       `json:"mirror_destinations"`
}

type jsonFiles struct {
	jsonScanned
	Days           int64        `json:"days"`
	MinUnusedBytes int64        `json:"min_unused_bytes"`
	Files          jsonSection  `json:"files"`
	NotModified    []jsonWindow `json:"not_modified"`
	jsonUse
	WithRoute    jsonSplitTotal `json:"with_route"`
	WithoutRoute jsonSplitTotal `json:"without_route"`
	Undecided    jsonReason     `json:"undecided"`
	TooSmall     jsonTotal      `json:"too_small"`
	InPackages   jsonTotal      `json:"in_packages"`
	InOldFolders jsonTotal      `json:"in_old_folders"`
}

type jsonWindow struct {
	Days int64 `json:"days"`
	jsonTotal
}

// orNull returns nil for a zero value, which stands for an unknown or missing one.
func orNull[T comparable](v T) *T {
	if v == *new(T) {
		return nil
	}
	return &v
}

// reportJSON has the same rows as printer.report.
func reportJSON(ctx context.Context, req report.Request, all bool, problems []string) (envelope, error) {
	r, err := report.Open(ctx, req)
	if err != nil {
		return envelope{}, err
	}
	defer func() { _ = r.Close() }() // it was only read

	end := r.Summary.FinishedAt
	scanned := jsonScanned{newJSONPath(req.Path), jsonTime(end), jsonTime(r.AsOf)}
	var warnings []jsonMessage
	if !r.AsOf.Equal(end) {
		warnings = append(warnings, jsonMessage{codeScanEnd, r.About()})
	}
	for _, problem := range problems {
		warnings = append(warnings, jsonMessage{codeUnprotected, problem})
	}
	if r.RulesChanged {
		warnings = append(warnings, jsonMessage{codeRules, report.RulesNote + " " + classify.Command(req.Path)})
	}
	if r.BelowHome {
		note := report.BelowHomeNote
		if req.Inventory {
			note = report.InventoryBelowHomeNote
		}
		warnings = append(warnings, jsonMessage{codeBelowHome, note})
	}

	j := &sections{ctx: ctx, r: r, all: all}
	result := envelope{Status: statusOK, Warnings: warnings}
	switch {
	case req.Files != nil:
		result.Command, result.Data = "files", j.files(scanned)
	case req.Inventory:
		result.Command, result.Data = "dev", j.dev(scanned)
	default:
		result.Command, result.Data = "report", j.folders(scanned)
	}
	return result, j.err
}

// sections makes the JSON of one report. The first error stays in err, and ends the reading.
type sections struct {
	ctx context.Context
	r   *report.Report
	all bool
	err error
}

func (j *sections) folders(scanned jsonScanned) jsonReport {
	r := j.r
	data := jsonReport{jsonScanned: scanned, Rules: jsonRules{r.Rules.StaleDays, r.Rules.NASAfterDays, int64(r.Rules.MinUnusedSize)}}
	data.Stale = j.estimated(report.Stale, buildJSON)
	data.Active = totalJSON(r.Total(report.Active, 0))
	data.Unclear = jsonUnclear{j.section(report.Unclear, buildJSON), []jsonReason{}}
	reasons := r.Reasons()
	for _, reason := range slices.Sorted(maps.Keys(reasons)) {
		data.Unclear.Reasons = append(data.Unclear.Reasons, jsonReason{reason, totalJSON(reasons[reason])})
	}
	data.Caches = j.estimated(report.Caches, func(row report.Row) any {
		return jsonCache{folderJSON(row), row.InUse, orNull(row.Command)}
	})
	data.Unused.jsonEstimated = j.estimated(report.Unused, unusedJSON)
	data.Unused.jsonUse, data.Unused.UndecidedCount = j.use(report.Unused), r.Undecided
	data.Review = j.section(report.Review, func(row report.Row) any { return folderJSON(row) })
	return data
}

func (j *sections) files(scanned jsonScanned) jsonFiles {
	section := j.section(report.LargeFiles, fileJSON)
	t := j.r.FileTotals()
	data := jsonFiles{jsonScanned: scanned, Days: t.Days, MinUnusedBytes: int64(j.r.Rules.MinUnusedSize), Files: section,
		NotModified: []jsonWindow{}, jsonUse: j.use(report.LargeFiles), WithRoute: splitJSON(t.Routed), WithoutRoute: splitJSON(t.Unrouted),
		Undecided: jsonReason{t.WhyUndated, totalJSON(t.Undated)}, TooSmall: totalJSON(t.Small), InPackages: totalJSON(t.InUnits), InOldFolders: totalJSON(t.Folders)}
	for _, w := range t.Windows {
		data.NotModified = append(data.NotModified, jsonWindow{w.Days, totalJSON(w.Total)})
	}
	return data
}

func (j *sections) use(s report.Section) jsonUse {
	known, unknown := j.r.LastUses(s)
	used, changed := j.r.LeftOut(s)
	return jsonUse{splitJSON(known), splitJSON(unknown), totalJSON(used), totalJSON(changed)}
}

func (j *sections) section(s report.Section, toJSON func(report.Row) any) jsonSection {
	section := jsonSection{Rows: []any{}}
	// The text lists these only with --all too, and otherwise just adds them up.
	if j.err == nil && (s != report.Unclear || j.all) {
		var rows []report.Row
		rows, j.err = listed(j.ctx, j.r, s, j.all)
		for _, row := range rows {
			section.Rows = append(section.Rows, toJSON(row))
		}
	}
	section.jsonSplitTotal = splitJSON(j.r.Total(s, 0)) // reading the rows can leave out some
	section.Truncated = section.TotalCount > len(section.Rows)
	return section
}

func (j *sections) estimated(s report.Section, toJSON func(report.Row) any) jsonEstimated {
	section := jsonEstimated{jsonSection: j.section(s, toJSON)}
	if j.err == nil {
		j.err = j.r.Estimate(j.ctx, s)
	}
	if e := j.r.Estimated(s); e != nil {
		section.Estimate = &jsonEstimate{e.Reclaimable, e.Allocated - e.Reclaimable, []string{}}
		for _, cause := range e.Causes {
			section.Estimate.Unsure = append(section.Estimate.Unsure, causeCode(cause))
		}
	}
	return section
}

func causeCode(c index.Cause) string {
	switch c {
	case index.CauseNoLinkCounts:
		return "no-link-counts"
	case index.CauseIncomplete:
		return "incomplete"
	case index.CauseNotRecorded:
		return "not-recorded"
	case index.CauseThin:
		return "thin-files"
	case duplicates.CauseClones:
		return "clones-unknown"
	case duplicates.CausePartial:
		return "partial"
	}
	return "other"
}

func rowJSON(row report.Row) jsonRow {
	result := jsonRow{jsonPath: newJSONPath(row.Path), AllocatedBytes: row.Allocated, Message: row.Explanation}
	if row.Protected != "" {
		by := newJSONPath(row.Protected)
		result.ProtectedBy = &by
	}
	return result
}

func folderJSON(row report.Row) jsonFolder {
	return jsonFolder{rowJSON(row), row.FilesOnly, row.Incomplete}
}

func buildJSON(row report.Row) any {
	result := jsonBuild{folderJSON(row), row.Rules, jsonTime(row.Newest), nil, orNull(row.Unknown)}
	if row.Unknown == "" {
		result.IdleDays = &row.IdleDays
	}
	return result
}

func unusedJSON(row report.Row) any {
	use := row.LastUse
	return jsonUnusedFolder{folderJSON(row), jsonTime(row.Newest), row.IdleDays, jsonTime(use.Latest), orNull(row.Unknown), use.Files, use.Dated}
}

func fileJSON(row report.Row) any {
	result := jsonLargeFile{rowJSON(row), jsonTime(row.Newest), row.IdleDays, nil, orNull(row.Unknown), append([]string{}, row.Routes...)}
	if row.Unknown == "" { // or else it is the date of only some of its hard links
		result.LastUsedAt = jsonTime(row.LastUse.Latest)
	}
	return result
}
