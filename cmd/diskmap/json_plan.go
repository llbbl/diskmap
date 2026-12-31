package main

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/llbbl/diskmap/internal/apply"
	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/report"
)

// What the check of a saved plan can find, and what a run does with an entry.
const (
	outcomeHolds       = "holds"
	outcomeInterrupted = "only-interrupted"
	outcomeCopied      = "copied-before"
	outcomeRefused     = "no-longer-holds"

	kindCopy  = "copy"
	kindAdopt = "adopt"
)

type jsonPlan struct {
	jsonPlanned
	NotPlanned     jsonNotPlanned `json:"not_planned"`
	UndecidedCount int            `json:"undecided_count"`
	SavedPlan      *jsonPath      `json:"saved_plan"`
}

// jsonPlanned is the part of a plan that a check of it has too.
type jsonPlanned struct {
	jsonScanned
	NeededBytes      int64             `json:"needed_bytes"`
	ReclaimableBytes int64             `json:"reclaimable_bytes"`
	Destinations     []jsonDestination `json:"destinations"`
	AlreadyThere     jsonSeen          `json:"already_there"`
}

type jsonDestination struct {
	Name string `json:"name"`
	jsonPath
	Problem          *string     `json:"problem"`
	Message          string      `json:"message"`
	FreeBytes        *int64      `json:"free_bytes"`
	NeededBytes      int64       `json:"needed_bytes"`
	ReclaimableBytes int64       `json:"reclaimable_bytes"`
	Entries          []jsonEntry `json:"entries"`
}

type jsonEntry struct {
	Kind           string        `json:"kind"`
	Original       jsonPath      `json:"original"`
	FilesOnly      bool          `json:"files_only"`
	Copy           jsonPath      `json:"copy"`
	LengthBytes    int64         `json:"length_bytes"`
	AllocatedBytes int64         `json:"allocated_bytes"`
	FileCount      int64         `json:"file_count"`
	NewestFileAt   *time.Time    `json:"newest_file_at"`
	AgeDays        int64         `json:"age_days"`
	Message        string        `json:"message"`
	Warnings       []jsonMessage `json:"warnings"`
}

type jsonSeen struct {
	TotalCount int           `json:"total_count"`
	ComparedBy string        `json:"compared_by"`
	Message    string        `json:"message"`
	Rows       []jsonSeenRow `json:"rows"`
}

type jsonSeenRow struct {
	Kind           string        `json:"kind"`
	Original       jsonPath      `json:"original"`
	FilesOnly      bool          `json:"files_only"`
	Target         jsonPath      `json:"target"`
	Destination    string        `json:"destination"`
	LengthBytes    int64         `json:"length_bytes"`
	AllocatedBytes int64         `json:"allocated_bytes"`
	FileCount      int64         `json:"file_count"`
	AgeDays        int64         `json:"age_days"`
	Warnings       []jsonMessage `json:"warnings"`
}

// jsonCompared has the counts of plan.Comparison.
type jsonCompared struct {
	ComparedBy     string `json:"compared_by"`
	FileCount      int64  `json:"file_count"`
	ThereCount     int64  `json:"there_count"`
	DifferingCount int64  `json:"differing_count"`
	NewCount       int64  `json:"new_count"`
	LinkCount      int64  `json:"differing_link_count"`
	OtherCount     int64  `json:"missing_link_or_folder_count"`
	ExtraCount     int64  `json:"only_there_count"`
}

type jsonNotPlanned struct {
	TotalCount int             `json:"total_count"`
	Truncated  bool            `json:"truncated"`
	Rows       []jsonCandidate `json:"rows"`
}

type jsonCandidate struct {
	jsonPath
	FilesOnly      bool           `json:"files_only"`
	AllocatedBytes int64          `json:"allocated_bytes"`
	AgeDays        int64          `json:"age_days"`
	Reason         string         `json:"reason"`
	LastUseUnknown *index.Unknown `json:"last_use_unknown"`
	Message        string         `json:"message"`
	AtTarget       *jsonCompared  `json:"at_target"`
}

// planJSON has the same rows as printer.plan. saved is empty if the plan was not saved.
func planJSON(made *plan.Plan, all bool, saved string) envelope {
	planned, warnings := plannedJSON(made)
	data := jsonPlan{jsonPlanned: planned, NotPlanned: jsonNotPlanned{TotalCount: len(made.Undecided), Rows: []jsonCandidate{}}, UndecidedCount: made.Unjudged}
	if saved != "" {
		path := newJSONPath(saved)
		data.SavedPlan = &path
	}
	for i, c := range made.Undecided {
		if i == topRows && !all {
			data.NotPlanned.Truncated = true
			break
		}
		row := jsonCandidate{newJSONPath(c.Path), c.FilesOnly, c.Allocated, c.IdleDays, whyCode(c), orNull(c.Unknown), c.Reason(), nil}
		if f := c.Found; f != nil {
			row.AtTarget = &jsonCompared{bySizeAndTime, f.Files(), f.There, f.Differing, f.New, f.Links, f.Others, f.Extra}
		}
		data.NotPlanned.Rows = append(data.NotPlanned.Rows, row)
	}
	return envelope{Command: "plan", Status: statusOK, Data: data, Warnings: warnings}
}

