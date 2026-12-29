package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/history"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/text"
)

// pinScan pins the scan in args, or unpins it.
func pinScan(args []string, pin bool, out io.Writer) error {
	name, usage := "pin", usagePin
	if !pin {
		name, usage = "unpin", usageUnpin
	}
	flags := newFlags(name, usage)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: " + usage)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// Without this check, a path on a drive that isn't connected would only be called missing.
	var path string
	var changed bool
	if err = index.CheckDataDir(cfg.DataDir); err == nil {
		path, err = findIndex(flags.Arg(0))
	}
	if err == nil {
		changed, err = history.SetPin(cfg.DataDir, path, pin)
	}
	if err != nil {
		if path = flags.Arg(0); filepath.Base(path) == path {
			path = filepath.Join(cfg.DataDir, path)
		}
		if history.Pruned(path) {
			err = fmt.Errorf("%s was pruned, only its summary is left", filepath.Base(path))
		}
		return errors.New(text.Clean(err.Error()))
	}
	scan := text.Clean(filepath.Base(path))
	switch {
	case pin && changed:
		_, err = fmt.Fprintf(out, "Pinned %s.\n", scan)
	case pin:
		_, err = fmt.Fprintf(out, "%s is already pinned.\n", scan)
	case changed:
		_, err = fmt.Fprintf(out, "Unpinned %s.\n", scan)
	default:
		_, err = fmt.Fprintf(out, "%s is not pinned.\n", scan)
	}
	return err
}
