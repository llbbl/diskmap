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
	Total        jsonDevTotal    `json:"total"`
	Dependencies jsonSection     `json:"dependencies"`
	BuildOutput  jsonSection     `json:"build_output"`
	Stores       jsonSection     `json:"stores"`
	Caches       jsonSection     `json:"caches"`
	Toolchains   jsonSection     `json:"toolchains"`
	MaybeUnused  jsonMaybeUnused `json:"maybe_unused"`
}

// jsonMaybeUnused has counts of projects, and of folders in the other two.
type jsonMaybeUnused struct {
	StaleProjects     jsonTotal `json:"stale_projects"`
	NoOwner           jsonTotal `json:"no_owner"`
	Protected         jsonTotal `json:"protected"`
	HeldOnlyHereBytes int64     `json:"held_only_here_bytes"`
	Unsure            []string  `json:"unsure"`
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

type jsonToolchain struct {
	jsonDevRow
	Version  string `json:"version"`
	Versions int    `json:"version_count"`
}

func (j *sections) dev(scanned jsonScanned) jsonDev {
	data := jsonDev{jsonScanned: scanned, Dependencies: j.section(report.Dependencies, devJSON), BuildOutput: j.section(report.Output, devJSON),
		Stores: j.section(report.Stores, devJSON), Caches: j.section(report.OtherCaches, devJSON),
		Toolchains: j.section(report.Toolchains, toolchainJSON)}
	data.Rules.StaleDays = j.r.Rules.StaleDays
	i := j.r.Inventory()
	data.Total = jsonDevTotal{i.Allocated, i.Shared, []string{}}
	if i.Cause != "" {
		data.Total.Unsure = append(data.Total.Unsure, causeCode(i.Cause))
	}
	if i.Clones {
		data.Total.Unsure = append(data.Total.Unsure, unsureClones)
	}
	if j.err == nil {
		var m report.MaybeUnused
		m, j.err = j.r.MaybeUnused(j.ctx)
		data.MaybeUnused = jsonMaybeUnused{totalJSON(m.Idle), totalJSON(m.NoProject), totalJSON(m.Protected), m.Held.Reclaimable, []string{}}
		for _, cause := range m.Held.Causes {
			data.MaybeUnused.Unsure = append(data.MaybeUnused.Unsure, causeCode(cause))
		}
	}
	return data
}

func toolchainJSON(row report.Row) any { return jsonToolchain{devRow(row), row.Version, row.Versions} }

func devJSON(row report.Row) any { return devRow(row) }

func devRow(row report.Row) jsonDevRow {
	result := jsonDevRow{jsonFolder: folderJSON(row), Holds: row.Rules, Tool: orNull(row.Tool), Inspect: orNull(row.Inspect)}
	switch {
	case row.Category != index.BuildOutput:
		result.NewestFileAt = jsonTime(row.Newest)
	case row.Unowned():
		result.OwnerUnknown = &row.Unknown
	default:
		result.Owner, result.LastActivityAt, result.ActivityUnknown = &result.jsonPath, jsonTime(row.Newest), orNull(row.Unknown)
		if row.Unknown == "" {
			result.IdleDays = &row.IdleDays
		}
	}
	return result
}
