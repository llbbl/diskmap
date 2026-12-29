// Command diskmap finds what uses disk space and moves it to slower storage.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/charmbracelet/x/term"

	"github.com/llbbl/diskmap/internal/classify"
	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/gduimport"
	"github.com/llbbl/diskmap/internal/index"
	"github.com/llbbl/diskmap/internal/mount"
	"github.com/llbbl/diskmap/internal/report"
	"github.com/llbbl/diskmap/internal/rusttargets"
	"github.com/llbbl/diskmap/internal/text"
	"github.com/llbbl/diskmap/internal/tui"
	"github.com/llbbl/diskmap/internal/walk"
)

const (
	usageApply       = "diskmap apply <plan> [--json | --approve code | --remove code]"
	usageAudit       = "diskmap audit [--full] [--json] [move ID]"
	usageClassify    = "diskmap classify [index]"
	usageDiff        = "diskmap diff [--all] [--json] [old.db new.db]"
	usageDoctor      = "diskmap doctor [--json]"
	usageFiles       = "diskmap files [--days N] [--all] [--json] [index]"
	usageHistory     = "diskmap history [--json]"
	usageImport      = "diskmap import <gdu.json>"
	usageMoves       = "diskmap moves [--json]"
	usagePin         = "diskmap pin <scan>"
	usagePlan        = "diskmap plan [--all] [--save] [--json] [index]"
	usagePrune       = "diskmap prune [--json | --remove code]"
	usageReport      = "diskmap report [--all] [--json] [index]"
	usageRustTargets = "diskmap rust-targets [--apply] [path...]"
	usageScan        = "diskmap scan [folder...]"
	usageTUI         = "diskmap tui"
	usageUnpin       = "diskmap unpin <scan>"
)

