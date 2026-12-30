// Package memstats measures the memory of this process.
package memstats

import (
	"runtime/metrics"
	"time"
)

// Held returns the memory that the Go runtime holds, which is what its soft limit counts. The program
// itself and the memory of SQLite come on top.
func Held() uint64 {
	held := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(held)
	return held[0].Value.Uint64() - held[1].Value.Uint64()
}

// Peak watches Held until the returned function is called, which must be once.
func Peak() func() uint64 {
	stop, result := make(chan struct{}), make(chan uint64)
	go func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		var peak uint64
		for stopped := false; ; {
			peak = max(peak, Held())
			if stopped {
				result <- peak
				return
			}
			select {
			case <-tick.C:
			case <-stop:
				stopped = true
			}
		}
	}()
	return func() uint64 {
		close(stop)
		return <-result
	}
}
