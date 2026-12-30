package main

import (
	"errors"
	"fmt"
	"io"
)

// version is set by scripts/package.sh with -ldflags -X, which needs a plain string variable.
var version = "dev"

func printVersion(args []string, out io.Writer) error {
	flags := newFlags("version", usageVersion)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: " + usageVersion)
	}
	_, err := fmt.Fprintln(out, version)
	return err
}
