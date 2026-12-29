package mount

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const table = `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
30 22 8:17 / /mnt/archive rw,relatime shared:5 master:2 - ext4 /dev/sdb1 rw
31 22 8:33 / /mnt/my\040old\011drive\134040 rw - xfs /dev/sdc1 rw
32 22 8:1 /home/me/a\040-\040b /home/me/bound rw,relatime - ext4 /dev/sda1 rw
33 30 0:44 / /mnt/archive rw - tmpfs  rw
34 22 0:45 / /mnt/archive2 rw propagate_from:3 unbindable - nfs4 nas:/export rw
35 22 8:49 / /mnt/old\040 rw - ext4 /dev/sdd1 rw
`

func TestParsePoints(t *testing.T) {
	want := []Point{
		{22, "/", "ext4"},
		{30, "/mnt/archive", "ext4"},
		{31, "/mnt/my old\tdrive\\040", "xfs"},
		{32, "/home/me/bound", "ext4"},
		{33, "/mnt/archive", "tmpfs"},
		{34, "/mnt/archive2", "nfs4"},
		{35, "/mnt/old ", "ext4"},
	}
	if got, err := parsePoints(table); err != nil || !slices.Equal(got, want) {
		t.Errorf("%+v, %v", got, err)
	}
	long := "40 22 0:50 / /mnt/long rw - overlay overlay rw,lowerdir=" + strings.Repeat("/layer:", 100_000) + "\n"
	if got, err := parsePoints(long + table); err != nil || len(got) != 8 || got[0].FileSystem != "overlay" {
		t.Errorf("long line: %d mounts, %v", len(got), err)
	}
}

func TestSettled(t *testing.T) {
	failed := errors.New("failed")
	for reads, want := range map[string]string{"aa": "a", "abb": "b", "ababbc": "b", "abababab": "", "x": "", "ax": "", "abx": ""} {
		at := 0
		got, err := settled(func() ([]byte, error) {
			at++
			if reads[at-1] == 'x' {
				return nil, failed
			}
			return []byte(reads[at-1 : at]), nil
		})
		if string(got) != want || (err == nil) != (want != "") || errors.Is(err, failed) != strings.Contains(reads, "x") {
			t.Errorf("%s: %q, %v", reads, got, err)
		}
	}
}

func TestParsePoints_Malformed(t *testing.T) {
	if got, err := parsePoints(""); err == nil || got != nil {
		t.Errorf("empty: %+v, %v", got, err)
	}
	for _, line := range []string{
		"\n",
		"30 22 8:17 / /mnt/archive\n",
		"30 22 8:17 / /mnt/archive rw shared:5 ext4 /dev/sdb1 rw\n",
		"30 22 8:17 / /mnt/archive rw -\n",
		"x 22 8:17 / /mnt/archive rw - ext4 /dev/sdb1 rw\n",
	} {
		if got, err := parsePoints(table + line); err == nil || got != nil {
			t.Errorf("%q: %+v, %v", line, got, err)
		}
	}
}

func TestParseID(t *testing.T) {
	if id, err := parseID("pos:\t0\nflags:\t012000000\nmnt_id:\t30\nino:\t2\n"); id != 30 || err != nil {
		t.Errorf("%d, %v", id, err)
	}
	for _, info := range []string{"", "pos:\t0\n", "mnt_id:\t\n"} {
		if _, err := parseID(info); err == nil {
			t.Errorf("%q: no error", info)
		}
	}
}

func TestUnder(t *testing.T) {
	points, err := parsePoints(table)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string][]int{
		"/":                {22, 30, 31, 32, 33, 34, 35},
		"/mnt":             {30, 31, 33, 34, 35},
		"/mnt/archive":     {30, 33},
		"/mnt/archive/sub": nil,
		"/home/me":         {32}, // on the same device
		"/home/m":          nil,
	} {
		var got []int
		for _, p := range under(points, path) {
			got = append(got, p.ID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("under %q: %v, want %v", path, got, want)
		}
	}
}

func TestLocal(t *testing.T) {
	for fileSystem, want := range map[string]bool{"ext4": true, "btrfs": true, "fuseblk": true, "": false, "nfs": false, "nfs4": false,
		"cifs": false, "smb3": false, "ceph": false, "9p": false, "afs": false, "lustre": false, "virtiofs": false, "vboxsf": false,
		"fuse": false, "fuse.sshfs": false, "fuse.unheard-of": false} {
		if got := local(fileSystem); got != want {
			t.Errorf("local(%q) = %v", fileSystem, got)
		}
	}
}
