package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"
)

var (
	docFence   = regexp.MustCompile("(?ms)^```.*?^```")
	docLink    = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	docHeading = regexp.MustCompile(`(?m)^#{1,6} +(.+)$`)
)

// anchors are the ones GitHub makes for the headings. Repeated headings get no number here.
func anchors(text string) map[string]bool {
	found := map[string]bool{}
	for _, h := range docHeading.FindAllStringSubmatch(text, -1) {
		found[strings.Map(func(r rune) rune {
			switch {
			case r == ' ':
				return '-'
			case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r):
				return unicode.ToLower(r)
			}
			return -1
		}, h[1])] = true
	}
	return found
}

func TestDocs_LinksLeadSomewhere(t *testing.T) {
	files, err := filepath.Glob("../../docs/*.md")
	if err != nil || len(files) == 0 {
		t.Fatal("no docs", err)
	}
	read := func(path string) (string, error) {
		all, err := os.ReadFile(path)
		return docFence.ReplaceAllString(string(all), ""), err
	}
	for _, file := range append(files, "../../README.md") {
		text, err := read(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, link := range docLink.FindAllStringSubmatch(text, -1) {
			if strings.Contains(link[1], "://") {
				continue
			}
			path, anchor, _ := strings.Cut(link[1], "#")
			target := file
			if path != "" {
				target = filepath.Join(filepath.Dir(file), path)
			}
			if _, err := os.Stat(target); err != nil {
				t.Errorf("%s: %s leads to no file", file, link[1])
				continue
			}
			if anchor == "" {
				continue
			}
			if to, err := read(target); err != nil || !anchors(to)[anchor] {
				t.Errorf("%s: %s leads to no heading", file, link[1])
			}
		}
	}
}
