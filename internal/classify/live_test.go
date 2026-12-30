package classify

import (
	"testing"

	"golang.org/x/sys/unix"
)

// An index from an earlier version can still call them user data, and the live check must not.
func TestLive_PoetryCache(t *testing.T) {
	live := NewLive("/home/me")
	at := int64(0)
	for _, name := range []string{"/", "home", "me", ".cache", "pypoetry"} {
		id, err := live.Add(at, name, unix.S_IFDIR)
		if err != nil {
			t.Fatal(err)
		}
		at = id
	}
	if _, err := live.Add(at, "loose", unix.S_IFREG); err != nil {
		t.Fatal(err)
	}
	if live.UserData(at, true) {
		t.Error("the files count as user data")
	}
}

func TestLive_Toolchain(t *testing.T) {
	for _, filesOnly := range []bool{false, true} {
		for depth := 1; depth <= 3; depth++ { // ~/.rustup, the folder with the versions, and one of them
			live := NewLive("/home/me")
			at := int64(0)
			for _, name := range append([]string{"/", "home", "me"}, []string{".rustup", "toolchains", "1.79"}[:depth]...) {
				id, err := live.Add(at, name, unix.S_IFDIR)
				if err != nil {
					t.Fatal(err)
				}
				at = id
			}
			if _, err := live.Add(at, "loose", unix.S_IFREG); err != nil {
				t.Fatal(err)
			}
			if live.UserData(at, filesOnly) {
				t.Errorf("depth %d, files only %v: counts as user data", depth, filesOnly)
			}
		}
	}
}
