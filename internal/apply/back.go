package apply

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
	"github.com/llbbl/diskmap/internal/text"
	"github.com/llbbl/diskmap/internal/walk"
)

// The codes of obstacles.
const (
	BackNotCopied   = "not-copied" // the state of the move
	BackAlready     = "already-copied-back"
	BackInterrupted = "copy-back-interrupted"
	BackRecord      = "record-unusable"   // the list of files, or a file of the record
	BackDrive       = "drive-unavailable" // the one with the archived copy
	BackNoCopy      = "copy-missing"
	BackDiffers     = "copy-differs"
	BackNoParent    = "parent-missing" // or it is no longer a folder
	BackTop         = "top-of-volume"
	BackTaken       = "original-place-taken"
	BackReadOnly    = "original-place-read-only"
	BackUnchecked   = "original-place-unchecked"
	BackNoRoom      = "not-enough-room"
	BackProtected   = "protected"
)

// The codes of warnings.
const (
	BackVolume = "original-volume-differs"
	BackFinder = "finder-file-stays"
)

var placeholder = walk.Placeholder // tests replace it

// Back says whether the archived copy of a move could go back to its original place. Its text isn't safe to print yet.
type Back struct {
	Move      moves.Move
	Notes     []string // what is wrong with the record of moves
	Obstacles []Obstacle
	Warnings  []Obstacle    // what the user should know, but doesn't have to be in the way
	To        *mount.Volume // the one of the original place, nil if that wasn't found
	NotKept   []string      // what the archive couldn't keep and the record doesn't have either, such as names of attributes
}

// Obstacle is a reason why a move can't be copied back now, and what the user can do.
type Obstacle struct{ Code, Reason, Advice string }

func (b *Back) add(code, advice, reason string, args ...any) {
	b.Obstacles = append(b.Obstacles, Obstacle{code, fmt.Sprintf(reason, args...), advice})
}

// CheckBack looks for everything that is in the way of copying a move back, without reading or changing any copied file.
// volume is nil for mount.Lookup.
func CheckBack(ctx context.Context, cfg *config.Config, volume func(root string) (mount.Volume, error), id string) (b Back, err error) {
	if volume == nil {
		volume = mount.Lookup
	}
	list, err := moves.Read(cfg.DataDir, cfg.Path)
	if err != nil {
		return b, err
	}
	b.Notes = list.Notes
	i := slices.IndexFunc(list.Moves, func(m moves.Move) bool { return m.ID == id })
	if i < 0 || id == "" {
		return b, fmt.Errorf("the record has no move %q. To list the moves with their IDs, run: diskmap moves", id)
	}
	switch b.Move = list.Moves[i]; {
	case b.Move.State == moves.Returned:
		b.add(BackAlready, "To move it to the archive again, make a new plan with: diskmap plan --save", "This was already copied back to %q.", b.Move.Source)
		return b, nil
	case b.Move.Returning():
		b.add(BackInterrupted, "Keep these files and the archived copy, because this version of diskmap can't finish a copy back.",
			"An earlier copy back of this move was interrupted, or it is still running. Files can already be at the original place or in %q.", backStaging(b.Move))
		return b, nil
	case !compared(b.Move):
		b.unfinished()
		return b, nil
	}
	// An audit looks for the originals below these folders, which would download one that is in the cloud.
	folder, cloud := b.way()
	if cloud {
		return b, nil
	}
	res, err := Audit(ctx, AuditRequest{DataDir: cfg.DataDir, Config: cfg.Path, Volume: volume, Move: id})
	if err != nil {
		return b, err
	}
	a := res.Moves[0]
	m := a.Move
	b.Move = m

	switch {
	case list.Busy:
		b.add(BackRecord, "Try again once that is done.", "A file of the record is being written right now, as during a move, so nothing else can be moved.")
	case list.Unusable:
		b.add(BackRecord, "If data_dir isn't there, connect its drive. If a file is from a newer diskmap, use that one. Otherwise correct the file that is wrong "+
			"or move it away. Then check again.",
			"The two files of the record contradict each other, or one of them can't be used, so nothing can be moved. The warning about the record says which.")
	}
	var files []moves.File
	unusable := a.NoList
	if unusable == nil {
		files, unusable = moves.ReadFiles(cfg.DataDir, cfg.Path, m)
	}
	if unusable != nil {
		b.add(BackRecord, "Without that list, diskmap can't tell what belongs to this move, so it copies nothing back.",
			"The list of files in the record can't be used: %v.", unusable)
	}
	switch {
	case !a.Away:
		b.archived(a)
	case errors.Is(res.Away[0].Err, errNoUUIDs):
		b.add(BackDrive, "Connecting a drive again doesn't change that. Files can still be copied back by hand.", "The archived copy can't be checked: %v.", res.Away[0].Err)
	default:
		b.add(BackDrive, "Connect the recorded drive and check again.",
			"The archived copy can't be checked, because its drive isn't there or isn't known to be the recorded one: %v.", res.Away[0].Err)
	}
	if folder != nil {
		b.place(a, folder, files)
		b.room(volume, files)
	}
	err = unprotected(cfg, m, files)
	if err == nil {
		err = stagingKept(cfg, filepath.Dir(m.Source))
	}
	if err != nil {
		b.add(BackProtected, "If you want it back there, change [protect] in the config first and check again.", "Nothing can be written there: %v.", err)
	}
	b.NotKept = notKept(files)
	return b, nil
}

