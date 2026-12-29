package main

import (
	"time"

	"github.com/llbbl/diskmap/internal/present"
)

type jsonPresent struct {
	Index        jsonPath                 `json:"index"`
	FinishedAt   *time.Time               `json:"finished_at"`
	ComparedBy   string                   `json:"compared_by"`
	Message      string                   `json:"message"`
	Destinations []jsonPresentDestination `json:"destinations"`
}

type jsonPresentDestination struct {
	Name string `json:"name"`
	jsonPath
	Index      *jsonPath    `json:"index"`
	FinishedAt *time.Time   `json:"finished_at"`
	VolumeUUID *string      `json:"volume_uuid"`
	Mirrors    []jsonMirror `json:"mirrors"`
}

// jsonMirror has only null after Problem if nothing was compared, because a 0 would look like a result.
type jsonMirror struct {
	Original           jsonPath         `json:"original"`
	Copy               jsonPath         `json:"copy"`
	Problem            *present.Code    `json:"problem"`
	Present            *jsonFileSection `json:"present"`
	Differing          *jsonFileSection `json:"differing"`
	OnlyInternal       *jsonFileSection `json:"only_internal"`
	Ambiguous          *jsonFileSection `json:"ambiguous"`
	Unknown            *jsonFileSection `json:"unknown"`
	Elsewhere          *jsonFileSection `json:"elsewhere"`
	NotRegularCount    *int64           `json:"not_regular_count"`
	NestedMirrorCount  *int64           `json:"nested_mirror_count"`
	OriginalIncomplete *int64           `json:"original_incomplete_folder_count"`
	CopyIncomplete     *int64           `json:"copy_incomplete_folder_count"`
	Checked            *jsonChecked     `json:"checked"` // null without --check
}

type jsonFileSection struct {
	TotalCount int64 `json:"total_count"`
	SizeBytes  int64 `json:"size_bytes"`
	Truncated  bool  `json:"truncated"`
	Rows       []any `json:"rows"`
}

// jsonChecked has the files that differ by present.Time again, by what reading them showed.
type jsonChecked struct {
	ComparedBy   string           `json:"compared_by"`
	SameContent  *jsonFileSection `json:"same_content"`
	OtherContent *jsonFileSection `json:"other_content"`
	Changed      *jsonFileSection `json:"changed_since_scan"`
	Unreadable   *jsonFileSection `json:"unreadable"`
}

type jsonCheckedRow struct {
	jsonOriginalFile
	Copy           jsonPath        `json:"copy"`
	CopyModifiedAt *time.Time      `json:"copy_modified_at"`
	Outcome        present.Outcome `json:"outcome"`
	Side           *present.Side   `json:"side"`
	Message        string          `json:"message"`
}

type jsonOriginalFile struct {
	Original   jsonPath   `json:"original"`
	SizeBytes  int64      `json:"size_bytes"`
	ModifiedAt *time.Time `json:"modified_at"`
}

type jsonPresentRow struct {
	jsonOriginalFile
	State          present.State   `json:"state"`
	Reason         *present.Reason `json:"reason"`
	Copy           *jsonPath       `json:"copy"`
	CopySizeBytes  *int64          `json:"copy_size_bytes"`
	CopyModifiedAt *time.Time      `json:"copy_modified_at"`
}

type jsonElsewhere struct {
	jsonOriginalFile
	Candidate           jsonPath   `json:"candidate"`
	CandidateModifiedAt *time.Time `json:"candidate_modified_at"`
	CandidateCount      int        `json:"candidate_count"`
}

// presentJSON has the same rows as printer.present.
func presentJSON(path string, r *present.Result, checked bool) envelope {
	message := present.Note
	if checked {
		message += " " + present.CheckNote
	}
	data := jsonPresent{newJSONPath(path), jsonTime(r.Internal.FinishedAt), bySizeAndTime, message, []jsonPresentDestination{}}
	var warnings []jsonMessage
	for _, d := range r.Destinations {
		result := jsonPresentDestination{Name: d.Name, jsonPath: newJSONPath(d.Root), FinishedAt: jsonTime(d.Scan.FinishedAt),
			VolumeUUID: orNull(d.Scan.VolumeUUID), Mirrors: []jsonMirror{}}
		if d.Index != "" {
			at := newJSONPath(d.Index)
			result.Index = &at
		}
		for _, m := range d.Mirrors {
			result.Mirrors = append(result.Mirrors, mirrorJSON(m))
		}
		data.Destinations = append(data.Destinations, result)
		for _, w := range d.Warnings {
			warnings = append(warnings, jsonMessage{string(w.Code), w.Message})
		}
	}
	return envelope{Command: "present", Status: statusOK, Data: data, Warnings: warnings}
}

func mirrorJSON(m present.Mirror) jsonMirror {
	result := jsonMirror{Original: newJSONPath(m.From), Copy: newJSONPath(m.To), Problem: orNull(m.Problem)}
	if m.Problem != "" {
		return result
	}
	section := func(s present.Section, toJSON func(present.Row) any) *jsonFileSection {
		rows := []any{}
		for _, row := range s.Rows {
			rows = append(rows, toJSON(row))
		}
		return &jsonFileSection{s.Files, s.Bytes, s.Files > int64(len(rows)), rows}
	}
	result.Present = section(*m.Sections[present.Present], presentRowJSON)
	result.Differing = section(*m.Sections[present.Differing], presentRowJSON)
	result.OnlyInternal = section(*m.Sections[present.OnlyInternal], presentRowJSON)
	result.Ambiguous = section(*m.Sections[present.Ambiguous], presentRowJSON)
	result.Unknown = section(*m.Sections[present.Unknown], presentRowJSON)
	result.Elsewhere = section(m.Elsewhere, func(row present.Row) any {
		return jsonElsewhere{originalJSON(row), newJSONPath(row.Copy), jsonTime(row.CopyModified), row.Candidates}
	})
	if m.Checked != nil {
		outcome := func(o present.Outcome) *jsonFileSection {
			return section(*m.Checked[o], func(row present.Row) any {
				return jsonCheckedRow{originalJSON(row), newJSONPath(row.Copy), jsonTime(row.CopyModified), o, orNull(row.Side), row.Why}
			})
		}
		result.Checked = &jsonChecked{byContents, outcome(present.SameContent), outcome(present.OtherContent), outcome(present.Stale), outcome(present.Unread)}
	}
	result.NotRegularCount, result.NestedMirrorCount = &m.Others, &m.Nested
	result.OriginalIncomplete, result.CopyIncomplete = &m.Gaps, &m.CopyGaps
	return result
}

func originalJSON(row present.Row) jsonOriginalFile {
	return jsonOriginalFile{newJSONPath(row.Original), row.Size, jsonTime(row.Modified)}
}

func presentRowJSON(row present.Row) any {
	result := jsonPresentRow{jsonOriginalFile: originalJSON(row), State: row.State, Reason: orNull(row.Reason), CopyModifiedAt: jsonTime(row.CopyModified)}
	if row.Copy != "" {
		at := newJSONPath(row.Copy)
		result.Copy = &at
	}
	if row.CopyIsFile {
		result.CopySizeBytes = &row.CopySize
	}
	return result
}
