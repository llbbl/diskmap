package doctor

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestRun_RealProbes(t *testing.T) {
	base := t.TempDir()
	conf := filepath.Join(base, "config.toml")
	folder := filepath.Join(base, "folder")
	write(t, filepath.Join(folder, "file"), "x")
	write(t, conf, fmt.Sprintf("[destinations.mounted]\nroot = '/dev'\n[destinations.plain]\nroot = %q\n", folder))
	t.Setenv("DISKMAP_CONFIG", conf)
	var out bytes.Buffer
	if code := Report(&out, findings(system())); code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	for _, want := range []string{
		"unknown  Full Disk Access: exists only on macOS",
		"unknown  destinations.mounted: /dev is a connected ",
		"This system can't tell which drive it is",
		"fail     destinations.plain: " + folder + " exists but is not a connected drive",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in\n%s", want, &out)
		}
	}
}

func TestSystem_IsLinux(t *testing.T) {
	if !system().Linux {
		t.Error("doctor would run the checks for macOS")
	}
}