func (b *Back) unfinished() {
	advice := "If that isn't still running, run diskmap apply on its plan and approve it. It cleans up, and starts again if the originals are as planned."
	if b.Move.State == moves.Failed {
		advice = "Look for the originals at their place. This move has nothing that could be copied back."
	}
	b.add(BackNotCopied, advice, "The archive has no finished copy of this move, because its state is %q.", b.Move.State)
}

// target is the folder that the originals would be put into.
type target struct {
	path string
	dev  uint64
}

// way checks every folder that leads to the original place. It returns nil if something is wrong with one, and whether
// that is because it is in the cloud.
func (b *Back) way() (folder *target, cloud bool) {
	m := b.Move
	unchecked := func(advice, reason string, args ...any) { b.add(BackUnchecked, advice, reason, args...) }
	at := "/"
	for name := range strings.SplitSeq(m.Source, "/") {
		at = filepath.Join(at, name)
		itself := at == m.Source
		var st unix.Stat_t
		err := walk.Retry(func() error { return unix.Lstat(at, &st) })
		switch {
		case err == nil && placeholder(&st):
			unchecked("Download that folder first and check again. Nothing else was checked.", "%q is in the cloud, and looking into it would download it.", at)
			return nil, true
		case itself && m.Kind == plan.Folder: // which should be missing
			return folder, false
		case walk.Gone(err) && itself:
			b.add(BackNoParent, "If it is on a drive that isn't connected, connect that drive and check again. If you removed the emptied folder, you can make "+
				"an empty one there yourself. diskmap never makes it.", "The folder %q, which the originals were in, isn't there.", at)
			return nil, false
		case walk.Gone(err):
			b.add(BackNoParent, "If it is on a drive that isn't connected, connect that drive and check again. If it was renamed or moved, put it back first. "+
				"diskmap never makes this folder.", "The folder %q, which the originals were in, isn't there.", at)
			return nil, false
		case err != nil:
			unchecked("Once it can be read, check again.", "%q can't be looked at: %v.", at, err)
			return nil, false
		case st.Mode&unix.S_IFMT != unix.S_IFDIR:
			b.add(BackNoParent, "diskmap doesn't follow links there. Put the folder back and check again.",
				"%q, on the way to the original place, is now a link or a file, not a folder.", at)
			return nil, false
		case itself && folder != nil && folder.dev != uint64(st.Dev):
			b.add(BackTop, "diskmap can't copy this back. Files can still be copied back by hand.",
				"%q is the top folder of a volume, but a copy would first be made next to it, which is on another volume.", at)
			return nil, false
		}
		folder = &target{at, uint64(st.Dev)}
	}
	return folder, false
}

