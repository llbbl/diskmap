package main

import (
	"time"

	"github.com/llbbl/diskmap/internal/diff"
	"github.com/llbbl/diskmap/internal/index"
)

type jsonDiff struct {
	Old       jsonSide     `json:"old"`
	New       jsonSide     `json:"new"`
	Roots     []jsonRoot   `json:"roots"`
	OnlyOld   []jsonPath   `json:"only_old"`
	OnlyNew   []jsonPath   `json:"only_new"`
	States    jsonStates   `json:"states"`
	Increases jsonDiffRows `json:"increases"`
	Decreases jsonDiffRows `json:"decreases"`
	NoSize    jsonDiffRows `json:"no_size"`
	Unknown   jsonDiffRows `json:"unknown"`
}

type jsonSide struct {
	jsonPath
	FinishedAt  *time.Time `json:"finished_at"`
	Source      string     `json:"source"`
	FileCount   int64      `json:"file_count"`
	FolderCount int64      `json:"folder_count"`
	Roots       []jsonPath `json:"roots"`
}

// jsonChange has no change if a side can't be relied on, because the difference then means nothing.
type jsonChange struct {
	OldBytes    int64  `json:"old_bytes"`
	NewBytes    int64  `json:"new_bytes"`
	ChangeBytes *int64 `json:"change_bytes"`
}

func changeJSON(before, after int64, unknown bool) jsonChange {
	result := jsonChange{OldBytes: before, NewBytes: after}
	if !unknown {
		change := after - before
		result.ChangeBytes = &change
	}
	return result
}

type jsonRoot struct {
	jsonPath
	jsonChange
}

type jsonDiffTotal struct {
	TotalCount int `json:"total_count"`
	jsonChange
}

func diffTotalJSON(t diff.Total, unknown bool) jsonDiffTotal {
	return jsonDiffTotal{t.Rows, changeJSON(t.Old, t.New, unknown)}
}

type jsonStates struct {
	Added   jsonDiffTotal `json:"added"`
	Removed jsonDiffTotal `json:"removed"`
	Changed jsonDiffTotal `json:"changed"`
	Unknown jsonDiffTotal `json:"unknown"`
}

type jsonDiffRows struct {
	jsonDiffTotal
	Truncated bool          `json:"truncated"`
	Rows      []jsonDiffRow `json:"rows"`
}

type jsonDiffRow struct {
	jsonPath
	State     diff.State `json:"state"`
	FilesOnly bool       `json:"files_only"`
	jsonChange
	OldProblem *index.Reason `json:"old_problem"`
	NewProblem *index.Reason `json:"new_problem"`
	Incomplete bool          `json:"incomplete"`
}

// diffJSON has the same rows as printer.diff.
func diffJSON(before, after string, c *diff.Comparison, all bool) (envelope, error) {
	state := func(s diff.State) jsonDiffTotal { return diffTotalJSON(c.State(s), s == diff.Unknown) }
	data := jsonDiff{Old: sideJSON(before, c.Old), New: sideJSON(after, c.New), Roots: []jsonRoot{}, OnlyOld: pathsJSON(c.OnlyOld), OnlyNew: pathsJSON(c.OnlyNew),
		States: jsonStates{state(diff.Added), state(diff.Removed), state(diff.Changed), state(diff.Unknown)}}
	for _, r := range c.Roots {
		data.Roots = append(data.Roots, jsonRoot{newJSONPath(r.Path), changeJSON(r.Old, r.New, false)})
	}
	for _, section := range []struct {
		diff.Selection
		to *jsonDiffRows
	}{{diff.Growth, &data.Increases}, {diff.Shrinkage, &data.Decreases}, {diff.Empty, &data.NoSize}, {diff.Unresolved, &data.Unknown}} {
		total := c.Total(section.Selection, 0)
		limit := topRows
		if all {
			limit = max(1, total.Rows)
		}
		page, err := c.Page(section.Selection, 0, limit)
		if err != nil {
			return envelope{}, err
		}
		rows := []jsonDiffRow{}
		for _, r := range page {
			rows = append(rows, jsonDiffRow{newJSONPath(r.Path), r.State, r.FilesOnly, changeJSON(r.Old, r.New, r.State == diff.Unknown),
				orNull(r.OldMissing), orNull(r.NewMissing), r.Incomplete})
		}
		*section.to = jsonDiffRows{diffTotalJSON(total, section.Selection == diff.Unresolved), total.Rows > len(rows), rows}
	}
	var warnings []jsonMessage
	for _, w := range c.Warnings {
		warnings = append(warnings, jsonMessage{string(w), diff.Explain(w)})
	}
	return envelope{Command: "diff", Status: statusOK, Data: data, Warnings: warnings}, nil
}

func sideJSON(path string, s index.Summary) jsonSide {
	return jsonSide{newJSONPath(path), jsonTime(s.FinishedAt), s.Source, s.Files, s.Dirs, pathsJSON(s.Roots)}
}

func pathsJSON(paths []string) []jsonPath {
	result := []jsonPath{}
	for _, path := range paths {
		result = append(result, newJSONPath(path))
	}
	return result
}
