package main

import (
	"os"
	"strings"
	"testing"
)

func TestOpenViewer_WithoutTerminalNamesTheCLI(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	stdin := os.Stdin
	os.Stdin = null
	defer func() { os.Stdin = stdin }()
	if err := openViewer(nil); err == nil || !strings.Contains(err.Error(), usageImport) {
		t.Errorf("err = %v", err)
	}
}
