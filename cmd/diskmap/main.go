// Command diskmap finds what uses disk space and moves it to slower storage.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/gduimport"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/rusttargets"
	"github.com/llbbl/diskmap/internal/tui"
	"github.com/llbbl/diskmap/internal/walk"
)

const (
	usageDoctor      = "diskmap doctor"
	usageImport      = "diskmap import <gdu.json>"
	usageRustTargets = "diskmap rust-targets [--apply] [path...]"
	usageScan        = "diskmap scan [folder...]"
	usageTUI         = "diskmap tui"
)

func main() {
	commands := map[string]func([]string) error{
		"doctor":       checkSetup,
		"import":       func(args []string) error { return importGDU(args, os.Stdout) },
		"rust-targets": rustTargets,
		"scan":         scan,
		"tui":          openViewer,
	}
	var run func([]string) error
	if len(os.Args) > 1 {
		run = commands[os.Args[1]]
	}
	if run == nil {
		fmt.Fprintf(os.Stderr, "usage: %s\n       %s\n       %s\n       %s\n       %s\n", usageDoctor, usageImport, usageRustTargets, usageScan, usageTUI)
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
	res, err := gduimport.Import(context.Background(), gduimport.Request{Path: flags.Arg(0), DataDir: cfg.DataDir}, nil)
	if err != nil {
		return err
	}
	printBuilt(out, res)
	if res.Warnings > 0 {
		_, _ = fmt.Fprintf(out, "gdu could not read %d folders, so their contents are missing.\n", res.Warnings)
	}
	return nil
}

func printBuilt(out io.Writer, res index.Built) {
	_, _ = fmt.Fprintf(out, "Indexed %d files in %d folders, %.1f GiB allocated, in %s\n%s\n",
		res.Files, res.Dirs, float64(res.Allocated)/(1<<30), res.Elapsed.Round(time.Millisecond), res.Path)
}

// scan stops safely on the first Ctrl-C. After that the default handling is back, so a second
// one ends the program at once.
func scan(args []string) error {
	signals := []os.Signal{syscall.SIGTERM}
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGHUP} {
		if !signal.Ignored(s) { // nohup ignores SIGHUP so that the scan outlives the terminal
			signals = append(signals, s)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()
	defer context.AfterFunc(ctx, func() {
		signal.Ignore(syscall.SIGHUP) // closing a terminal window sends this more than once
		stop()
		fmt.Fprintln(os.Stderr, "Stopping safely. Press Ctrl-C again to quit at once, which can leave an unfinished index behind.")
	})()
	return scanFolders(ctx, args, os.Stdout)
}

func scanFolders(ctx context.Context, args []string, out io.Writer) error {
	flags := newFlags("scan", usageScan)
	if err := flags.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	roots := flags.Args()
	if len(roots) == 0 {
		roots = cfg.Scan.Roots
	}
	if len(roots) == 0 {
		return errors.New("nothing to scan: set scan.roots in the config or name a folder. usage: " + usageScan)
	}
	res, err := walk.Scan(ctx, walk.Request{Roots: roots, Exclude: cfg.Scan.Exclude,
		OneFilesystem: cfg.Scan.OneFilesystem, DataDir: cfg.DataDir}, nil)
	if errors.Is(err, context.Canceled) {
		// Build joins a second error if it couldn't remove the unfinished index.
		if errs, ok := err.(interface{ Unwrap() []error }); ok && len(errs.Unwrap()) > 1 {
			return fmt.Errorf("scan stopped, but the unfinished index was not fully removed: %w", err)
		}
		return errors.New("scan stopped. The unfinished index was removed and earlier ones are unchanged")
	}
	if err != nil {
		return err
	}
	printBuilt(out, res)
	if res.Warnings > 0 {
		_, _ = fmt.Fprintf(out, "Could not read %d folders, so some or all of their contents are missing:\n", res.Warnings)
		for _, folder := range res.Unreadable {
			_, _ = fmt.Fprintln(out, " ", folder)
		}
		if more := res.Warnings - int64(len(res.Unreadable)); more > 0 {
			_, _ = fmt.Fprintf(out, "  and %d more\n", more)
		}
	}
	if ctx.Err() != nil {
		_, _ = fmt.Fprintln(out, "The request to stop came too late, so the scan completed.")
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

func openViewer(args []string) error {
	flags := newFlags("tui", usageTUI)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: " + usageTUI)
	}
	if !term.IsTerminal(os.Stdin.Fd()) || !term.IsTerminal(os.Stdout.Fd()) || os.Getenv("TERM") == "" || os.Getenv("TERM") == "dumb" {
		return errors.New("the viewer needs an interactive terminal. Without one, use \"" + usageDoctor + "\", \"" + usageScan + "\" or \"" + usageImport + "\"")
	}
	return tui.Run(os.Stdout)
}