func plannedJSON(made *plan.Plan) (data jsonPlanned, warnings []jsonMessage) {
	data = jsonPlanned{jsonScanned{newJSONPath(made.Index), jsonTime(made.ScanEnded), jsonTime(made.AsOf)}, made.Needed(), plan.Allocated(made.Entries), []jsonDestination{},
		jsonSeen{len(made.Seen), bySizeAndTime, strings.TrimSpace(made.SeenNote() + " " + made.RecordNote), []jsonSeenRow{}}}
	for _, e := range made.Seen {
		data.AlreadyThere.Rows = append(data.AlreadyThere.Rows, jsonSeenRow{kindAdopt, newJSONPath(e.Source), e.Kind == plan.Files, newJSONPath(e.Destination), e.DestinationName, e.Logical, e.Allocated, e.Files, e.IdleDays, warningsJSON(e)})
	}
	if !made.AsOf.Equal(made.ScanEnded) {
		warnings = append(warnings, jsonMessage{codeScanEnd, made.About})
	}
	if made.RulesChanged {
		warnings = append(warnings, jsonMessage{codeRules, report.RulesNote + " " + classify.Command(made.Index)})
	}
	for _, d := range made.Targets() {
		entries, status := made.To(d), strings.TrimPrefix(d.Status(), "Warning: ")
		row := jsonDestination{d.Name, newJSONPath(d.Root), orNull(problemCode(d)), status, &d.Free, d.Need, plan.Allocated(entries), []jsonEntry{}}
		if d.Problem != "" {
			row.FreeBytes = nil
		}
		for _, e := range entries {
			row.Entries = append(row.Entries, entryJSON(e))
		}
		data.Destinations = append(data.Destinations, row)
		if row.Problem != nil {
			code := codeDrive
			if d.Short {
				code = codeRoom
			}
			warnings = append(warnings, jsonMessage{code, d.Name + " at " + d.Root + ": " + status})
		}
	}
	return data, warnings
}

func entryJSON(e plan.Entry) jsonEntry {
	return jsonEntry{kindCopy, newJSONPath(e.Source), e.Kind == plan.Files, newJSONPath(e.Destination), e.Logical, e.Allocated, e.Files, jsonTime(e.Newest), e.IdleDays, e.Reason, warningsJSON(e)}
}

func warningsJSON(e plan.Entry) []jsonMessage {
	list := []jsonMessage{}
	for _, w := range e.Warnings {
		list = append(list, jsonMessage{warnCode(w), w})
	}
	return list
}

func warnCode(warning string) string {
	switch {
	case warning == plan.WarnHardLinked:
		return "hard-linked-files"
	case warning == plan.WarnLeftOut:
		return "links-left-out"
	case strings.HasPrefix(warning, plan.WarnKeptBeside):
		return "kept-beside"
	}
	return codeNote
}

// problemCode returns "" if the entries fit on d.
func problemCode(d *plan.Destination) string {
	switch {
	case d.Short:
		return codeRoom
	case d.Problem == "":
		return ""
	case d.Problem == plan.ProblemNotConnected:
		return "not-connected"
	case strings.HasPrefix(d.Problem, plan.ProblemUnchecked):
		return "check-failed"
	case d.Problem == plan.ProblemNotMounted:
		return "not-mounted"
	case d.Problem == plan.ProblemUUIDUnknown:
		return "uuids-not-supported"
	case d.Problem == plan.ProblemNoUUID:
		return "no-uuid"
	case strings.HasPrefix(d.Problem, plan.ProblemOtherVolume), d.Problem == plan.ProblemSwapped:
		return "other-volume"
	case d.Problem == plan.ProblemNoSize:
		return "no-size"
	}
	return "other"
}

func whyCode(c plan.Candidate) string {
	switch {
	case c.Unknown != "":
		return "last-use-unknown"
	case c.Why == plan.WhyNoMirror:
		return "no-mirror"
	case strings.HasPrefix(c.Why, plan.WhySeveralMirrors):
		return "several-mirrors"
	case strings.HasPrefix(c.Why, plan.WhySameVolume):
		return "same-volume"
	case strings.HasPrefix(c.Why, plan.WhyTargetTaken):
		return "target-taken"
	case strings.HasSuffix(c.Why, plan.WhyExcluded):
		return "excluded"
	case strings.HasSuffix(c.Why, plan.WhyProtected):
		return "protected"
	}
	return "other"
}

// jsonCheck has no codes: approving is for a person who has read the list in the text.
type jsonCheck struct {
	Outcome     string          `json:"outcome"`
	Refusals    []jsonRefusal   `json:"refusals"`
	Plan        *jsonPlanned    `json:"plan"`
	Interrupted []jsonMove      `json:"interrupted"`
	Removable   []jsonRemovable `json:"removable"`
}

type jsonRefusal struct {
	Message string `json:"message"`
}

