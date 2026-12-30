package main

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/llbbl/diskmap/internal/plan"
)

func TestPlan_KeptBeside(t *testing.T) {
	base, _, volume := copyable(t, "Documents/old")
	conf := os.Getenv("DISKMAP_CONFIG")
	text, err := os.ReadFile(conf)
	st, failed := os.Stat(base + "/home/Documents/old/x")
	if err := errors.Join(err, failed, os.RemoveAll(base+"/data/plans"), os.MkdirAll(base+"/drive/Docs/old", 0o755),
		os.WriteFile(conf, append(text, "[destinations.nas.taken]\n\"~/Documents\" = \"keep-both\"\n"...), 0o600)); err != nil {
		t.Fatal(err)
	}
	target := base + "/drive/Docs/old (diskmap " + st.ModTime().UTC().Format(time.DateOnly) + ")"
	warning := "something that isn't known to be the same is already at " + base + "/drive/Docs/old, so this is kept beside it"
	run := func(do func(out *strings.Builder) error) string {
		t.Helper()
		var out strings.Builder
		if err := do(&out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	printed := func(out string) {
		t.Helper()
		if !strings.Contains(out, "\n              to "+target+"\n") || !strings.Contains(strings.Join(strings.Fields(out), " "), "Warning: "+warning+".") {
			t.Errorf("printed\n%s", out)
		}
	}
	entry := `"copy":{"path":` + quoted(t, target) + `}`
	warned := `"warnings":[{"code":"kept-beside","message":` + quoted(t, warning) + `}]`

	printed(run(func(out *strings.Builder) error {
		return printPlan(t.Context(), []string{"--save"}, longAgo, volume, out)
	}))
	has(t, run(func(out *strings.Builder) error {
		return printPlan(t.Context(), []string{"--json"}, longAgo, volume, out)
	}), `"schema":1`, entry, warned)
	path := list(t, base+"/data/plans")[0]
	printed(run(func(out *strings.Builder) error { return applyPlan(t.Context(), []string{path}, longAgo, volume, out) }))
	has(t, run(func(out *strings.Builder) error {
		return applyPlan(t.Context(), []string{path, "--json"}, longAgo, volume, out)
	}), `"outcome":"holds"`, entry, warned)

	file, err := plan.Read(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	run(func(out *strings.Builder) error {
		return applyPlan(t.Context(), []string{path, "--approve", file.Code}, longAgo, volume, out)
	})
	if _, err := os.Lstat(target + "/x"); err != nil {
		t.Error(err)
	}
	if left := tree(t, base+"/drive/Docs/old"); len(left) > 1 {
		t.Errorf("what had the name has %v", left)
	}
	note := "Left out, because the record of moves already has a verified copy there: 1 folder. Not copied again under keep-both: " + base + "/home/Documents/old."
	has(t, run(func(out *strings.Builder) error {
		return printPlan(t.Context(), []string{"--json"}, longAgo, volume, out)
	}), `"already_there":{"total_count":0,`, quoted(t, note)[1:]+`,"rows":[]}`)
	if out := run(func(out *strings.Builder) error { return printPlan(t.Context(), nil, longAgo, volume, out) }); !strings.Contains(strings.Join(strings.Fields(out), " "), " "+note) {
		t.Errorf("planned again\n%s", out)
	}
}