// archived adds what an audit found wrong with the copy.
func (b *Back) archived(a Audited) {
	var unreadable, found []string
	for _, u := range a.Unreadable {
		unreadable = append(unreadable, u.Path)
	}
	for _, l := range []struct {
		what  string
		paths []string
	}{{"missing", a.Missing}, {"changed", a.Changed}, {"link points elsewhere", a.Elsewhere}, {"can't be read", unreadable}} {
		if len(l.paths) == 0 {
			continue
		}
		first := l.paths[:min(3, len(l.paths))]
		line := fmt.Sprintf("%s: %q", l.what, first[0])
		for _, path := range first[1:] {
			line += fmt.Sprintf(", %q", path)
		}
		if more := len(l.paths) - len(first); more > 0 {
			line += fmt.Sprintf(" and %d more", more)
		}
		found = append(found, line)
	}
	if len(found) == 0 {
		return
	}
	code, reason := BackDiffers, fmt.Sprintf("The archived copy in %q isn't as it was recorded. %s.", a.Move.Destination, strings.Join(found, "; "))
	advice := "Nothing is copied back unless all of the copy is as recorded. To list what isn't, run: diskmap audit " + a.Move.ID
	if len(found) == 1 && len(a.Missing) > 0 && a.Intact == 0 {
		code, reason = BackNoCopy, fmt.Sprintf("None of the recorded files is in %q.", a.Move.Destination)
		advice = "If the copy was renamed or moved, put it back there and check again."
	}
	if len(found) == 1 && len(a.Changed) > 0 {
		advice += ". If only times differ, diskmap audit --full " + a.Move.ID + " can compare the contents, and files can still be copied back by hand."
	}
	if a.Unproven {
		advice = "The drive has no UUID, so it can also be another one than the recorded one. " + advice
	}
	if a.Staging != "" {
		reason += fmt.Sprintf(" Files can still be in %q, so keep that folder.", a.Staging)
		advice = "The copy was interrupted. Run diskmap apply on its plan and approve it: it finishes a copy that is partly in place, or copies again if the " +
			"originals are still there. Keep both folders until then."
		if removing(a.Move) {
			advice = "The copy was interrupted, and diskmap apply can't finish it after a removal began. Keep both folders and compare them by hand."
		}
	}
	b.Obstacles = append(b.Obstacles, Obstacle{code, reason, advice})
}

// place adds what is in the way in the folder that the originals were in. The archived copy was checked before.
func (b *Back) place(a Audited, folder *target, files []moves.File) {
	m, intact := a.Move, len(b.Obstacles) == 0
	if len(files) > 0 && files[0].Dev != folder.dev {
		b.Warnings = append(b.Warnings, Obstacle{BackVolume,
			fmt.Sprintf("%q isn't on the volume that the originals were on, going by the number that the system gives each volume.", folder.path),
			"If the originals were on a drive that isn't connected, an empty folder can be left in its place, and a copy back would go to the wrong disk. " +
				"Then connect the drive and check again. That number can also change after a restart or when a disk is replaced. " +
				"If this is the right disk, there is nothing to do."})
	}
	for _, dir := range slices.Compact([]string{folder.path, filepath.Dir(m.Source)}) { // the copy is first made in the second one
		if err := unix.Access(dir, unix.W_OK|unix.X_OK); err != nil {
			b.add(BackReadOnly, "Make it writable for you and check again.", "%q can't be written to: %v.", dir, err)
		}
	}

	unchecked := func(err error) {
		b.add(BackUnchecked, "Once it can be read, check again.", "The original place can't be looked at: %v.", err)
	}
	entries, err := os.ReadDir(folder.path)
	if err != nil {
		unchecked(err)
		return
	}
	present := make(map[string]string, len(entries))
	for _, e := range entries {
		present[plan.NameKey(e.Name())] = e.Name()
	}
	wanted := []moves.File{{Path: filepath.Base(m.Source), Kind: moves.Folder}}
	if m.Kind == plan.Files {
		wanted = files
	}
	for _, f := range wanted {
		there, taken := present[plan.NameKey(f.Path)]
		if _, err := os.Lstat(filepath.Join(folder.path, f.Path)); err == nil {
			there, taken = f.Path, true
		} else if !walk.Gone(err) {
			unchecked(err)
			return
		}
		if !taken {
			continue
		}
		path := filepath.Join(folder.path, there)
		if finder(f) {
			b.Warnings = append(b.Warnings, Obstacle{BackFinder, fmt.Sprintf("%q is there already, so the archived one would not be copied back.", path),
				"Finder makes and changes that file as it likes."})
			continue
		}
		b.add(BackTaken, takenAdvice(a, intact), "%q is there already, and diskmap never merges folders or replaces anything.", path)
		return
	}
}