func main() {
	commands := map[string]func([]string) error{
		"apply": func(args []string) error {
			return withJSONError(os.Stdout, "apply", args, stoppable(func(ctx context.Context) error {
				return applyPlan(ctx, args, report.Spotlight(), mount.Lookup, os.Stdout)
			}))
		},
		"audit": func(args []string) error {
			return withJSONError(os.Stdout, "audit", args, stoppable(func(ctx context.Context) error { return auditMoves(ctx, args, mount.Lookup, os.Stdout) }))
		},
		"classify": func(args []string) error {
			return stoppable(func(ctx context.Context) error { return classifyIndex(ctx, args, os.Stdout) })
		},
		"diff": func(args []string) error {
			return withJSONError(os.Stdout, "diff", args, stoppable(func(ctx context.Context) error { return printDiff(ctx, args, os.Stdout) }))
		},
		"doctor": func(args []string) error { return withJSONError(os.Stdout, "doctor", args, checkSetup(args)) },
		"files": func(args []string) error {
			return withJSONError(os.Stdout, "files", args, stoppable(func(ctx context.Context) error { return printFiles(ctx, args, report.Spotlight(), os.Stdout) }))
		},
		"history": func(args []string) error {
			return withJSONError(os.Stdout, "history", args, listHistory(args, os.Stdout))
		},
		"import": func(args []string) error {
			return stoppable(func(ctx context.Context) error { return importGDU(ctx, args, os.Stdout) })
		},
		"moves": func(args []string) error {
			return withJSONError(os.Stdout, "moves", args, listMoves(args, os.Stdout))
		},
		"pin": func(args []string) error { return pinScan(args, true, os.Stdout) },
		"plan": func(args []string) error {
			return withJSONError(os.Stdout, "plan", args, stoppable(func(ctx context.Context) error {
				return printPlan(ctx, args, report.Spotlight(), mount.Lookup, os.Stdout)
			}))
		},
		"prune": func(args []string) error {
			return withJSONError(os.Stdout, "prune", args, stoppable(func(ctx context.Context) error { return pruneHistory(ctx, args, os.Stdout) }))
		},
		"report": func(args []string) error {
			return withJSONError(os.Stdout, "report", args, stoppable(func(ctx context.Context) error { return printReport(ctx, args, report.Spotlight(), os.Stdout) }))
		},
		"rust-targets": rustTargets,
		"scan": func(args []string) error {
			return stoppable(func(ctx context.Context) error { return scanFolders(ctx, args, os.Stdout) })
		},
		"tui":   openViewer,
		"unpin": func(args []string) error { return pinScan(args, false, os.Stdout) },
	}
	var run func([]string) error
	if len(os.Args) > 1 {
		run = commands[os.Args[1]]
	}
	if run == nil {
		fmt.Fprintln(os.Stderr, "usage: "+strings.Join([]string{
			usageApply,
			usageAudit,
			usageClassify,
			usageDiff,
			usageDoctor,
			usageFiles,
			usageHistory,
			usageImport,
			usageMoves,
			usagePin,
			usagePlan,
			usagePrune,
			usageReport,
			usageRustTargets,
			usageScan,
			usageTUI,
			usageUnpin,
		}, "\n       "))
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
	asJSON := jsonFlag(flags)
	if err := flags.Parse(args); err != nil {
		return usageError{err}
	}
	if flags.NArg() != 0 {
		return usageError{errors.New("usage: " + usageDoctor)}
	}
	if *asJSON {
		result, code := doctorJSON(doctor.Check())
		if err := writeJSON(os.Stdout, result); err != nil {
			return err
		}
		if code != 0 {
			os.Exit(code)
		}
		return nil
	}
	// The findings already say what is wrong, so there is no error to print after them.
	if code := doctor.Run(os.Stdout); code != 0 {
		os.Exit(code)
	}
	return nil
}

func importGDU(ctx context.Context, args []string, out io.Writer) error {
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
	res, err := gduimport.Import(ctx, gduimport.Request{Path: flags.Arg(0), DataDir: cfg.DataDir}, nil)
	if err != nil {
		return buildError("import", err)
	}
	printBuilt(out, res)
	if res.Warnings > 0 {
		_, _ = fmt.Fprintf(out, "gdu could not read %d folders, so their contents are missing.\n", res.Warnings)
	}
	return classifyNew(ctx, "import", cfg, res.Result, out)
}

// buildError explains why a scan or import made no index.
func buildError(noun string, err error) error {
	if !errors.Is(err, context.Canceled) {
		return err
	}
	// Build joins a second error if it couldn't remove the unfinished index.
	if errs, ok := err.(interface{ Unwrap() []error }); ok && len(errs.Unwrap()) > 1 {
		return fmt.Errorf("%s stopped, but the unfinished index was not fully removed: %w", noun, err)
	}
	return errors.New(noun + " stopped. The unfinished index was removed and earlier ones are unchanged")
}

func printBuilt(out io.Writer, res index.Built) {
	_, _ = fmt.Fprintf(out, "Indexed %d files in %d folders, %.1f GiB allocated, in %s\n%s\n",
		res.Files, res.Dirs, float64(res.Allocated)/(1<<30), res.Elapsed.Round(time.Millisecond), res.Path)
}

// stoppable cancels run on the first Ctrl-C. After that the default handling is back, so a
// second one ends the program at once.
func stoppable(run func(context.Context) error) error {
	signals := []os.Signal{syscall.SIGTERM}
	for _, s := range []os.Signal{syscall.SIGINT, syscall.SIGHUP} {
		if !signal.Ignored(s) { // nohup ignores SIGHUP so that the program outlives the terminal
			signals = append(signals, s)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), signals...)
	defer stop()
	defer context.AfterFunc(ctx, func() {
		signal.Ignore(syscall.SIGHUP) // closing a terminal window sends this more than once
		stop()
		fmt.Fprintln(os.Stderr, "Stopping safely. Press Ctrl-C again to quit at once. That can leave an unfinished index, copy or removal behind.")
	})()
	return run(ctx)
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
	if err != nil {
		return buildError("scan", err)
	}
	printBuilt(out, res)
	if res.Protected > 0 {
		_, _ = fmt.Fprintf(out, "Skipped %s protected by macOS, which is normal. What is in them is not counted.\n", text.Count(res.Protected, "folder"))
	}
	if res.Warnings > 0 {
		_, _ = fmt.Fprintf(out, "Could not read %d folders, so some or all of their contents are missing:\n", res.Warnings)
		for _, folder := range res.Unreadable {
			_, _ = fmt.Fprintln(out, " ", folder)
		}
		if more := res.Warnings - int64(len(res.Unreadable)); more > 0 {
			_, _ = fmt.Fprintf(out, "  and %d more\n", more)
		}
	}
	return classifyNew(ctx, "scan", cfg, res.Result, out)
}

func classifyIndex(ctx context.Context, args []string, out io.Writer) error {
	flags := newFlags("classify", usageClassify)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 1 {
		return errors.New("usage: " + usageClassify)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	path, err := resolveIndex(cfg, flags.Args())
	if err != nil {
		return err
	}
	if err := runClassify(ctx, cfg, path, nil, out); err != nil && ctx.Err() != nil {
		// SQLite can report a stopped transaction as one that was already rolled back.
		return fmt.Errorf("classification stopped, and the index is unchanged: %w", err)
	} else if err != nil {
		return fmt.Errorf("not classified, and nothing was changed: %w", err)
	}
	_, _ = fmt.Fprintln(out, path)
	return nil
}

// resolveIndex returns the index in args, or else the current one. Links are resolved only
// here, so a scan that ends meanwhile doesn't change which index a command works on.
func resolveIndex(cfg *config.Config, args []string) (string, error) {
	if len(args) == 1 {
		return filepath.EvalSymlinks(args[0])
	}
	return currentIndex(cfg.DataDir)
}

func currentIndex(dataDir string) (string, error) {
	snapshots, err := index.Snapshots(dataDir)
	if err != nil {
		return "", err
	}
	for _, s := range snapshots {
		if s.Current {
			return s.Path, nil
		}
	}
	return "", errors.New("there is no current index. Make one with \"" + usageScan + "\"")
}

// classifyNew classifies an index that was just published, which stays usable if this fails.
func classifyNew(ctx context.Context, noun string, cfg *config.Config, res index.Result, out io.Writer) error {
	defer warnOverBudget(cfg, out) // last, because a classification makes the index larger
	if ctx.Err() != nil {
		_, _ = fmt.Fprintln(out, "The request to stop came too late, so the "+noun+" completed.")
	}
	err := runClassify(ctx, cfg, res.Path, res.File, out)
	if err == nil {
		return nil
	}
	if replaced := index.CheckFile(res.Path, res.File); replaced != nil {
		err = replaced // whatever failed, trying again would change another index
	}
	if errors.Is(err, index.ErrReplaced) {
		return fmt.Errorf("the %s finished, but was not classified: %w", noun, err)
	}
	if ctx.Err() != nil {
		err = fmt.Errorf("stopped: %w", err)
	}
	return fmt.Errorf("the new index is available, but its classification is pending: %w\nTo try again, run: %s", err, classify.Command(res.Path))
}

// runClassify classifies the index at path, but only if it is file, unless that is nil.
func runClassify(ctx context.Context, cfg *config.Config, path string, file fs.FileInfo, out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	res, err := classify.Run(ctx, classify.Request{Path: path, File: file, Home: home, Rules: cfg.Rules, Now: time.Now()}, nil)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, res)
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
		return errors.New("the viewer needs an interactive terminal. Without one, use \"diskmap doctor\", \"" + usageScan + "\" or \"" + usageImport + "\"")
	}
	return tui.Run(os.Stdout)
}
