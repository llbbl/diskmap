package config

import (
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/dustin/go-humanize"
)

// Rules are the thresholds that decide what a report lists.
type Rules struct {
	// StaleDays is how long a project must be idle before its build output is stale.
	StaleDays int64 `toml:"stale_days"`
	// NASAfterDays is how long user data must be untouched to be offered for archive storage.
	NASAfterDays int64 `toml:"nas_after_days"`
	// MinUnusedSize leaves out smaller folders of unused user data.
	MinUnusedSize Size `toml:"min_unused_size"`
}

func defaultRules() Rules { return Rules{StaleDays: 90, NASAfterDays: 365, MinUnusedSize: 1 << 30} }

func (r Rules) check() error {
	if r.StaleDays < 0 {
		return fmt.Errorf("stale_days is %d, but can't be negative", r.StaleDays)
	}
	if r.NASAfterDays < 0 {
		return fmt.Errorf("nas_after_days is %d, but can't be negative", r.NASAfterDays)
	}
	return nil
}

// Size is a number of bytes, written with a unit such as "500 MB" or "1 GiB".
type Size int64

// UnmarshalText parses a size. Only 0 can go without a unit.
func (s *Size) UnmarshalText(text []byte) error {
	in := strings.TrimSpace(string(text))
	// The library drops commas, which would turn "1,5 GiB" into 15 GiB.
	n, err := humanize.ParseBytes(in)
	if err != nil || strings.Contains(in, ",") || n > math.MaxInt64 {
		return fmt.Errorf("%q is not a size such as \"500 MB\" or \"1 GiB\"", in)
	}
	if n != 0 && strings.Trim(in, "0123456789.") == "" {
		return errors.New("the size " + in + " needs a unit, such as \"1 GiB\"")
	}
	*s = Size(n)
	return nil
}
