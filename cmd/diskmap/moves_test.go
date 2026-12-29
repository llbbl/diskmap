package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/llbbl/diskmap/internal/moves"
	"github.com/llbbl/diskmap/internal/plan"
)

func TestMoves(t *testing.T) {
	base := t.TempDir()
	data, conf := base+"/data", base+"/conf/config.toml"
	if err := errors.Join(os.Mkdir(data, 0o755), os.Mkdir(base+"/conf", 0o755), os.WriteFile(data+"/index", nil, 0o600), os.WriteFile(conf, fmt.Appendf(nil, "data_dir = %q\n", data), 0o600)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISKMAP_CONFIG", conf)
	t.Setenv("HOME", base)
	// printed also checks that listing changes nothing.
	printed := func() (string, error) {
		t.Helper()
		before := tree(t, base)
		var out strings.Builder
		err := listMoves(nil, &out)
		if after := tree(t, base); !maps.Equal(before, after) {
			t.Errorf("before %v\nafter  %v", before, after)
		}
		if all := out.String() + fmt.Sprint(err); strings.ContainsAny(all, "\x1b\u202e") || !utf8.ValidString(all) {
			t.Errorf("printed %q, %q", out.String(), err)
		}
		return out.String(), err
	}

	if out, err := printed(); err != nil || out != "Nothing was moved yet. Moves of rust-targets are not in this list.\n" {
		t.Errorf("printed %q, %v", out, err)
	}

	r, err := moves.Open(data, conf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(data+"/moves.db", data+"/away"); err != nil {
		t.Fatal(err)
	}
	if out, err := printed(); err != nil || strings.Contains(out, "Nothing was moved") || !strings.HasSuffix(out, "\nThe file that could be read has no moves.\n") {
		t.Errorf("printed %q, %v", out, err)
	}
	if err := os.Rename(data+"/away", data+"/moves.db"); err != nil {
		t.Fatal(err)
	}
	m := moves.Move{Plan: "p", Entry: "e", Source: base + "/old\x1b[2J\n\u202e\xff", DestinationName: "nas", Root: "/drive", Destination: "/drive/old\x1b\n", Kind: plan.Folder, Files: 1, Bytes: 200 << 20}
	first, errFirst := r.Begin(m)
	m.Source, m.Destination, m.Kind = base+"/music", "/drive/music", plan.Files
	second, errSecond := r.Begin(m)
	if err := errors.Join(errFirst, errSecond, r.Change(second, moves.Failed), r.Close()); err != nil {
		t.Fatal(err)
	}
	out, err := printed()
	lines := strings.Split(out, "\n")
	if err != nil || len(lines) != 4 || lines[2] != "To compare the copies with this record, run: diskmap audit" ||
		!strings.HasSuffix(lines[0], "  failed       200 MiB  "+second+"  ~/music (only the files directly in it) to /drive/music") ||
		!strings.HasSuffix(lines[1], `  copying      200 MiB  `+first+`  ~/old\x1b[2J\n\u202e\xff to /drive/old\x1b\n`) {
		t.Errorf("err = %v, printed\n%s", err, out)
	}

	r, err = moves.Open(data, conf)
	if err != nil {
		t.Fatal(err)
	}
	m.Destination = "/drive/removed"
	third, err := r.Begin(m)
	if err := errors.Join(err, r.Verify(third, []moves.File{{Path: "a", Kind: moves.Regular, Size: m.Bytes, SHA256: [32]byte{1}}})); err != nil {
		t.Fatal(err)
	}
	for _, state := range []moves.State{moves.Removing, moves.Done} {
		if err := r.Change(third, state); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("  %-8s     200 MiB  %s  ~/music (only the files directly in it) to /drive/removed", state, third)
		if out, err := printed(); err != nil || !strings.HasSuffix(strings.Split(out, "\n")[0], want) {
			t.Errorf("err = %v, want %q first, printed\n%s", err, want, out)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(base + "/conf/moves.db"); err != nil {
		t.Fatal(err)
	}
	if out, err := printed(); err != nil || !strings.HasPrefix(out, "Warning: Only ") || !strings.Contains(out, "is missing") || !strings.Contains(out, second) {
		t.Errorf("printed %q, %v", out, err)
	}
	if err := os.WriteFile(data+"/moves.db", []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := printed(); err == nil || out != "" {
		t.Errorf("printed %q, %v", out, err)
	}
	if err := listMoves([]string{"x"}, &strings.Builder{}); err == nil || err.Error() != "usage: "+usageMoves {
		t.Errorf("err = %v", err)
	}
}
