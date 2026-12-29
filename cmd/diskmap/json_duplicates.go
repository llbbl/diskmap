package main

import (
	"time"

	"github.com/llbbl/diskmap/internal/duplicates"
)

const bySize = "size"

// jsonDuplicates has only null after EmptyFileCount, because no file was read and a 0 would look like a result.
type jsonDuplicates struct {
	Index          jsonPath       `json:"index"`
	FinishedAt     *time.Time     `json:"finished_at"`
	ComparedBy     string         `json:"compared_by"`
	Message        string         `json:"message"`
	MinSizeBytes   int64          `json:"min_size_bytes"`
	Folders        []jsonPath     `json:"folders"`
	Candidates     jsonCandidates `json:"candidates"`
	EmptyFileCount int64          `json:"empty_file_count"`
	Complete       *bool          `json:"complete"`
	ReadBytes      *int64         `json:"read_bytes"`
	Unmatched      any            `json:"unmatched"`
	Groups         any            `json:"groups"`
	NotCompared    any            `json:"not_compared"`
	Space          any            `json:"space"`
}

type jsonCandidates struct {
	FileCount int64 `json:"file_count"`
	SizeCount int64 `json:"size_count"`
	SizeBytes int64 `json:"size_bytes"`
}

func duplicatesJSON(req duplicates.Request, r *duplicates.Result) envelope {
	data := jsonDuplicates{Index: newJSONPath(req.Index), FinishedAt: jsonTime(r.Scan.FinishedAt), ComparedBy: bySize, Message: duplicates.Note,
		MinSizeBytes: req.Least, Folders: []jsonPath{}, Candidates: jsonCandidates{r.Files, r.Sizes, r.Bytes}, EmptyFileCount: r.Empty}
	for _, folder := range req.Folders {
		data.Folders = append(data.Folders, newJSONPath(folder))
	}
	return envelope{Command: "duplicates", Status: statusOK, Data: data}
}
