package doctor

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/walk"
)

// BackupStatus is what Time Machine says about a path. Included only means that it does not exclude the
// path, not that a backup exists.
type BackupStatus string

const (
	BackupIncluded BackupStatus = "included"
	BackupExcluded BackupStatus = "excluded"
	BackupUnknown  BackupStatus = "unknown"
)

// BackupReason says why a status is unknown.
type BackupReason string

const (
	ReasonMissing      BackupReason = "missing"
	ReasonNotConnected BackupReason = "not-connected"
	ReasonNoAnswer     BackupReason = "no-answer"
	ReasonUnreadable   BackupReason = "unreadable"
	ReasonToolFailed   BackupReason = "tool-failed"
	ReasonUnmatched    BackupReason = "unmatched" // no usable answer for exactly this path
	ReasonNotSupported BackupReason = "not-supported"
)

// Backup is the status of one path. Resolved is where the path leads, which is what was asked about, and
// is empty if that is not known. Reason and Detail are set only if the status is unknown.
type Backup struct {
	Path, Resolved string
	Status         BackupStatus
	Reason         BackupReason
	Detail         string
}

// maxExcluded is how many paths one run of the tool gets.
const maxExcluded = 200

// NoTimeMachine says why nothing can be asked on Linux.
const NoTimeMachine = "Time Machine exists only on macOS"

// AskExcluded returns the property list in which Time Machine says which of the absolute paths it excludes.
type AskExcluded func(ctx context.Context, paths []string) ([]byte, error)

// TimeMachine returns the question for this system, nil if it has no Time Machine.
func TimeMachine() AskExcluded {
	p := system()
	if p.Linux {
		return nil
	}
	return p.Excluded
}

// BackupOf uses ask, which can be nil, to get the status of each of the absolute paths, and returns the results
// in the same order. It says nothing about what is inside a folder.
func BackupOf(ctx context.Context, cfg *config.Config, paths []string, ask AskExcluded) []Backup {
	p := system()
	p.Linux, p.Excluded = ask == nil, ask
	return backupOf(ctx, cfg, paths, p)
}

func backupOf(ctx context.Context, cfg *config.Config, paths []string, p Probes) []Backup {
	if p.Linux {
		found := make([]Backup, len(paths))
		for i, path := range paths {
			found[i] = unknown(path, ReasonNotSupported, NoTimeMachine)
		}
		return found
	}
	l := &linkChecker{checker: &checker{Probes: p}, destinations: cfg.Destinations, drives: map[string]state{}}
	found, at := l.locate(ctx, paths)
	var resolved []string
	for _, b := range found {
		if b.Reason == "" {
			resolved = append(resolved, b.Resolved)
		}
	}
	slices.Sort(resolved)
	answers := map[string]Backup{}
	for chunk := range slices.Chunk(slices.Compact(resolved), maxExcluded) {
		maps.Copy(answers, l.excluded(ctx, chunk))
	}

	var answered []int
	var again []string
	for i := range found {
		b := &found[i]
		if b.Reason != "" {
			continue
		}
		a := answers[b.Resolved]
		b.Status, b.Reason, b.Detail = a.Status, a.Reason, a.Detail
		if b.Reason == "" {
			answered, again = append(answered, i), append(again, b.Path)
		}
	}
	// The tool says "not excluded" for a path that is missing, so an answer counts only if the same thing is still there.
	now, nowAt := l.locate(ctx, again)
	for i, n := range now {
		if n.Reason == "" && nowAt[i] != at[answered[i]] {
			n.Reason, n.Detail = ReasonUnmatched, "it changed or was replaced during the check"
		}
		if n.Reason != "" {
			b := &found[answered[i]]
			b.Status, b.Reason, b.Detail = BackupUnknown, n.Reason, n.Detail
		}
	}
	return found
}

func unknown(path string, reason BackupReason, detail string) Backup {
	return Backup{Path: path, Status: BackupUnknown, Reason: reason, Detail: detail}
}

// drive is a configured destination, with why nothing on it can be asked about.
type drive struct {
	root, resolved string
	reason         BackupReason
	detail         string
}

