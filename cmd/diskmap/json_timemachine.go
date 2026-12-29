package main

import (
	"fmt"
	"time"

	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/text"
)

type jsonBackups struct {
	Mode        string           `json:"mode"`
	Message     string           `json:"message"`
	Counts      jsonBackupCounts `json:"counts"`
	Paths       []jsonBackup     `json:"paths"`
	Projects    *jsonProjects    `json:"projects"`
	Suggestions *jsonSuggestions `json:"suggestions"` // null without --suggest
}

type jsonBackupCounts struct {
	Included int `json:"included"`
	Excluded int `json:"excluded"`
	Unknown  int `json:"unknown"`
}

type jsonProjects struct {
	TotalCount int64 `json:"total_count"`
	Truncated  bool  `json:"truncated"`
}

type jsonBackup struct {
	jsonPath
	Resolved *jsonPath            `json:"resolved"`
	Status   doctor.BackupStatus  `json:"status"`
	Reason   *doctor.BackupReason `json:"reason"`
	Detail   string               `json:"detail"`
	Expected *bool                `json:"expected"` // null if the path was named, like Why
	Why      []string             `json:"why"`
}

func backupsJSON(found []doctor.Backup) envelope {
	counts := countBackups(found)
	data := jsonBackups{Mode: modePaths, Message: backupNote + " " + backupLimits + " " + backupSwitch, Paths: []jsonBackup{},
		Counts: jsonBackupCounts{counts[doctor.BackupIncluded], counts[doctor.BackupExcluded], counts[doctor.BackupUnknown]}}
	for _, b := range found {
		row := jsonBackup{jsonPath: newJSONPath(b.Path), Status: b.Status, Reason: orNull(b.Reason), Detail: b.Detail}
		if b.Resolved != "" {
			at := newJSONPath(b.Resolved)
			row.Resolved = &at
		}
		data.Paths = append(data.Paths, row)
	}
	return envelope{Command: "timemachine", Status: statusOK, Data: data}
}

// knownJSON has all rows, also the included ones that the text only counts.
func knownJSON(k *known, rows []backupRow) envelope {
	found := make([]doctor.Backup, len(rows))
	for i, row := range rows {
		found[i] = row.Backup
	}
	result := backupsJSON(found)
	data := result.Data.(jsonBackups)
	data.Mode, data.Projects = modeKnown, k.projects
	for i, row := range rows {
		expected := !row.regenerable
		data.Paths[i].Expected, data.Paths[i].Why = &expected, append([]string{}, row.why...)
	}
	result.Data, result.Warnings = data, k.notes
	if n := int64(len(expected(rows, doctor.BackupExcluded))); n > 0 {
		result.Warnings = append(result.Warnings, jsonMessage{codeExcluded, fmt.Sprintf(
			"Time Machine reports %s as excluded that diskmap expects to be kept. %s", text.Count(n, "path"), backupReview)})
	}
	if n := int64(len(expected(rows, doctor.BackupUnknown))); n > 0 {
		result.Warnings = append(result.Warnings, jsonMessage{codeStatusUnknown, fmt.Sprintf(
			"It is not known whether Time Machine excludes %s that diskmap expects to be kept.", text.Count(n, "path"))})
	}
	return result
}

type jsonSuggestions struct {
	Index           *jsonPath        `json:"index"` // null without a current one
	FinishedAt      *time.Time       `json:"finished_at"`
	MinSizeBytes    int64            `json:"min_size_bytes"`
	TotalCount      int              `json:"total_count"`
	AllocatedBytes  int64            `json:"allocated_bytes"`
	Truncated       bool             `json:"truncated"`
	Rows            []jsonSuggestion `json:"rows"`
	AlreadyExcluded jsonTotal        `json:"already_excluded"`
	NotChecked      jsonLeftOut      `json:"not_checked"`
	Withheld        jsonLeftOut      `json:"withheld"`
}

type jsonSuggestion struct {
	jsonPath
	Rule           string   `json:"rule"`
	Project        jsonPath `json:"project"`
	AllocatedBytes int64    `json:"allocated_bytes"`
}

type jsonLeftOut struct {
	TotalCount int              `json:"total_count"`
	Rows       []jsonNotCovered `json:"rows"`
}

type jsonNotCovered struct {
	jsonPath
	Reason string `json:"reason"`
}

func suggestJSON(s *suggestions, all bool) envelope {
	leftOut := func(folders []candidate) jsonLeftOut {
		rows := []jsonNotCovered{}
		for _, c := range folders {
			rows = append(rows, jsonNotCovered{newJSONPath(c.path), c.reason})
		}
		return jsonLeftOut{len(rows), rows}
	}
	result := backupsJSON(s.asked)
	data := result.Data.(jsonBackups)
	data.Mode, data.Message = modeSuggest, suggestNote+" "+suggestSizes+" "+suggestChoice+" "+backupSwitch
	found := &jsonSuggestions{FinishedAt: jsonTime(s.finishedAt), MinSizeBytes: s.least, TotalCount: len(s.rows), AllocatedBytes: allocated(s.rows),
		Rows: []jsonSuggestion{}, AlreadyExcluded: jsonTotal{len(s.excluded), allocated(s.excluded)}, NotChecked: leftOut(s.unchecked), Withheld: leftOut(s.notNow)}
	if s.index != "" {
		at := newJSONPath(s.index)
		found.Index = &at
	}
	for _, c := range s.rows {
		if !all && len(found.Rows) == topRows {
			found.Truncated = true
			break
		}
		found.Rows = append(found.Rows, jsonSuggestion{newJSONPath(c.path), c.rule, newJSONPath(c.project.Path), c.allocated})
	}
	data.Suggestions = found
	result.Data, result.Warnings = data, s.notes
	return result
}
