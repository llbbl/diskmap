package main

import (
	"errors"
	"time"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

// The kinds of findings of an audit.
const (
	findCopyInterrupted    = "copy-interrupted"
	findBackInterrupted    = "copy-back-interrupted"
	findRemovalInterrupted = "removal-interrupted"
	findStillThere         = "original-still-there"
	findNotFound           = "original-not-found"
	findRecordUnusable     = "record-unusable"
	findUnproven           = "drive-not-identified"
	findNeither            = "neither-intact"
	findMissing            = "missing"
	findChanged            = "changed"
	findTime               = "time-changed"
	findLinkTarget         = "other-link-target"
	findUnreadable         = "unreadable"
	findOriginalChanged    = "original-changed"
	findOriginalUnreadable = "original-unreadable"

	byContents    = "contents"
	bySizeAndTime = "size-and-time"

	changedContents = "contents"
	changedOther    = "size-time-or-kind"

	levelFail = string(doctor.Fail)
	levelWarn = string(doctor.Warn)
)

type jsonMoves struct {
	Moves []jsonListedMove `json:"moves"`
}

type jsonListedMove struct {
	jsonMove
	StartedAt   *time.Time `json:"started_at"`
	ReturningAt *time.Time `json:"returning_at"`
	ReturnedAt  *time.Time `json:"returned_at"`
}

type jsonMove struct {
	ID        string   `json:"id"`
	State     string   `json:"state"`
	Original  jsonPath `json:"original"`
	FilesOnly bool     `json:"files_only"`
	Copy      jsonPath `json:"copy"`
	SizeBytes int64    `json:"size_bytes"`
	Adopted   bool     `json:"adopted"`
}

func moveJSON(m moves.Move) jsonMove {
	return jsonMove{m.ID, m.State.String(), newJSONPath(m.Source), m.Kind == plan.Files, newJSONPath(m.Destination), m.Bytes, m.Adopted}
}

func movesJSON(list moves.List) envelope {
	data := jsonMoves{Moves: []jsonListedMove{}}
	at := func(nano int64) *time.Time {
		if nano == 0 {
			return nil
		}
		return jsonTime(time.Unix(0, nano).Truncate(time.Second)) // like other times
	}
	for _, m := range list.Moves {
		data.Moves = append(data.Moves, jsonListedMove{moveJSON(m), at(m.At[moves.Copying]), at(m.ReturningAt), at(m.At[moves.Returned])})
	}
	return envelope{Command: "moves", Status: statusOK, Data: data, Warnings: recordWarnings(list.Notes)}
}

func recordWarnings(notes []string) (warnings []jsonMessage) {
	for _, note := range notes {
		warnings = append(warnings, jsonMessage{codeRecord, note})
	}
	return warnings
}

type jsonAudit struct {
	ComparedBy        string        `json:"compared_by"`
	UnavailableDrives []jsonAway    `json:"unavailable_drives"`
	Moves             []jsonAudited `json:"moves"`
}

type jsonAway struct {
	jsonPath
	LeftDuringAudit    bool   `json:"left_during_audit"`
	MoveCount          int    `json:"move_count"`
	FileCount          int64  `json:"file_count"`
	MaybeOnlyCopyCount int    `json:"maybe_only_copy_count"`
	Message            string `json:"message"`
}

type jsonAudited struct {
	jsonMove
	DriveAvailable bool               `json:"drive_available"`
	MatchCount     *int64             `json:"match_count"`
	Findings       []jsonAuditFinding `json:"findings"`
}

type jsonAuditFinding struct {
	Kind          string         `json:"kind"`
	Level         string         `json:"level"`
	Message       string         `json:"message"`
	TotalCount    int            `json:"total_count"`
	OriginalCount *int           `json:"original_count"`
	Truncated     bool           `json:"truncated"`
	Rows          []jsonAuditRow `json:"rows"`
}

type jsonAuditRow struct {
	jsonPath
	Change  *string `json:"change"`
	Message string  `json:"message"`
}

// auditJSON has the same moves as the text. Its status doesn't say yet whether anything is wrong.
func auditJSON(res apply.AuditResult, full bool) envelope {
	data := jsonAudit{ComparedBy: bySizeAndTime, UnavailableDrives: []jsonAway{}, Moves: []jsonAudited{}}
	if full {
		data.ComparedBy = byContents
	}
	warnings := recordWarnings(res.Notes)
	for _, a := range res.Away {
		warnings = append(warnings, jsonMessage{codeDrive, driveAway(a.Root, a.Left)})
		data.UnavailableDrives = append(data.UnavailableDrives, jsonAway{newJSONPath(a.Root), a.Left, a.Moves, a.Files, a.Alone, a.Err.Error()})
	}
	for _, a := range res.Moves {
		if !notable(a) {
			continue
		}
		row := jsonAudited{jsonMove: moveJSON(a.Move), DriveAvailable: !a.Away, Findings: findingsJSON(a)}
		if a.NoList == nil && !a.Away && a.Move.State != moves.Failed {
			row.MatchCount = &a.Intact
		}
		data.Moves = append(data.Moves, row)
	}
	return envelope{Command: "audit", Status: statusOK, Data: data, Warnings: warnings}
}

// findingsJSON has a finding with levelFail for each reason why a.Wrong() is true, and for nothing else.
func findingsJSON(a apply.Audited) []jsonAuditFinding {
	found := []jsonAuditFinding{}
	add := func(kind, level, message string, count int, rows ...jsonAuditRow) *jsonAuditFinding {
		found = append(found, jsonAuditFinding{kind, level, message, count, nil, count > len(rows), append([]jsonAuditRow{}, rows...)})
		return &found[len(found)-1]
	}
	m := a.Move
	if a.Staging != "" {
		add(findCopyInterrupted, failLevel(m), copyInterrupted(m), 1, jsonAuditRow{jsonPath: newJSONPath(a.Staging)})
	} else if m.State == moves.Copying {
		add(findCopyInterrupted, levelFail, copyInterrupted(m), 0)
	}
	if a.BackStaging != "" {
		add(findBackInterrupted, failLevel(m), backInterrupted(a), 1, jsonAuditRow{jsonPath: newJSONPath(a.BackStaging)})
	} else if m.Returning() {
		add(findBackInterrupted, levelFail, backInterrupted(a), 0)
	}
	if m.State == moves.Removing {
		message := removalInterrupted
		if m.Returning() {
			message = removalBeforeBack
		}
		add(findRemovalInterrupted, levelFail, message, 0)
	}
	if m.State == moves.Done && a.Kept > 0 {
		add(findStillThere, levelFail, stillThere(a), a.Kept)
	}
	if m.State != moves.Done && len(a.Gone) > 0 {
		level := levelWarn
		if m.State == moves.Verified && a.Away {
			level = levelFail
		}
		all := originals(a)
		add(findNotFound, level, notFound(a), len(a.Gone)).OriginalCount = &all
	}
	if a.NoList != nil && !errors.Is(a.NoList, apply.ErrNoList) {
		add(findRecordUnusable, levelFail, "Nothing can be compared: "+a.NoList.Error(), 0)
	}
	if a.Unproven {
		add(findUnproven, levelWarn, driveUnproven, 0)
	}
	for _, l := range auditLists(a) {
		if l.count == 0 {
			continue
		}
		var rows []jsonAuditRow
		for _, r := range l.rows {
			row := jsonAuditRow{newJSONPath(r.path), orNull(r.change), changeText[r.change]}
			if r.err != nil {
				row.Message = r.err.Error()
			}
			rows = append(rows, row)
		}
		add(l.kind, l.level, l.title, l.count, rows...)
	}
	return found
}
