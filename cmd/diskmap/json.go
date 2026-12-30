package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/index"
)

// jsonSchema goes up when a field is removed or changes its meaning, not when one is added.
const jsonSchema = 1

const (
	statusOK       = "ok"
	statusProblems = "problems" // the command finished, and what it checked is not in order
	statusError    = "error"
)

// The codes of errors and warnings, apart from those of package diff.
const (
	codeFailed       = "failed"
	codeUsage        = "usage"
	codeInterrupted  = "interrupted"
	codeUnclassified = "unclassified"
	codeNotSupported = "not-supported"

	codeNote        = "note"
	codeScanEnd     = "scan-end-unknown"
	codeRules       = "rules-changed"
	codeBelowHome   = "below-home"
	codeUnprotected = "protection-unchecked"
	codeRecord      = "record-problem"
	codeDrive       = "drive-unavailable"
	codeRoom        = "not-enough-room"
	codeHalfRemoved = "copy-incomplete"
	codeStaged      = "staged-copy"
	codeOverBudget  = "over-budget"
	codeLeftovers   = "scan-leftovers"
	codePlans       = "plans-unchecked"

	codeExcluded      = "important-excluded"
	codeStatusUnknown = "status-unknown"
)

// envelope is everything that a command prints with --json. The types in this file are never
// stored, so that this output and the formats on disk can change independently.
type envelope struct {
	Schema   int           `json:"schema"`
	Command  string        `json:"command"`
	Status   string        `json:"status"`
	Data     any           `json:"data"`
	Warnings []jsonMessage `json:"warnings"`
	Error    *jsonMessage  `json:"error"`
}

type jsonMessage struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// jsonPath has the exact bytes too if Path can't hold them, because JSON text is always UTF-8.
type jsonPath struct {
	Path       string `json:"path"`
	PathBase64 []byte `json:"path_base64,omitempty"`
}

func newJSONPath(path string) jsonPath {
	if utf8.ValidString(path) {
		return jsonPath{Path: path}
	}
	return jsonPath{path, []byte(path)} // encoding/json puts replacement characters in the string
}

// jsonTime returns nil for an unknown time, and for one that RFC 3339 can't hold, because that
// would make the whole output fail.
func jsonTime(t time.Time) *time.Time {
	t = t.UTC()
	if t.IsZero() || t.Year() < 0 || t.Year() > 9999 {
		return nil
	}
	return &t
}

// usageError marks a wrong flag or argument.
type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

// stoppedError marks an error after a request to stop whose text was made safe to print, which lost its cause.
type stoppedError struct{ error }

func (stoppedError) Unwrap() error { return context.Canceled }

// shownError marks an error of a command that has already printed an envelope.
type shownError struct{ error }

func (e shownError) Unwrap() error { return e.error }

func jsonFlag(flags *flag.FlagSet) *bool {
	return flags.Bool("json", false, "print one JSON object instead of text")
}

// wantsJSON looks at the arguments themselves, because parsing stops at the first wrong flag.
func wantsJSON(args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool {
		name, value, set := strings.Cut(arg, "=")
		on, _ := strconv.ParseBool(value)
		return (name == "--json" || name == "-json") && (on || !set)
	})
}

func writeJSON(out io.Writer, e envelope) error {
	e.Schema = jsonSchema
	if e.Warnings == nil {
		e.Warnings = []jsonMessage{}
	}
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	return enc.Encode(e)
}

// withJSONError returns err, the result of a command that supports --json, and first prints an
// envelope for it if args ask for JSON.
func withJSONError(out io.Writer, command string, args []string, err error) error {
	if err == nil || errors.Is(err, flag.ErrHelp) || !wantsJSON(args) {
		return err
	}
	if _, ok := errors.AsType[shownError](err); ok {
		return err
	}
	// If this can't be written either, err is still the one to show.
	_ = writeJSON(out, envelope{Command: command, Status: statusError, Error: errorJSON(err)})
	return err
}

func errorJSON(err error) *jsonMessage {
	code := codeFailed
	if _, ok := errors.AsType[usageError](err); ok {
		code = codeUsage
	} else if errors.Is(err, context.Canceled) {
		code = codeInterrupted
	} else if errors.Is(err, index.ErrUnclassified) {
		code = codeUnclassified
	} else if _, ok := errors.AsType[notSupportedError](err); ok {
		code = codeNotSupported
	}
	return &jsonMessage{code, err.Error()}
}

type jsonHistory struct {
	UsedBytes    int64      `json:"used_bytes"`
	UsedComplete bool       `json:"used_complete"`
	BudgetBytes  *int64     `json:"budget_bytes"`
	Scans        []jsonScan `json:"scans"`
}

type jsonScan struct {
	jsonPath
	Current        bool       `json:"current"`
	Pinned         bool       `json:"pinned"`
	Pruned         bool       `json:"pruned"`
	Readable       bool       `json:"readable"`
	IndexBytes     int64      `json:"index_bytes"`
	Roots          []jsonPath `json:"roots"`
	FinishedAt     *time.Time `json:"finished_at"`
	FileCount      *int64     `json:"file_count"`
	AllocatedBytes *int64     `json:"allocated_bytes"`
	Destination    *string    `json:"destination"`
}

func historyJSON(scans []history.Scan, used, budget int64, incomplete error) envelope {
	data := jsonHistory{UsedBytes: used, UsedComplete: incomplete == nil, Scans: []jsonScan{}}
	for _, s := range scans {
		row := jsonScan{jsonPath: newJSONPath(s.Path), Current: s.Current, Pinned: s.Pinned, Pruned: s.Pruned,
			Readable: s.Err == nil, IndexBytes: s.Size, Roots: []jsonPath{}}
		if s.Err == nil {
			row.FinishedAt = jsonTime(s.Summary.FinishedAt)
			row.FileCount, row.AllocatedBytes = &s.Summary.Files, &s.Summary.Allocated
			if s.Summary.Destination != "" {
				row.Destination = &s.Summary.Destination
			}
			for _, root := range s.Summary.Roots {
				row.Roots = append(row.Roots, newJSONPath(root))
			}
		}
		data.Scans = append(data.Scans, row)
	}
	var warnings []jsonMessage
	for _, message := range historyProblems(scans, incomplete) {
		warnings = append(warnings, jsonMessage{codeNote, message})
	}
	if budget > 0 {
		data.BudgetBytes = &budget
		if used > budget {
			warnings = append(warnings, jsonMessage{codeNote, "Scan history is over the budget. To see what could go, run: diskmap prune"})
		}
	}
	return envelope{Command: "history", Status: statusOK, Data: data, Warnings: warnings}
}

type jsonDoctor struct {
	Findings []jsonFinding `json:"findings"`
	Links    *jsonLinks    `json:"links"` // null without --links, or if they could not be checked
}

type jsonFinding struct {
	Level   string `json:"level"`
	Subject string `json:"subject"`
	Message string `json:"message"`
	Fix     string `json:"fix"`
}

// doctorJSON also returns the exit code, which is the same as for the text.
func doctorJSON(findings []doctor.Finding, links *doctor.Links) (envelope, int) {
	data, status, code := jsonDoctor{Findings: []jsonFinding{}, Links: linksJSON(links)}, statusOK, 0
	for _, f := range findings {
		data.Findings = append(data.Findings, jsonFinding{string(f.Level), f.Subject, f.Message, f.Fix})
		if f.Level == doctor.Fail {
			status, code = statusProblems, 1
		}
	}
	return envelope{Command: "doctor", Status: status, Data: data}, code
}
