package transfer

import (
	"errors"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestListed_OpensNothingInTheCloud(t *testing.T) {
	root := t.TempDir()
	when := time.Unix(1_700_000_000, 0)
	must(t, os.Mkdir(root+"/dir", 0o755), os.WriteFile(root+"/dir/f", []byte("12345"), 0o600), os.Chtimes(root+"/dir/f", when, when))
	l := Listed{Root: root, Path: "dir/f", Size: 5, Mtime: when.Unix()}
	r, err := l.Open()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	for path, want := range map[string]string{
		"/dir":   `"dir" is in the cloud, and reading it would download it`,
		"/dir/f": `"f" is in the cloud, and reading it would download it`,
	} {
		var cloud unix.Stat_t
		must(t, unix.Lstat(root+path, &cloud))
		replace(t, &placeholder, func(st *unix.Stat_t) bool { return st.Ino == cloud.Ino })
		_, err := l.Open()
		if _, changed := errors.AsType[Changed](err); err == nil || changed || err.Error() != want {
			t.Errorf("%s: err = %v", path, err)
		}
	}
}
