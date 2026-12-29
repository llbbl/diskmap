package main

import (
	"encoding/hex"
	"time"

	"github.com/llbbl/diskmap/internal/duplicates"
)

const bySize = "size"

// jsonDuplicates has only null after EmptyFileCount if no file was read, because a 0 would look like a result.
type jsonDuplicates struct {
	Index          jsonPath         `json:"index"`
	FinishedAt     *time.Time       `json:"finished_at"`
	ComparedBy     string           `json:"compared_by"`
	Message        string           `json:"message"`
	MinSizeBytes   int64            `json:"min_size_bytes"`
	Folders        []jsonPath       `json:"folders"`
	Candidates     jsonCandidates   `json:"candidates"`
	EmptyFileCount int64            `json:"empty_file_count"`
	Complete       *bool            `json:"complete"`
	NotRead        *jsonNotRead     `json:"not_read"` // null unless Complete is false
	ReadBytes      *int64           `json:"read_bytes"`
	Unmatched      *jsonFileSection `json:"unmatched"`
	Groups         *jsonGroups      `json:"groups"`
	NotCompared    *jsonNotCompared `json:"not_compared"`
	Space          *jsonSpace       `json:"space"`
}

type jsonSpace struct {
	UpToBytes int64    `json:"up_to_bytes"`
	Unsure    []string `json:"unsure"`
}

type jsonCandidates struct {
	FileCount int64 `json:"file_count"`
	SizeCount int64 `json:"size_count"`
	SizeBytes int64 `json:"size_bytes"`
}

type jsonNotRead struct {
	jsonCandidates
	LargestBytes int64 `json:"largest_bytes"`
}

type jsonGroups struct {
	TotalCount int64       `json:"total_count"`
	FileCount  int64       `json:"file_count"`
	ExtraBytes int64       `json:"extra_bytes"`
	Truncated  bool        `json:"truncated"`
	Rows       []jsonGroup `json:"rows"`
}

type jsonGroup struct {
	SizeBytes int64          `json:"size_bytes"`
	SHA256    string         `json:"sha256"`
	CopyCount int64          `json:"copy_count"`
	Truncated bool           `json:"truncated"`
	Copies    []jsonSameCopy `json:"copies"`
}

type jsonSameCopy struct {
	jsonSameName
	ModifiedAt     *time.Time     `json:"modified_at"`
	AllocatedBytes int64          `json:"allocated_bytes"`
	LinkCount      int64          `json:"link_count"`
	Truncated      bool           `json:"truncated"`
	Links          []jsonSameName `json:"links"`
	Clones         []jsonClone    `json:"clones"`
}

type jsonClone struct {
	jsonSameName
	Links []jsonSameName `json:"links"`
}

type jsonSameName struct {
	jsonPath
	ProtectedBy *jsonPath `json:"protected_by"`
}

type jsonNotCompared struct {
	Changed    *jsonFileSection `json:"changed_since_scan"`
	InCloud    *jsonFileSection `json:"in_cloud"`
	Unreadable *jsonFileSection `json:"unreadable"`
}

type jsonUnmatched struct {
	SizeBytes int64 `json:"size_bytes"`
	jsonSameCopy
}

type jsonUncompared struct {
	jsonPath
	SizeBytes  int64              `json:"size_bytes"`
	ModifiedAt *time.Time         `json:"modified_at"`
	Reason     duplicates.Outcome `json:"reason"`
	Message    string             `json:"message"`
}

func duplicatesJSON(req duplicates.Request, r *duplicates.Result, problems []string) envelope {
	data := jsonDuplicates{Index: newJSONPath(req.Index), FinishedAt: jsonTime(r.Scan.FinishedAt), ComparedBy: bySize, Message: duplicates.Note,
		MinSizeBytes: req.Least, Folders: []jsonPath{}, Candidates: jsonCandidates{r.Files, r.Sizes, r.Bytes}, EmptyFileCount: r.Empty}
	for _, folder := range req.Folders {
		data.Folders = append(data.Folders, newJSONPath(folder))
	}
	if r.Checked != nil {
		data.check(r.Checked)
	}
	var warnings []jsonMessage
	for _, problem := range problems {
		warnings = append(warnings, jsonMessage{codeUnprotected, problem})
	}
	return envelope{Command: "duplicates", Status: statusOK, Data: data, Warnings: warnings}
}

func (data *jsonDuplicates) check(c *duplicates.Checked) {
	data.ComparedBy, data.Message = byContents, duplicates.CheckNote
	complete := c.NotRead == nil
	data.Complete, data.ReadBytes = &complete, &c.Read
	if left := c.NotRead; left != nil {
		data.NotRead = &jsonNotRead{jsonCandidates{left.Files, left.Sizes, left.Bytes}, left.Largest}
	}
	alone := []any{}
	for _, file := range c.Unmatched.Rows {
		alone = append(alone, jsonUnmatched{file.Size, sameCopyJSON(file)})
	}
	data.Unmatched = &jsonFileSection{c.Unmatched.Files, c.Unmatched.Bytes, c.Unmatched.Files > int64(len(alone)), alone}
	failed := func(o duplicates.Outcome) *jsonFileSection {
		s, rows := c.Failed[o], []any{}
		for _, row := range s.Rows {
			rows = append(rows, jsonUncompared{newJSONPath(row.Path), row.Size, jsonTime(row.Modified), o, row.Why})
		}
		return &jsonFileSection{s.Files, s.Bytes, s.Files > int64(len(rows)), rows}
	}
	data.NotCompared = &jsonNotCompared{failed(duplicates.Stale), failed(duplicates.InCloud), failed(duplicates.Unread)}
	groups := &jsonGroups{c.Groups.Count, c.Groups.Files, c.Groups.Extra, c.Groups.Count > int64(len(c.Groups.Rows)), []jsonGroup{}}
	for _, g := range c.Groups.Rows {
		row := jsonGroup{g.Size, hex.EncodeToString(g.Sum[:]), g.Files, g.More() > 0, []jsonSameCopy{}}
		for _, file := range g.Copies {
			row.Copies = append(row.Copies, sameCopyJSON(file))
		}
		groups.Rows = append(groups.Rows, row)
	}
	data.Groups = groups
	data.Space = &jsonSpace{c.Space.UpTo, []string{}}
	for _, cause := range c.Space.Causes {
		data.Space.Unsure = append(data.Space.Unsure, causeCode(cause))
	}
}

func sameCopyJSON(file duplicates.Copy) jsonSameCopy {
	result := jsonSameCopy{jsonSameName: sameNameJSON(file.Names[0]), ModifiedAt: jsonTime(file.Modified), AllocatedBytes: file.Allocated,
		LinkCount: file.Count - 1, Truncated: file.Count > int64(len(file.Names)), Links: sameLinksJSON(file), Clones: []jsonClone{}}
	for _, clone := range file.Clones {
		result.Clones = append(result.Clones, jsonClone{sameNameJSON(clone.Names[0]), sameLinksJSON(clone)})
		result.Truncated = result.Truncated || clone.Count > int64(len(clone.Names))
	}
	return result
}

func sameLinksJSON(file duplicates.Copy) []jsonSameName {
	links := []jsonSameName{}
	for _, n := range file.Names[1:] {
		links = append(links, sameNameJSON(n))
	}
	return links
}

func sameNameJSON(n duplicates.Name) jsonSameName {
	result := jsonSameName{jsonPath: newJSONPath(n.Path)}
	if n.Protected != "" {
		by := newJSONPath(n.Protected)
		result.ProtectedBy = &by
	}
	return result
}
