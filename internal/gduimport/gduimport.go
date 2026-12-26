// Package gduimport reads a gdu JSON export into an index.
package gduimport

import (
	"bufio"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"github.com/llbbl/diskmap/internal/index"
)

// item is a folder or a file. gdu leaves out fields that are zero, and gives a
// folder's own size only as part of gdu_asize and gdu_dsize, which are not needed.
type item struct {
	Name      string `json:"name"`
	Asize     int64  `json:"asize"`
	Dsize     int64  `json:"dsize"`
	Mtime     int64  `json:"mtime"`
	Ino       uint64 `json:"ino"`
	ReadError bool   `json:"read_error"`
	Items     int64  `json:"items"`
}

type reader struct {
	dec        *jsontext.Decoder
	w          *index.Writer
	lastID     int64
	unreadable int64
	items      int64 // read so far, folders included
	rootItems  int64 // as counted by gdu, 0 if the export doesn't say
}

// Read streams an export into w. It returns the scan's details and the number of
// folders gdu could not read, whose contents are missing from the export.
func Read(in io.Reader, w *index.Writer) (index.Scan, int64, error) {
	// Duplicate keys are allowed because checking for them costs time on every item.
	r := &reader{w: w, dec: jsontext.NewDecoder(bufio.NewReaderSize(in, 1<<20),
		jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))}
	scan, err := r.export()
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return scan, 0, fmt.Errorf("gdu export, near byte %d: %w", r.dec.InputOffset(), err)
	}
	return scan, r.unreadable, nil
}

// export reads the whole document: [1, 2, {header}, [root folder]].
func (r *reader) export() (index.Scan, error) {
	scan := index.Scan{Source: "gdu"}
	if err := r.expect('['); err != nil {
		return scan, err
	}
	var major, minor int
	if err := json.UnmarshalDecode(r.dec, &major); err != nil {
		return scan, err
	}
	if major != 1 {
		return scan, fmt.Errorf("unsupported format version %d", major)
	}
	if err := json.UnmarshalDecode(r.dec, &minor); err != nil {
		return scan, err
	}
	// gdu writes the header after its scan, so this is the end time.
	var header struct {
		Timestamp int64 `json:"timestamp"`
	}
	if err := json.UnmarshalDecode(r.dec, &header); err != nil {
		return scan, err
	}
	scan.FinishedAt = header.Timestamp
	if err := r.expect('['); err != nil {
		return scan, err
	}
	root, err := r.dir(0)
	if err != nil {
		return scan, err
	}
	scan.Roots = []string{root}
	// gdu --depth leaves out what is below the limit, which would look like empty folders.
	if r.rootItems != 0 && r.rootItems != r.items {
		return scan, fmt.Errorf("incomplete export: it lists %d of %d items (made with --depth?)", r.items, r.rootItems)
	}
	if err := r.expect(']'); err != nil {
		return scan, err
	}
	if _, err := r.dec.ReadToken(); err == nil {
		return scan, errors.New("unexpected data after the export")
	} else if !errors.Is(err, io.EOF) {
		return scan, err
	}
	return scan, nil
}

// dir reads a folder whose opening bracket is already consumed, and returns its name.
func (r *reader) dir(parent int64) (string, error) {
	d, err := r.item()
	if err != nil {
		return "", err
	}
	if parent == 0 {
		r.rootItems = d.Items
	}
	if d.ReadError {
		r.unreadable++
	}
	r.lastID++
	id := r.lastID
	if err := r.w.AddDir(index.Dir{ID: id, Parent: parent, Name: d.Name, Mtime: d.Mtime}); err != nil {
		return "", err
	}
	for {
		switch r.dec.PeekKind() {
		case ']':
			return d.Name, r.expect(']')
		case '[':
			if err := r.expect('['); err != nil {
				return "", err
			}
			if _, err := r.dir(id); err != nil {
				return "", err
			}
		default:
			f, err := r.item()
			if err != nil {
				return "", err
			}
			if err := r.w.AddFile(index.File{Dir: id, Name: f.Name, Size: f.Asize, Allocated: f.Dsize,
				Mtime: f.Mtime, Ino: f.Ino}); err != nil {
				return "", err
			}
		}
	}
}

func (r *reader) item() (item, error) {
	var it item
	if err := json.UnmarshalDecode(r.dec, &it); err != nil {
		return it, err
	}
	if it.Name == "" {
		return it, errors.New("item without a name")
	}
	r.items++
	return it, nil
}

func (r *reader) expect(kind jsontext.Kind) error {
	tok, err := r.dec.ReadToken()
	if err != nil {
		return err
	}
	if tok.Kind() != kind {
		return fmt.Errorf("found %s, expected %s", tok.Kind(), kind)
	}
	return nil
}
