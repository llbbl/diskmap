package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

const mirrors = "[destinations.nas]\nroot = \"/nas\"\n[destinations.nas.mirror]\n\"~/Downloads\" = \"/nas/Downloads\"\n"

func filed(t *testing.T, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := printFiles(t.Context(), args, nil, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func mixedHome() []string {
	return []string{
		gduFolder("Downloads", gduFile("holiday.mov", 10, 500), gduFile("notes.txt", 0, 1), gduFile("talk.mp4", 3, 200),
			gduFile("half.iso", 0.5, 500), gduFolder("old", gduFile("x", 4, 600))),
		gduFolder("Movies", gduFile(`odd\u001b[2J\u202e`+"\xff", 2, 400), gduFile("new", 0, 1)),
	}
}

func TestFiles_Prints(t *testing.T) {
	data := reportable(t, "/homes/me", mirrors, mixedHome()...)
	before := reported(t)
	if strings.Contains(before, "holiday") || !strings.Contains(before, "may be unused: 1 folder, 4.0 GiB\n") {
		t.Errorf("the report printed\n%s", before)
	}
	out := filed(t)
	for _, want := range []string{
		"\nLarge old files: 2 files, 12 GiB\n",
		"\n  Not modified for more than 90 days: 3 files, 15 GiB\n  Not modified for more than 180 days: 3 files, 15 GiB\n  Not modified for more than 365 days: 2 files, 12 GiB\n",
		"\n  Last used long ago: none. Last use unknown or not checked: 2 files, 12 GiB.\n",
		"\n  With an archive route: 1 file, 10 GiB. Without one: 1 file, 2.0 GiB. This only\n",
		"\n      10 GiB  500 days old  ~/Downloads/holiday.mov\n              Modified 2022-07-",
		"Archive route: nas.\n     2.0 GiB  400 days old  ~/Movies/odd\\x1b[2J\\u202e",
		"No archive route.\n",
		"are allocated: 1 file,\n  512 MiB\n",
		"as a whole: 1 folder,\n  4.0 GiB. If it leaves one out",
		"modification time only",
		"This report changed nothing.\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing", want)
		}
	}
	for line := range strings.Lines(out) {
		if n := utf8.RuneCountInString(line) - 1; n > 80 && !strings.HasPrefix(line, "Index ") {
			t.Errorf("%d columns: %q", n, line)
		}
	}
	if strings.ContainsAny(out, "\x1b\u202e") || !utf8.ValidString(out) {
		t.Errorf("printed %q", out)
	}
	if t.Failed() {
		t.Log("\n" + out)
	}
	if out := filed(t, "--days", "120", data+"/current.db"); !strings.Contains(out, "\nLarge old files: 3 files, 15 GiB\n") || !strings.Contains(out, "more than 120 days: 3 files") {
		t.Errorf("--days printed\n%s", out)
	}
	if after := reported(t); after != before {
		t.Errorf("the report changed to\n%s", after)
	}
}

func TestFiles_ShowsTheLargestFirst(t *testing.T) {
	entries := []string{gduFile("new", 0, 1)}
	for i := range 12 {
		entries = append(entries, gduFile("video-"+string(rune('a'+i)), float64(i+1), 500))
	}
	reportable(t, "/homes/me", "", entries...)
	if out := filed(t); strings.Count(out, "~/video-") != 10 || !strings.Contains(out, "\n  and 2 more, 3.0 GiB, not checked for a recent use\n") {
		t.Errorf("printed\n%s", out)
	}
	if out := filed(t, "--all"); strings.Count(out, "~/video-") != 12 || strings.Contains(out, " more, ") {
		t.Errorf("--all printed\n%s", out)
	}
}

func TestFiles_Refuses(t *testing.T) {
	reportable(t, "/homes/me", "", mixedHome()...)
	for _, days := range []string{"0", "-1", "36501", "99999999999999999999", "1.5", "ten", ""} {
		if err := printFiles(t.Context(), []string{"--days=" + days}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "whole number of days from 1 to 36500") {
			t.Errorf("--days=%s: %v", days, err)
		}
	}
	if err := printFiles(t.Context(), []string{"a", "b"}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), usageFiles) {
		t.Errorf("two indexes: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var out strings.Builder
	if err := printFiles(ctx, nil, nil, &out); err == nil || !strings.Contains(err.Error(), "report stopped") || out.Len() != 0 {
		t.Errorf("stopped: %v, printed %q", err, out.String())
	}
}

func TestFiles_Unclassified(t *testing.T) {
	file := setup(t, t.TempDir(), export)
	t.Setenv("HOME", "")
	if err := importGDU(t.Context(), []string{file}, io.Discard); err == nil {
		t.Fatal("the import classified without a home folder")
	}
	t.Setenv("HOME", t.TempDir())
	if err := printFiles(t.Context(), nil, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "not classified yet. To classify it, run: diskmap classify '") {
		t.Errorf("err = %v", err)
	}
}

func TestFiles_Protected(t *testing.T) {
	reportable(t, "/homes/me", "[protect]\npaths = [\"~/downloads/holiday.mov\"]\n"+mirrors, mixedHome()...)
	out := filed(t)
	for _, want := range []string{
		"\nLarge old files: 2 files, 12 GiB total, 10 GiB protected, 2.0 GiB eligible for\ncleanup\n",
		"\n  Not modified for more than 365 days: 2 files, 12 GiB\n",
		"\n      10 GiB  500 days old  protected  ~/Downloads/holiday.mov\n",
		"Spotlight. The config protects ~/downloads/holiday.mov.\n",
		"\n     2.0 GiB  400 days old  ~/Movies/",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("%q is missing", want)
		}
	}
	if strings.Contains(out, "Archive route: nas") {
		t.Error("has a route for a protected file")
	}
	if t.Failed() {
		t.Log("\n" + out)
	}
}
