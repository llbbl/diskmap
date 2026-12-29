package main

import (
	"time"

	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/report"
)

const unsureClones = "clones-unknown"

type jsonDev struct {
	jsonScanned
	Rules struct {
		StaleDays int64 `json:"stale_days"`
	} `json:"rules"`
	Total        jsonDevTotal `json:"total"`
	Dependencies jsonSection  `json:"dependencies"`
	BuildOutput  jsonSection  `json:"build_output"`
	Stores       jsonSection  `json:"stores"`
	Caches       jsonSection  `json:"caches"`
	Toolchains   any          `json:"toolchains"`   // always null for now
	MaybeUnused  any          `json:"maybe_unused"` // always null for now
}

type jsonDevTotal struct {
	AllocatedBytes int64    `json:"allocated_bytes"`
	SharedBytes    int64    `json:"shared_with_stores_bytes"`
	Unsure         []string `json:"unsure"`
}

type jsonDevRow struct {
	jsonFolder
	Holds           []string       `json:"holds"`
	Tool            *string        `json:"tool"`
	Owner           *jsonPath      `json:"owner"`
	OwnerUnknown    *index.Unknown `json:"owner_unknown"`
	LastActivityAt  *time.Time     `json:"last_activity_at"`
	IdleDays        *int64         `json:"idle_days"`
	ActivityUnknown *index.Unknown `json:"activity_unknown"`
	NewestFileAt    *time.Time     `json:"newest_file_at"`
	Inspect         *string        `json:"inspect"`
}

func (j *sections) dev(scanned jsonScanned) jsonDev {
	data := jsonDev{jsonScanned: scanned, Dependencies: j.section(report.Dependencies, devJSON), BuildOutput: j.section(report.Output, devJSON),
		Stores: j.section(report.Stores, devJSON), Caches: j.section(report.OtherCaches, devJSON)}
	data.Rules.StaleDays = j.r.Rules.StaleDays
	i := j.r.Inventory()
	data.Total = jsonDevTotal{i.Allocated, i.Shared, []string{}}
	if i.Cause != "" {
		data.Total.Unsure = append(data.Total.Unsure, causeCode(i.Cause))
	}
	if i.Clones {
		data.Total.Unsure = append(data.Total.Unsure, unsureClones)
	}
	return data
}

func devJSON(row report.Row) any {
	result := jsonDevRow{jsonFolder: folderJSON(row), Holds: row.Rules, Tool: orNull(row.Tool), Inspect: orNull(row.Inspect)}
	switch {
	case row.Category != index.BuildOutput:
		result.NewestFileAt = jsonTime(row.Newest)
	case row.Unknown == report.NoOwner:
		result.OwnerUnknown = &row.Unknown
	default:
		result.Owner, result.LastActivityAt, result.ActivityUnknown = &result.jsonPath, jsonTime(row.Newest), orNull(row.Unknown)
		if row.Unknown == "" {
			result.IdleDays = &row.IdleDays
		}
	}
	return result
}