type jsonRemovable struct {
	jsonMove
	DriveAvailable *bool  `json:"drive_available"`
	Message        string `json:"message"`
}

const checkStopped = "the check was stopped, and nothing was copied"

// checkJSON has what applyPlan prints for a check that returned checked and err. Its error is the one to show and exit
// with. A plan that no longer holds is a finding, and every other error means that there is no result.
func checkJSON(ctx context.Context, req apply.Request, checked apply.Checked, err error) (envelope, error) {
	result := envelope{Command: "apply", Status: statusOK}
	for i, note := range checked.Notes {
		code := codeStaged
		if i < checked.RecordNotes {
			code = codeRecord
		} else if strings.HasPrefix(note, apply.NoteHalfRemoved) {
			code = codeHalfRemoved
		}
		result.Warnings = append(result.Warnings, jsonMessage{code, note})
	}
	data := jsonCheck{Refusals: []jsonRefusal{}, Interrupted: []jsonMove{}, Removable: []jsonRemovable{}}
	if err == nil {
		_, code := checked.Approval(req.File)
		switch {
		case code == "":
			data.Outcome = outcomeCopied
		case checked.Plan == nil:
			data.Outcome = outcomeInterrupted
		default:
			data.Outcome = outcomeHolds
			planned, warnings := plannedJSON(checked.Plan)
			data.Plan, result.Warnings = &planned, append(result.Warnings, warnings...)
		}
	} else {
		refused, found := errors.AsType[plan.Refused](err)
		err = apply.Explain(ctx, checkStopped, err)
		if !found {
			if ctx.Err() != nil {
				err = stoppedError{err}
			}
			result.Status, result.Error = statusError, errorJSON(err)
			return result, err
		}
		result.Status, data.Outcome = statusProblems, outcomeRefused
		for _, why := range refused {
			data.Refusals = append(data.Refusals, jsonRefusal{why})
		}
	}
	for _, m := range checked.Interrupted {
		data.Interrupted = append(data.Interrupted, moveJSON(m))
	}
	// The order of apply.ListCopied.
	note := apply.DriveNotes(req.Volume)
	for _, state := range []moves.State{moves.Verified, moves.Removing, moves.Done} {
		for _, m := range slices.Backward(checked.Removable) {
			if m.State != state {
				continue
			}
			row := jsonRemovable{jsonMove: moveJSON(m), Message: note(m)}
			if state != moves.Done { // or else its drive wasn't looked up
				there := row.Message == ""
				row.DriveAvailable = &there
			}
			row.Message = strings.TrimSpace(row.Message + " " + checked.MemoryNote(m))
			data.Removable = append(data.Removable, row)
		}
	}
	result.Data = data
	return result, err
}

type jsonPruning struct {
	UsedBytes        int64         `json:"used_bytes"`
	UsedComplete     bool          `json:"used_complete"`
	LeftoverBytes    int64         `json:"leftover_bytes"`
	BudgetBytes      *int64        `json:"budget_bytes"`
	OverBudgetBytes  *int64        `json:"over_budget_bytes"`
	StillOverBytes   *int64        `json:"still_over_bytes"`
	WouldDeleteBytes int64         `json:"would_delete_bytes"`
	WouldDelete      []jsonOldScan `json:"would_delete"`
}

type jsonOldScan struct {
	jsonPath
	FinishedAt *time.Time `json:"finished_at"`
	IndexBytes int64      `json:"index_bytes"`
	SavedPlans []jsonPath `json:"saved_plans"`
}

// pruneJSON has the same rows and warnings as printer.preview.
func pruneJSON(dataDir string, budget int64, found history.Pruning) envelope {
	data := jsonPruning{UsedBytes: found.Used, UsedComplete: found.Incomplete == nil, LeftoverBytes: found.Leftovers,
		WouldDeleteBytes: found.Size, WouldDelete: []jsonOldScan{}}
	result := envelope{Command: "prune", Status: statusOK}
	warn := func(code, message string) { result.Warnings = append(result.Warnings, jsonMessage{code, message}) }
	if budget > 0 {
		over := max(0, found.Used-budget)
		rest := max(0, over-found.Size)
		data.BudgetBytes, data.OverBudgetBytes, data.StillOverBytes = &budget, &over, &rest
		if found.Incomplete != nil {
			warn(codeNote, sizeIncomplete+found.Incomplete.Error())
		}
		if len(found.Delete) > 0 {
			plans, err := plan.List(dataDir)
			if err != nil {
				warn(codePlans, plansUnlisted+err.Error())
			}
			for _, s := range found.Delete {
				row := jsonOldScan{newJSONPath(s.Path), jsonTime(s.Summary.FinishedAt), s.Size, []jsonPath{}}
				for _, path := range readers(plans, s) {
					row.SavedPlans = append(row.SavedPlans, newJSONPath(path))
				}
				data.WouldDelete = append(data.WouldDelete, row)
			}
		}
		if line, stuck := remainder(found, budget); stuck {
			warn(codeOverBudget, line)
		}
		if found.Leftovers > 0 {
			warn(codeLeftovers, leftovers(found))
		}
	}
	result.Data = data
	return result
}
