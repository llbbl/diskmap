package moves

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/llbbl/diskmap/internal/text"
)

// List is what the record says, without the files of the moves.
type List struct {
	Moves []Move // the newest first
	// Notes says what is wrong with the two files, if anything. Like the paths of a move, it isn't
	// safe to print yet.
	Notes []string
	// Unusable is set if Read found that Open would refuse the files: they contradict each other about any move, or one
	// can't be used. A missing file or an interrupted change doesn't count, because Open repairs that. Open alone also
	// looks for damage in the whole of both files.
	Unusable bool
	Busy     bool // Unusable, but only because a file is being written right now
}

// Read reads the record without creating or changing anything. One usable file is enough. It is
// empty if both files are missing.
func Read(dataDir, config string) (List, error) {
	paths, err := locate(dataDir, config)
	if err != nil {
		return List{}, err
	}
	var dbs [2]*database
	var found [2][]Move
	var why [2]error
	for i, path := range paths {
		if i == 0 {
			// Without the drive, it isn't known whether the file is missing.
			if why[i] = checkDrive(dataDir); why[i] != nil {
				continue
			}
		}
		if dbs[i], why[i] = open(path, readOnly); why[i] != nil {
			if err := checkJournal(path); errors.Is(why[i], fs.ErrNotExist) && err != nil {
				why[i] = err
			}
			continue
		}
		defer func() { _ = dbs[i].Close() }() // it was only read
		found[i], why[i] = dbs[i].moves()
	}
	gone := func(i int) bool { return errors.Is(why[i], fs.ErrNotExist) }
	switch {
	case gone(0) && gone(1):
		return List{}, nil
	case why[0] != nil && why[1] != nil:
		return List{}, fmt.Errorf("the record of moves can't be read: %w; %w", why[0], why[1])
	case why[0] != nil || why[1] != nil:
		bad := 0
		if why[1] != nil {
			bad = 1
		}
		reason := why[bad].Error()
		if gone(bad) {
			reason = paths[bad] + " is missing"
		}
		return List{Moves: found[1-bad], Unusable: !gone(bad) && !errors.Is(why[bad], errInterrupted), Busy: busy(why[bad]),
			Notes: []string{fmt.Sprintf("Only %s could be read: %s. The other file can be further ahead.", paths[1-bad], reason)}}, nil
	}
	if err := separate(dbs[0], dbs[1]); err != nil {
		return List{}, err
	}
	return merge(paths, found), nil
}

// ReadFiles returns the files of a move that Read returned, if they are what was verified. It creates
// and changes nothing either.
func ReadFiles(dataDir, config string, m Move) ([]File, error) {
	paths, err := locate(dataDir, config)
	if err != nil {
		return nil, err
	}
	why := fmt.Errorf("the list of files of move %s can't be read", m.ID)
	for _, path := range paths {
		files, err := readFiles(path, m)
		if err == nil {
			return files, nil
		}
		why = fmt.Errorf("%w; %w", why, err)
	}
	return nil, why
}

func readFiles(path string, m Move) (files []File, err error) {
	db, err := open(path, readOnly)
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }() // it was only read
	for f, err := range db.files(m.ID) {
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	if sum, err := manifest(m, Each(files)); err != nil {
		return nil, err
	} else if sum != m.Manifest {
		return nil, fmt.Errorf("%s has another list of files for move %s", path, m.ID)
	}
	return files, nil
}

// merge takes each move from the file in which it is further ahead.
func merge(paths [2]string, found [2][]Move) List {
	list := List{Moves: found[0]}
	others := byID(found[1])
	var differ int64
	for i, m := range list.Moves {
		o, ok := others[m.ID]
		delete(others, m.ID)
		if ok && m == o {
			continue
		}
		if ok && !leads(m, o) && !leads(o, m) {
			list.Unusable = true
			list.Notes = append(list.Notes, fmt.Sprintf("%s and %s contradict each other about move %s. Nothing can be moved until one of them is corrected or moved away.", paths[0], paths[1], m.ID))
		} else {
			differ++
		}
		if o.State > m.State || leads(o, m) {
			list.Moves[i] = o
		}
	}
	for _, o := range others {
		differ++
		list.Moves = append(list.Moves, o)
	}
	if differ > 0 {
		list.Notes = append(list.Notes, fmt.Sprintf("%s and %s differ about %s, as they can during a move or after one was interrupted. This list has the state that is further ahead.",
			paths[0], paths[1], text.Count(differ, "move")))
	}
	slices.SortFunc(list.Moves, func(a, b Move) int {
		return cmp.Or(cmp.Compare(b.At[Copying], a.At[Copying]), cmp.Compare(a.ID, b.ID))
	})
	return list
}
