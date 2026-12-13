package main

import "time"

var clockEpoch = time.Now()

func fallbackNS() int64 { return int64(time.Since(clockEpoch)) }

// clockResolutionNS measures the smallest step nowNS shows, so a report states
// how fine its per-query timings can be.
func clockResolutionNS() int64 {
	best := int64(1 << 62)
	for i := 0; i < 2000; i++ {
		a := nowNS()
		b := nowNS()
		for b == a {
			b = nowNS()
		}
		best = min(best, b-a)
	}
	return best
}