func takenAdvice(a Audited, intact bool) string {
	const began = "The removal of the originals began and isn't recorded as finished, so some of them can still be there. "
	switch {
	case a.Move.State == moves.Removing && intact:
		return began + "To finish it, run diskmap apply on its plan, which prints the removal code, and then again with --remove and that code. " +
			"Or rename what is there. Then check again."
	case a.Move.State == moves.Removing:
		return began + "Keep them, because the archived copy can't be relied on now, as said above."
	case a.Move.State == moves.Verified && a.Kept > 0:
		return "diskmap hasn't removed the originals of this move, and at least some are still there as they were copied. To copy back anyway, " +
			"rename what is there first."
	}
	return "Rename or move what is there, and check again."
}

// room only refuses what surely doesn't fit, because the space that files take can be more than their length.
func (b *Back) room(volume func(root string) (mount.Volume, error), files []moves.File) {
	v, err := volume(filepath.Dir(b.Move.Source)) // where the copy is first made
	if err != nil {
		b.add(BackUnchecked, "Once it can be looked up, check again.", "The volume of the original place can't be looked up: %v.", err)
		return
	}
	b.To = &v
	var need int64
	seen := map[[2]uint64]bool{} // hard links take their room once
	for _, f := range files {
		if id := [2]uint64{f.Dev, f.Ino}; !seen[id] {
			seen[id] = true
			need += f.Size
		}
	}
	if free := int64(min(v.Free, math.MaxInt64)); need > free-plan.Margin {
		b.add(BackNoRoom, "Make room there and check again.", "Not enough room at the original place: %s free, but it needs at least %s, and %s must be left.",
			text.Size(free), text.Size(need), text.Size(plan.Margin))
	}
}

// notKept leaves out what the record has itself.
func notKept(files []moves.File) (names []string) {
	for _, f := range files {
		for name := range strings.SplitSeq(f.Lost, ", ") {
			if !slices.Contains([]string{"", "owner", "permissions", "creation time"}, name) {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// Lines says what CheckBack found, without its notes.
func (b Back) Lines(home string) []Line {
	m := b.Move
	lines := append(MoveLines(home, m), Line{Indent: 14, Text: text.Clean("move " + m.ID + ", " + m.State.String()), Whole: true}, Line{})
	head := "Nothing is in the way of copying this back."
	for _, w := range b.Warnings {
		lines = append(lines, Line{Text: "Warning: " + text.Clean(w.Reason), Whole: true}, Line{Indent: 2, Text: text.Clean(w.Advice)}, Line{})
		if w.Code == BackVolume {
			head = "Apart from that warning about the volume, nothing is in the way of copying this back."
		}
	}
	if len(b.Obstacles) > 0 {
		lines = append(lines, Line{Text: "This can't be copied back now:"})
		for _, o := range b.Obstacles {
			lines = append(lines, Line{Indent: 2, Text: text.Clean(o.Reason), Whole: true}, Line{Indent: 4, Text: text.Clean(o.Advice)})
		}
		return append(lines, Line{}, Line{Text: "This check changed nothing."})
	}
	lines = append(lines,
		Line{Text: head + " The archived copy has the recorded names, kinds, sizes and times. Contents were not read."},
		Line{Indent: 2, Text: fmt.Sprintf("To copy: %s with %s", text.Count(m.Files, "file"), text.Size(m.Bytes))},
		Line{Indent: 2, Text: "From: " + text.Clean(m.Destination), Whole: true},
		Line{Indent: 2, Text: "To: " + text.Clean(m.Source), Whole: true})
	if b.To != nil {
		where := "Free there: " + text.Size(int64(min(b.To.Free, math.MaxInt64)))
		if b.To.MountPoint != "" {
			where += ", on the volume mounted at " + text.Clean(b.To.MountPoint)
		}
		lines = append(lines, Line{Indent: 2, Text: where, Whole: true})
	}
	lines = append(lines, Line{}, Line{Text: "The archived copy would stay where it is."},
		Line{Text: "The record has no extended attributes, which include resource forks on macOS. They would come from the archived copy, and nothing can show " +
			"whether they are still complete. Access control lists and file flags would not come back."})
	if len(b.NotKept) > 0 {
		lines = append(lines, Line{Text: "Also lost, for at least one item, because the archive couldn't keep it: " + text.Clean(strings.Join(b.NotKept, ", ")), Whole: true})
	}
	return append(lines, Line{}, Line{Text: "Copying back isn't available yet. This version only checks, and this check changed nothing."})
}
