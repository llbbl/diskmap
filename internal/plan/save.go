package plan

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

const nameLayout = "plan-20060102-150405.000.json"

var rename = index.RenameNew // replaced in tests

// Save writes the plan to a new file in the plans folder of dataDir, which must exist, and
// returns its path. On error, or if ctx is cancelled, it leaves nothing behind.
func (p *Plan) Save(ctx context.Context, dataDir string) (path string, err error) {
	if err := index.CheckFile(p.Index, p.file); err != nil {
		return "", err
	}
	if err := p.complete(ctx); err != nil {
		return "", err
	}
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	whole := *p
	whole.Format, whole.Entries = copyFormat, p.All()
	if len(p.Seen) > 0 {
		whole.Format = format
	}
	if err := enc.Encode(whole); err != nil {
		return "", err
	}
	if err := index.CheckDataDir(dataDir); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	dir := filepath.Join(dataDir, "plans")
	if err := os.Mkdir(dir, 0o700); err == nil {
		defer func() {
			if path == "" {
				_ = os.Remove(dir) // stays if something else was put in it meanwhile
			}
		}()
	} else if !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	if st, err := os.Lstat(dir); err != nil {
		return "", err
	} else if !st.IsDir() {
		return "", fmt.Errorf("%s is not a folder", dir)
	}
	// Like the index, a plan names private files. CreateTemp lets only the owner read it.
	f, err := os.CreateTemp(dir, ".plan-*.partial")
	if err != nil {
		return "", err
	}
	defer func() {
		if path == "" {
			err = errors.Join(err, os.Remove(f.Name()))
		}
	}()
	_, err = f.Write(data.Bytes())
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close(), ctx.Err()); err != nil {
		return "", err
	}
	// Again, because looking up a share can take long enough for another scan to replace the index.
	if err := index.CheckFile(p.Index, p.file); err != nil {
		return "", err
	}
	final := filepath.Join(dir, p.Created.Format(nameLayout))
	if err := rename(f.Name(), final); errors.Is(err, unix.ENOTSUP) {
		return "", fmt.Errorf("the filesystem of %s can't rename a file without the risk of replacing another plan", dataDir)
	} else if err != nil {
		return "", err
	}
	return final, nil
}

// SavedFile is a file in the plans folder. It is what the file says, which only Check can confirm.
type SavedFile struct {
	Path    string
	Saved   time.Time // the last change, zero if unknown
	Index   string    // the path of the index that the plan reads
	Folders int
	Size    int64
	Err     error // why it can't be used as a plan, which can hold text that isn't safe to print
}

// List returns the plans that were saved in dataDir, the newest first.
func List(dataDir string) ([]SavedFile, error) {
	// Or else a drive that is away would look like one without plans.
	if err := index.CheckDataDir(dataDir); err != nil {
		return nil, err
	}
	dir := filepath.Join(dataDir, "plans")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var found []SavedFile
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		s := SavedFile{Path: filepath.Join(dir, e.Name())}
		if st, err := e.Info(); err == nil {
			s.Saved = st.ModTime()
		}
		f, err := read(s.Path)
		if err != nil {
			s.Err = err
		} else {
			s.Index, s.Folders = f.plan.Index, len(f.plan.Entries)
			for _, e := range f.plan.Entries {
				s.Size = sum(s.Size, max(e.Logical, e.Allocated))
			}
		}
		found = append(found, s)
	}
	slices.SortFunc(found, func(a, b SavedFile) int {
		return cmp.Or(b.Saved.Compare(a.Saved), cmp.Compare(b.Path, a.Path)) // the names have the time too
	})
	return found, nil
}

// complete looks at the destinations again. It returns an error if the plan can't be saved, or a
// saved one no longer holds, because something isn't known or wouldn't fit.
func (p *Plan) complete(ctx context.Context) error {
	if err := p.refresh(ctx); err != nil {
		return err
	}
	if len(p.Entries)+len(p.Seen) == 0 {
		return errors.New("there is nothing to move")
	}
	if p.RulesChanged {
		return fmt.Errorf("the [rules] in the config differ from those stored in the index. To apply the new ones, run: %s", classify.Command(p.Index))
	}
	if p.ScanID == "" {
		return errors.New("its index is from an older diskmap and has no scan ID, so a saved plan could be used with another scan. Scan or import again first")
	}
	if !utf8.ValidString(p.Index) {
		return fmt.Errorf("the path of the index is not valid UTF-8: %q", p.Index)
	}
	for _, d := range p.Destinations {
		if d.Problem != "" {
			return fmt.Errorf("destination %s at %s: %s", d.Name, d.Root, d.Problem)
		}
		if d.Short {
			return fmt.Errorf("destination %s at %s doesn't have enough room: %s needed, %s free, and %s must stay free",
				d.Name, d.Root, text.Size(d.Need), text.Size(d.Free), text.Size(Margin))
		}
		if !utf8.ValidString(d.Root) {
			return fmt.Errorf("the root of destination %s is not valid UTF-8: %q", d.Name, d.Root)
		}
	}
	return nil
}
