package main

import (
	"fmt"

	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/text"
)

type jsonBackups struct {
	Mode        string           `json:"mode"`
	Message     string           `json:"message"`
	Counts      jsonBackupCounts `json:"counts"`
	Paths       []jsonBackup     `json:"paths"`
	Projects    *jsonProjects    `json:"projects"`
	Suggestions any              `json:"suggestions"` // always null for now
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
