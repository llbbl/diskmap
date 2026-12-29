package transfer

import (
	"errors"
	"io/fs"
	"os"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/plan"
)

func TestOriginals(t *testing.T) {
	j, files := moved(t, plan.Folder, func(s string) error {
		return errors.Join(os.Mkdir(s+"/far", 0o755), write(s+"/far/c", "third"))
	})
	for f, err := range Originals(j.Source, files) {
		if err != nil {
			t.Errorf("before any change: %q: %v", f.Path, err)
		}
	}
	z := j.Source + "/z"
	must(t, os.Remove(j.Source+"/a"), // dir/hard is another name of it
		os.Truncate(j.Source+"/dir/b", 1),
		write(z+"2", "last"), retime(z+"2", status(t, z).Mtim.Nano()), os.Rename(z+"2", z),
		os.Rename(j.Source+"/far", j.Source+"/near"), os.Symlink("near", j.Source+"/far"))

	got := map[string]error{}
	for f, err := range Originals(j.Source, files) {
		got[f.Path] = err
	}
	if len(got) != 6 || got["link"] != nil || got["dir/hard"] != nil || !errors.Is(got["a"], fs.ErrNotExist) {
		t.Errorf("%v", got)
	}
	fails(t, got["dir/b"], "another size")
	fails(t, got["z"], "it was replaced")
	if err := got["far/c"]; !errors.Is(err, unix.ENOTDIR) && !errors.Is(err, unix.ELOOP) {
		t.Errorf("behind a link: %v", err)
	}
}