// locate finds where each path leads. A path without a reason exists and can be asked about.
func (l *linkChecker) locate(ctx context.Context, paths []string) ([]Backup, []Location) {
	if len(paths) == 0 {
		return nil, nil
	}
	// A second call looks at the drives again, except at those that would only take the whole time limit again.
	maps.DeleteFunc(l.drives, func(_ string, on state) bool { return on != silent })
	l.silent = 0
	drives := l.configured()
	found, at := make([]Backup, len(paths)), make([]Location, len(paths))
	for i, path := range paths {
		if ctx.Err() != nil {
			found[i] = unknown(path, ReasonNoAnswer, "the check was stopped")
			continue
		}
		found[i], at[i] = l.place(drives, path)
	}
	return found, at
}

func (l *linkChecker) configured() []drive {
	var drives []drive
	for _, name := range slices.Sorted(maps.Keys(l.destinations)) {
		conf := l.destinations[name]
		if conf.Root == "" {
			continue
		}
		d := drive{root: conf.Root, resolved: conf.Root}
		var err error
		problem := plan.Connect(name, conf, func(root string) (vol Volume, _ error) {
			if err = errTimeout; l.drives[root] != silent {
				vol, err = ask(l.Timeout, func() (Volume, error) { return l.Volume(root) })
			}
			return vol, err
		}).Problem
		if problem != "" {
			d.detail = "destination " + name + ": " + problem
		}
		switch {
		case errors.Is(err, errTimeout):
			l.drives[conf.Root] = silent
			d.reason = ReasonNoAnswer
		case err != nil && !walk.Gone(err):
			d.reason = ReasonUnreadable
		case problem == plan.ProblemNoUUID, problem == plan.ProblemUUIDUnknown, problem == plan.ProblemNoSize:
			d.reason = ReasonNoAnswer // connected, but it doesn't say what is needed to recognize it
		case problem != "":
			d.reason = ReasonNotConnected
		}
		if err == nil {
			if at, err := ask(l.Timeout, func() (Location, error) { return l.Resolve(conf.Root) }); err == nil {
				d.resolved = at.Path
			}
		}
		drives = append(drives, d)
	}
	return drives
}

func (l *linkChecker) place(drives []drive, path string) (Backup, Location) {
	no := func(reason BackupReason, detail string) (Backup, Location) {
		return unknown(path, reason, detail), Location{}
	}
	if !filepath.IsAbs(path) {
		return no(ReasonUnreadable, "it is not an absolute path")
	}
	for _, d := range drives {
		if d.reason != "" && config.Within(d.root, path) {
			return no(d.reason, d.detail)
		}
	}
	if l.silent >= maxSilent {
		return no(ReasonNoAnswer, "not looked at, because too many lookups got no answer")
	}
	if l.driveOf("", path, 2) == silent {
		return no(ReasonNoAnswer, "the drive or share it is on gives no answer")
	}
	at, left, err := l.existing(path)
	switch {
	case left:
		return no(ReasonNotConnected, "only a folder is there, and the drive it should be on is not connected")
	case walk.Gone(err):
		return no(l.gone(path))
	case errors.Is(err, errTimeout):
		l.silent++
		return no(ReasonNoAnswer, err.Error())
	case err != nil:
		return no(ReasonUnreadable, err.Error())
	case at.Links > 1:
		return no(ReasonUnmatched, "the file has other names (hard links), and the answer can be for one of those")
	}
	b := Backup{Path: path, Resolved: at.Path, Status: BackupUnknown}
	for _, d := range drives {
		if d.reason != "" && config.Within(d.resolved, at.Path) {
			b.Reason, b.Detail = d.reason, d.detail
			return b, at
		}
	}
	if !inXML(at.Path) {
		b.Reason, b.Detail = ReasonUnmatched, "its name has characters that an answer can't contain"
	}
	return b, at
}

// existing returns where path leads, or whether it is in a folder that an unplugged drive left behind.
func (c *checker) existing(path string) (at Location, left bool, err error) {
	if _, left, err = c.leftover(path); left || err != nil {
		return at, left, err
	}
	// Resolve accepts a missing path, so it can't tell.
	there, err := ask(c.Timeout, func() (bool, error) { return c.SameFile(path, path) })
	if err != nil {
		return at, false, err
	}
	if !there {
		return at, false, fs.ErrNotExist
	}
	at, err = ask(c.Timeout, func() (Location, error) { return c.Resolve(path) })
	return at, false, err
}

