package main

import (
	"fmt"
	"io"
	"os"
	"runtime"

	"golang.org/x/sys/unix"

	"github.com/llbbl/diskmap/internal/memstats"
)

// printMemory does nothing unless the environment asks for the line about memory.
var printMemory = func() {}

// exit is os.Exit for a running command.
func exit(code int) {
	printMemory()
	os.Exit(code)
}

// watchMemory starts measuring, and returns what prints the result.
func watchMemory(out io.Writer) func() {
	peak := memstats.Peak()
	return func() {
		var used unix.Rusage
		if err := unix.Getrusage(unix.RUSAGE_SELF, &used); err != nil {
			_, _ = fmt.Fprintln(out, "memstats:", err)
			return
		}
		resident := used.Maxrss
		if runtime.GOOS != "darwin" {
			resident *= 1024 // only macOS counts in bytes
		}
		_, _ = fmt.Fprintf(out, "memstats: go_peak_bytes=%d rss_peak_bytes=%d\n", peak(), resident)
	}
}
