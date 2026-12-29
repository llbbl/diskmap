package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/duplicates"
	"github.com/llbbl/diskmap/internal/text"
)

func printDuplicates(ctx context.Context, args []string, out io.Writer) error {
	flags := newFlags("duplicates", usageDuplicates)
	asJSON := jsonFlag(flags)
	least := config.Size(1 << 20)
	minSizeFlag(flags, &least, "leave out files smaller than this `size`, such as \"500 MB\" (default 1 MiB)")
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	var folders []string
	for _, arg := range flags.Args() {
		if arg == "" { // such as from an unset variable, which must not mean the current folder
			return usageError{errors.New("the name of a folder is empty")}
		}
		path, err := filepath.Abs(arg)
		if err != nil {
			return err
		}
		// The scan has real paths. One that is gone by now can still be in it.
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			path = resolved
		}
		folders = append(folders, path)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path, err := currentIndex(cfg.DataDir)
	if err != nil {
		return err
	}
	req := duplicates.Request{Index: path, Least: int64(least), Folders: folders}
	result, err := duplicates.Find(ctx, req)
	if ctx.Err() != nil {
		return fmt.Errorf("search stopped: %w", ctx.Err())
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return writeJSON(out, duplicatesJSON(req, result))
	}
	p := printer{home: home}
	p.duplicates(req, result)
	_, err = io.WriteString(out, p.String())
	return err
}

func minSizeFlag(flags *flag.FlagSet, least *config.Size, usage string) {
	flags.Func("min-size", usage, func(s string) error {
		if err := least.UnmarshalText([]byte(s)); err != nil {
			return err
		}
		if *least < 1 {
			return errors.New("must be at least 1 byte")
		}
		return nil
	})
}

func (p *printer) duplicates(req duplicates.Request, r *duplicates.Result) {
	p.WriteString("Index " + text.Clean(req.Index) + "\n")
	p.line(2, "Scanned %s", minute(r.Scan.FinishedAt))
	for _, folder := range req.Folders {
		p.WriteString("  Only below " + text.Clean(text.Short(p.home, folder)) + "\n")
	}
	p.line(0, "%s", duplicates.Note)
	found := "none"
	if r.Files > 0 {
		found = fmt.Sprintf("%s in %s, %s", text.Count(r.Files, "file"), text.Count(r.Sizes, "size"), text.Size(r.Bytes))
	}
	p.line(2, "Regular files of %s or more, hard links counted once: %s", text.Size(req.Least), found)
	p.line(2, "Empty files, not counted above: %s", humanize.Comma(r.Empty))
}
