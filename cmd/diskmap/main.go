// Command diskmap finds what uses disk space and moves it to slower storage.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/doctor"
	"github.com/llbbl/diskmap/internal/rusttargets"
)

const usage = `usage: diskmap rust-targets [--apply] [path...]
       diskmap doctor`

func main() {
	if len(os.Args) == 2 && os.Args[1] == "doctor" {
		os.Exit(doctor.Run(os.Stdout))
	}
	if len(os.Args) < 2 || os.Args[1] != "rust-targets" {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err := rustTargets(os.Args[2:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "diskmap:", err)
		os.Exit(1)
	}
}

func rustTargets(args []string) error {
	flags := flag.NewFlagSet("rust-targets", flag.ContinueOnError)
	flags.Usage = func() {
		fmt.Fprintln(os.Stderr, usage)
		flags.PrintDefaults()
	}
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