// gone tells a missing path from one that is, or leads to, where a drive is not connected.
func (l *linkChecker) gone(path string) (BackupReason, string) {
	on := l.driveOf("", path, anyDepth)
	if on == here {
		var err error
		if on, err = l.throughLink("", path); err != nil {
			l.silent++
		}
	}
	switch on {
	case here:
		return ReasonMissing, "nothing is there"
	case silent:
		return ReasonNoAnswer, "the drive or share it is on, or leads to, gives no answer"
	}
	return ReasonNotConnected, "the drive or share it should be on is not connected"
}

// inXML reports whether path survives XML unchanged. Any other name would make the answers for all paths unreadable.
func inXML(path string) bool {
	return !strings.ContainsFunc(path, func(r rune) bool {
		return r < ' ' && r != '\t' && r != '\n' || r == utf8.RuneError || r == 0xFFFE || r == 0xFFFF
	})
}

// excluded asks about paths in one run of the tool, and returns a result for each of them.
func (c *checker) excluded(ctx context.Context, paths []string) map[string]Backup {
	limited, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	var answers map[string]BackupStatus
	err := limited.Err()
	if err == nil {
		var out []byte
		// Even a killed process can hang on a dead share, so the context alone is not enough.
		out, err = ask(c.Timeout, func() ([]byte, error) { return c.Excluded(limited, paths) })
		if err == nil {
			answers, err = parseExcluded(out)
		} else if limited.Err() != nil {
			err = errTimeout
		}
	}
	missed := unknown("", ReasonUnmatched, "Time Machine gave no usable answer for this path")
	if err != nil {
		missed.Reason, missed.Detail = ReasonToolFailed, err.Error()
		if errors.Is(err, errTimeout) || limited.Err() != nil {
			missed.Reason = ReasonNoAnswer
		}
	}
	results := map[string]Backup{}
	for _, path := range paths {
		switch status, ok := answers[path]; {
		case !ok:
			results[path] = missed
		case status == BackupUnknown:
			results[path] = unknown("", ReasonUnmatched, "Time Machine gave an unexpected answer for this path")
		default:
			results[path] = Backup{Status: status}
		}
	}
	return results
}

type element struct {
	XMLName  xml.Name
	Text     string    `xml:",chardata"`
	Children []element `xml:",any"`
}

// parseExcluded reads the property list, an array of dicts, into a status by path. With an error it still
// returns the complete entries before the fault.
func parseExcluded(out []byte) (map[string]BackupStatus, error) {
	var list struct {
		XMLName xml.Name `xml:"plist"`
		Array   *struct {
			Dicts []element `xml:"dict"`
		} `xml:"array"`
	}
	err := xml.Unmarshal(out, &list)
	answers := map[string]BackupStatus{}
	if list.Array != nil {
		for _, dict := range list.Array.Dicts {
			path, status := dict.answer()
			if before, ok := answers[path]; ok && before != status {
				status = BackupUnknown
			}
			if path != "" {
				answers[path] = status
			}
		}
	} else if err == nil {
		err = errors.New("it has no array")
	}
	if err != nil {
		return answers, fmt.Errorf("read the property list: %w", err)
	}
	return answers, nil
}

// answer returns the path that a dict names, or none, and what the dict says about it.
func (e element) answer() (path string, status BackupStatus) {
	status = BackupUnknown
	seen := map[string]bool{}
	repeated := false
	// Each key is followed by its value.
	for pair := range slices.Chunk(e.Children, 2) {
		if len(pair) < 2 || pair[0].XMLName.Local != "key" {
			return path, BackupUnknown
		}
		key, value := pair[0].Text, pair[1]
		repeated = repeated || seen[key]
		seen[key] = true
		switch kind := value.XMLName.Local; key {
		case "Path":
			if kind == "string" {
				path = value.Text
			}
		case "IsExcluded":
			switch number := strings.TrimSpace(value.Text); {
			case kind == "true", kind == "integer" && number == "1":
				status = BackupExcluded
			case kind == "false", kind == "integer" && number == "0":
				status = BackupIncluded
			}
		}
	}
	if repeated {
		status = BackupUnknown
	}
	return path, status
}
