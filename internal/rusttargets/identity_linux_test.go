package rusttargets

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func TestIdentityFrom_NeedsACreationTime(t *testing.T) {
	const both = unix.STATX_INO | unix.STATX_BTIME
	for name, tc := range map[string]struct {
		st unix.Statx_t
		ok bool
	}{
		"both":           {unix.Statx_t{Mask: both, Ino: 7, Btime: unix.StatxTimestamp{Sec: 2, Nsec: 3}}, true},
		"no time":        {unix.Statx_t{Mask: unix.STATX_INO, Ino: 7, Btime: unix.StatxTimestamp{Sec: 2}}, false},
		"time is zero":   {unix.Statx_t{Mask: both, Ino: 7}, false},
		"no file number": {unix.Statx_t{Mask: unix.STATX_BTIME, Btime: unix.StatxTimestamp{Sec: 2}}, false},
	} {
		ino, born, err := identityFrom("/home/me/project/target", &tc.st)
		var refused refusal
		if tc.ok && (err != nil || ino != 7 || born != 2e9+3) || !tc.ok && !errors.As(err, &refused) {
			t.Errorf("%s: %d, %d, %v", name, ino, born, err)
		}
	}
}
