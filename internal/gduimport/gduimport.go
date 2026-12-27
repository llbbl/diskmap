// Package gduimport reads a gdu JSON export into an index.
package gduimport

import (
	"bufio"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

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
	Dev       uint64 `json:"dev"` // only on a folder where it differs from its parent's
	ReadError bool   `json:"read_error"`
	Items     int64  `json:"items"`
}

// gdu leaves out what it doesn't know, so a null means a damaged export. Without this it
// would be read as zero. Fields that aren't in item can hold anything.
var noNulls = json.WithUnmarshalers(json.JoinUnmarshalers(
	refuseNull[int64](), refuseNull[uint64](), refuseNull[bool]()))

func refuseNull[T any]() *json.Unmarshalers {
	return json.UnmarshalFromFunc(func(dec *jsontext.Decoder, _ *T) error {
		if dec.PeekKind() == 'n' {
			return errors.New("unexpected null")
		}
		return errors.ErrUnsupported // decode it as usual
	})
}

type reader struct {
	*index.Counts
	dec       *jsontext.Decoder
	w         *index.Writer
	lastID    int64
	rootItems int64 // as counted by gdu, 0 if the export doesn't say
}

// Read streams an export into w and leaves Finish or Abort to the caller. It returns the
// scan's details and the number of folders gdu could not read.
func Read(in io.Reader, w *index.Writer) (index.Scan, int64, error) {
	var c index.Counts
	scan, err := read(in, w, &c)
	return scan, c.Warnings.Load(), err
}

func read(in io.Reader, w *index.Writer, c *index.Counts) (index.Scan, error) {
	// Duplicate keys are allowed because checking for them costs time on every item.
	r := &reader{Counts: c, w: w, dec: jsontext.NewDecoder(bufio.NewReaderSize(in, 1<<20),
		jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))}
	scan, err := r.export()
	if err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return scan, fmt.Errorf("gdu export, near byte %d: %w", r.dec.InputOffset(), err)
	}
	return scan, nil
}

// export reads the whole document: [1, 2, {header}, [root folder]].
func (r *reader) export() (index.Scan, error) {
	scan := index.Scan{Source: "gdu"}
	if err := r.expect('['); err != nil {
		return scan, err
	}
	var major, minor int64
	if err := json.UnmarshalDecode(r.dec, &major, noNulls); err != nil {
		return scan, err
	}
	if major != 1 {
		return scan, fmt.Errorf("unsupported format version %d", major)
	}
	if err := json.UnmarshalDecode(r.dec, &minor, noNulls); err != nil {
		return scan, err
	}
	// gdu writes the header after its scan, so this is the end time.
	var header struct {
		Timestamp int64 `json:"timestamp"`
	}
	if r.dec.PeekKind() == 'n' {
		return scan, errors.New("the header is null")
	}
	if err := json.UnmarshalDecode(r.dec, &header, noNulls); err != nil {
		return scan, err
	}
	scan.FinishedAt = header.Timestamp
	if err := r.expect('['); err != nil {
		return scan, err
	}
	root, err := r.dir(0, 0)
	if err != nil {
		return scan, err
	}
	scan.Roots = []string{root}
	// gdu --depth leaves out what is below the limit, which would look like empty folders.
	if items := r.Dirs.Load() + r.Files.Load(); r.rootItems != 0 && r.rootItems != items {
		return scan, fmt.Errorf("incomplete export: it lists %d of %d items (made with --depth?)", items, r.rootItems)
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
// dev is the parent's device, or 0 for the one the scan started on, which gdu doesn't name.
func (r *reader) dir(parent int64, dev uint64) (string, error) {
	d, err := r.item(parent == 0)
	if err != nil {
		return "", err
	}
	if d.Dev != 0 {
		dev = d.Dev
	}
	if parent == 0 {
		r.rootItems = d.Items
	}
	r.lastID++
	id := r.lastID
	if err := r.w.AddDir(index.Dir{ID: id, Parent: parent, Name: d.Name, Mtime: d.Mtime}); err != nil {
		return "", err
	}
	r.Dirs.Add(1)
	if d.ReadError {
		r.Warnings.Add(1)
		if err := r.w.AddSkip(id, index.Unreadable); err != nil {
			return "", err
		}
	}
	for {
		switch r.dec.PeekKind() {
		case ']':
			return d.Name, r.expect(']')
		case '[':
			if err := r.expect('['); err != nil {
				return "", err
			}
			if _, err := r.dir(id, dev); err != nil {
				return "", err
			}
		default:
			f, err := r.item(false)
			if err != nil {
				return "", err
			}
			row := index.File{Dir: id, Name: f.Name, Size: f.Asize, Allocated: f.Dsize, Mtime: f.Mtime, Ino: f.Ino}
			if f.Ino != 0 {
				row.Dev = dev
			}
			if err := r.w.AddFile(row); err != nil {
				return "", err
			}
			r.Files.Add(1)
			r.Allocated.Add(f.Dsize)
		}
	}
}

func (r *reader) item(root bool) (item, error) {
	var it item
	if err := json.UnmarshalDecode(r.dec, &it, noNulls); err != nil {
		return it, err
	}
	if it.Name == "" {
		return it, errors.New("item without a name")
	}
	// Only a root has a path as its name. Others get joined to one later, so they must not
	// lead anywhere else.
	if !root && (it.Name == "." || it.Name == ".." || strings.ContainsAny(it.Name, "/\x00")) {
		return it, fmt.Errorf("%q can't be the name of a file or folder", it.Name)
	}
	if it.Asize < 0 || it.Dsize < 0 {
		return it, fmt.Errorf("%q has a negative size", it.Name)
	}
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
