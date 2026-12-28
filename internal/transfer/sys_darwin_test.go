package transfer

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/plan"
)

// systemAttributes adds what only macOS has.
func systemAttributes(t *testing.T, s string) {
	t.Helper()
	must(t, write(s+"/mac", "x"),
		unix.Lsetxattr(s+"/mac", "com.apple.ResourceFork", []byte(strings.Repeat("fork", 1<<20)), 0),
		unix.Lsetxattr(s+"/mac", "com.apple.FinderInfo", []byte("TEXTtest"+strings.Repeat("\x00", 24)), 0),
		unix.Lsetxattr(s+"/mac", "com.apple.metadata:_kMDItemUserTags", []byte("tags"), 0),
		unix.Lsetxattr(s+"/mac", "com.apple.quarantine", []byte("0081;5f000000;Test;"), 0),
		os.Symlink("mac", s+"/tagged link"), unix.Lsetxattr(s+"/tagged link", attr, []byte("link"), 0))
}

func TestCopy_NotesFlagsAndACL(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	must(t, exec.Command("/bin/chmod", "+a", "everyone deny delete", j.Source+"/dir").Run(),
		unix.Chflags(j.Source+"/z", unix.UF_IMMUTABLE|unix.UF_HIDDEN))
	t.Cleanup(func() {
		must(t, unix.Chflags(j.Source+"/z", 0), exec.Command("/bin/chmod", "-N", j.Source+"/dir").Run())
	})
	before := snapshot(t, j.Source, true)
	files, err := Copy(t.Context(), j)
	must(t, err)
	for _, f := range files {
		if want := map[string]string{"dir": "ACL", "z": "flags 0x8002"}[f.Path]; f.Lost != want {
			t.Errorf("%q lost %q, want %q", f.Path, f.Lost, want)
		}
	}
	j.discarded(t)
	equal(t, "original", before, snapshot(t, j.Source, true))
}

func TestCopy_LinkWithoutTarget(t *testing.T) {
	j := newJob(t, plan.Folder)
	j.small(t)
	must(t, unix.Symlink("", j.Source+"/nowhere"))
	if _, err := Copy(t.Context(), j); err == nil || !strings.Contains(err.Error(), "without a target") || exists(j.entry()) {
		t.Errorf("err = %v", err)
	}
}
