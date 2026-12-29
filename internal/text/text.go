// Package text prepares names and numbers for a terminal.
package text

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dustin/go-humanize"

	"github.com/llbbl/diskmap/internal/config"
	"github.com/llbbl/diskmap/internal/index"
)

// Caveat belongs below every estimate of what a removal would free.
const Caveat = "Clones, snapshots and later changes can make that less."

// Clean makes s safe to show on one line. Everything that isn't printable is escaped, such
// as control characters, invalid UTF-8 and characters that change the text direction.
func Clean(s string) string {
	var b strings.Builder
	for len(s) > 0 {
		r, n := utf8.DecodeRuneInString(s)
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\x%02x`, s[0])
		case strconv.IsPrint(r), unicode.Is(unicode.Zs, r):
			b.WriteRune(r)
		default:
			b.WriteString(strings.Trim(strconv.QuoteRune(r), "'"))
		}
		s = s[n:]
	}
	return b.String()
}

// Count puts a number before a noun.
func Count(n int64, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return humanize.Comma(n) + " " + noun
}

// Size shows a number of bytes with a unit.
func Size(n int64) string { return humanize.IBytes(uint64(max(0, n))) }

// Short replaces the home folder at the start of a path with "~", also where a scan of the
// macOS data volume has it.
func Short(home, path string) string {
	for _, dir := range []string{home, filepath.Join(index.DataVolume, home)} {
		if home != "/" && config.Within(dir, path) {
			return "~" + strings.TrimPrefix(path, strings.TrimSuffix(dir, "/"))
		}
	}
	return path
}

// Change is Size with a sign, for a difference between two sizes.
func Change(n int64) string {
	switch {
	case n > 0:
		return "+" + Size(n)
	case n < 0:
		return "-" + Size(-n)
	}
	return Size(0)
}
