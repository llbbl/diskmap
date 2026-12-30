package main

import "github.com/llbbl/diskmap/internal/doctor"

type jsonBackups struct {
	Mode        string           `json:"mode"`
	Message     string           `json:"message"`
	Counts      jsonBackupCounts `json:"counts"`
	Paths       []jsonBackup     `json:"paths"`
	Suggestions any              `json:"suggestions"` // always null for now
}

type jsonBackupCounts struct {
	Included int `json:"included"`
	Excluded int `json:"excluded"`
	Unknown  int `json:"unknown"`
}

type jsonBackup struct {
	jsonPath
	Resolved *jsonPath            `json:"resolved"`
	Status   doctor.BackupStatus  `json:"status"`
	Reason   *doctor.BackupReason `json:"reason"`
	Detail   string               `json:"detail"`
	Expected *bool                `json:"expected"` // always null for now, like Why
	Why      []string             `json:"why"`
}

// backupsJSON has the same rows as printer.backups.
func backupsJSON(mode string, found []doctor.Backup, notes []string) envelope {
	counts := countBackups(found)
	data := jsonBackups{Mode: mode, Message: backupNote + " " + backupLimits + " " + backupSwitch, Paths: []jsonBackup{},
		Counts: jsonBackupCounts{counts[doctor.BackupIncluded], counts[doctor.BackupExcluded], counts[doctor.BackupUnknown]}}
	for _, b := range found {
		row := jsonBackup{jsonPath: newJSONPath(b.Path), Status: b.Status, Reason: orNull(b.Reason), Detail: b.Detail}
		if b.Resolved != "" {
			at := newJSONPath(b.Resolved)
			row.Resolved = &at
		}
		data.Paths = append(data.Paths, row)
	}
	return envelope{Command: "timemachine", Status: statusOK, Data: data, Warnings: recordWarnings(notes)}
}
