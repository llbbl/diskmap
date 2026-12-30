package duplicates

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/index"
)

func TestCheck_RealClones(t *testing.T) {
	d := newDisk(t)
	const size = 64 << 10
	d.put("a", strings.Repeat("x", size))
	for _, name := range []string{"clone", "clone2", "edited"} {
		if err := unix.Clonefile(d.home+"/a", d.home+"/"+name, 0); err != nil {
			t.Skip("no clones here:", err)
		}
	}
	// The same content again, in blocks of its own.
	f, err := os.OpenFile(d.home+"/edited", os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteString("x")
	must(t, err, f.Sync(), f.Close(), os.Chtimes(d.home+"/edited", time.Time{}, time.Unix(7, 0)))
	for _, name := range []string{"clone", "clone2", "edited"} {
		d.list(name)
	}
	d.put("other", strings.Repeat("x", size))
	d.scan()
	c := d.check()
	same(t, "groups", d.groups(c), []string{"65536: a+clone+clone2 edited other"})
	if c.Space.UpTo != 2*size || c.Space.Causes != nil || c.Groups.Files != 5 || c.Groups.Extra != 4*size {
		t.Errorf("%+v, %+v", c.Space, c.Groups)
	}
}

// Clones have the same number even if each has a resource fork of its own.
func TestCheck_ClonesWithForks(t *testing.T) {
	d := newDisk(t)
	const size, fork = 64 << 10, 1 << 20
	d.write("a", strings.Repeat("x", size))
	if err := unix.Clonefile(d.home+"/a", d.home+"/clone", 0); err != nil {
		t.Skip("no clones here:", err)
	}
	for _, name := range []string{"a", "clone"} {
		path := d.home + "/" + name
		if err := os.WriteFile(path+"/..namedfork/rsrc", []byte(strings.Repeat(name[:1], fork)), 0o600); err != nil {
			t.Skip("no resource forks here:", err)
		}
		must(t, os.Chtimes(path, time.Time{}, time.Unix(7, 0)))
		d.list(name)
	}
	d.scan()
	c := d.check()
	same(t, "groups", d.groups(c), []string{"65536: a clone"})
	if c.Space.UpTo != size+fork || !slices.Equal(c.Space.Causes, []index.Cause{CauseClones}) {
		t.Errorf("%+v, %+v", c.Space, c.Groups)
	}
}
