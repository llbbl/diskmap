// Command diskmap finds what uses disk space and moves it to slower storage.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/gduimport"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/rusttargets"
)

const (
	usageDoctor      = "diskmap doctor"
	usageImport      = "diskmap import <gdu.json>"
	usageRustTargets = "diskmap rust-targets [--apply] [path...]"
)

func main() {
	commands := map[string]func([]string) error{
		"doctor":       checkSetup,
		"import":       func(args []string) error { return importGDU(args, os.Stdout) },
		"rust-targets": rustTargets,
	}
	var run func([]string) error
	if len(os.Args) > 1 {
		run = commands[os.Args[1]]
	}
	if run == nil {
		fmt.Fprintf(os.Stderr, "usage: %s\n       %s\n       %s\n", usageDoctor, usageImport, usageRustTargets)
		os.Exit(2)
	}
	if err := run(os.Args[2:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "diskmap:", err)
		os.Exit(1)
	}
}

func newFlags(name, usage string) *flag.FlagSet {
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage:", usage)
		flags.PrintDefaults()
	}
	return flags
}

func checkSetup(args []string) error {
	flags := newFlags("doctor", usageDoctor)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: " + usageDoctor)
	}
	// The findings already say what is wrong, so there is no error to print after them.
	if code := doctor.Run(os.Stdout); code != 0 {
		os.Exit(code)
	}
	return nil
}

func importGDU(args []string, out io.Writer) error {
	flags := newFlags("import", usageImport)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: " + usageImport)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	in, err := os.Open(flags.Arg(0))
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	start := time.Now()
	w, err := index.Create(cfg.DataDir)
	if err != nil {
		return err
	}
	scan, unreadable, err := gduimport.Read(in, w)
	if err != nil {
		return errors.Join(err, w.Abort())
	}
	res, err := w.Finish(scan)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Indexed %d files in %d folders, %.1f GiB allocated, in %s\n%s\n",
		res.Files, res.Dirs, float64(res.Allocated)/(1<<30), time.Since(start).Round(time.Millisecond), res.Path)
	if unreadable > 0 {
		_, _ = fmt.Fprintf(out, "gdu could not read %d folders, so their contents are missing.\n", unreadable)
	}
	return nil
}

func rustTargets(args []string) error {
	flags := newFlags("rust-targets", usageRustTargets)
	apply := flags.Bool("apply", false, "move the folders instead of only listing them")
	if err := flags.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return rusttargets.Run(cfg, flags.Args(), *apply, os.Stdout)
}
