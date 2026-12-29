package mount

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// settled reads until two reads in a row are the same, because a mount or unmount during a read can hide another entry.
func settled(read func() ([]byte, error)) ([]byte, error) {
	var before []byte
	for i := range 6 {
		now, err := read()
		if err != nil {
			return nil, err
		}
		if i > 0 && bytes.Equal(before, now) {
			return now, nil
		}
		before = now
	}
	return nil, errors.New("it keeps changing")
}

// parsePoints reads the format of /proc/self/mountinfo, which proc_pid_mountinfo(5) describes. It fails as a whole,
// because a mount that is left out would look like a plain folder.
func parsePoints(table string) ([]Point, error) {
	var points []Point
	for line := range strings.Lines(table) {
		fields := strings.Split(strings.TrimSuffix(line, "\n"), " ")
		// Any number of optional fields comes before the "-".
		end := slices.Index(fields[min(6, len(fields)):], "-") + 6
		if end < 6 || end+1 >= len(fields) {
			return nil, fmt.Errorf("unexpected line in the list of mounts: %.200q", line)
		}
		id, err := strconv.Atoi(fields[0])
		if err != nil {
			return nil, fmt.Errorf("unexpected line in the list of mounts: %.200q", line)
		}
		points = append(points, Point{ID: id, Path: unescape(fields[4]), FileSystem: fields[end+1]})
	}
	if len(points) == 0 {
		return nil, errors.New("the list of mounts is empty")
	}
	return points, nil
}

// unescape decodes the octal escapes that stand for spaces, tabs, newlines and backslashes.
func unescape(s string) string {
	var b []byte
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if c, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b = append(b, byte(c))
				i += 3
				continue
			}
		}
		b = append(b, s[i])
	}
	return string(b)
}

// parseID returns the mount ID in the text of /proc/self/fdinfo/N.
func parseID(info string) (int, error) {
	for line := range strings.Lines(info) {
		if id, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			return strconv.Atoi(strings.TrimSpace(id))
		}
	}
	return 0, fmt.Errorf("the system doesn't say which mount it is on")
}

// under returns the points at or below path.
func under(points []Point, path string) (found []Point) {
	for _, p := range points {
		if strings.HasPrefix(p.Path+"/", strings.TrimSuffix(path, "/")+"/") {
			found = append(found, p)
		}
	}
	return found
}

// local is only good for messages, because a type that isn't known here counts as local. FUSE types count as remote, as
// most of them don't tell, except for fuseblk, which needs a block device.
func local(fileSystem string) bool {
	switch fileSystem {
	case "", "nfs", "nfs4", "cifs", "smb3", "ceph", "9p", "afs", "lustre", "virtiofs", "vboxsf", "fuse":
		return false
	}
	return !strings.HasPrefix(fileSystem, "fuse.")
}
