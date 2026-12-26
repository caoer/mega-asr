package session

import (
	"slices"
	"time"
)

// interval is a half-open stretch [from, to) relative to when the take's main
// input returned from Start (0 is that moment).
type interval struct {
	from, to time.Duration
}

const (
	openingGapMax = time.Second            // up to 1 s at the start is left out
	otherGapMin   = 500 * time.Millisecond // under 0.5 s elsewhere is left out
)

// unrecordedGaps returns the stretches of window that lie in neither main nor
// backup, leaving out up to 1 s at the start (every input takes a moment to
// open) and under 0.5 s elsewhere (the two tracks' ends differ by up to 0.44 s
// in 99 of 100 takes).
func unrecordedGaps(window interval, main, backup []interval) []interval {
	if window.to <= window.from {
		return nil
	}
	covered := make([]interval, 0, len(main)+len(backup))
	for _, list := range [2][]interval{main, backup} {
		for _, iv := range list {
			lo := max(iv.from, window.from)
			hi := min(iv.to, window.to)
			if lo < hi {
				covered = append(covered, interval{from: lo, to: hi})
			}
		}
	}
	slices.SortFunc(covered, func(a, b interval) int {
		if a.from != b.from {
			if a.from < b.from {
				return -1
			}
			return 1
		}
		if a.to < b.to {
			return -1
		}
		if a.to > b.to {
			return 1
		}
		return 0
	})
	var merged []interval
	for _, iv := range covered {
		if n := len(merged); n > 0 && iv.from <= merged[n-1].to {
			if iv.to > merged[n-1].to {
				merged[n-1].to = iv.to
			}
			continue
		}
		merged = append(merged, iv)
	}
	var gaps []interval
	add := func(from, to time.Duration) {
		dur := to - from
		if from == window.from {
			if dur > openingGapMax {
				gaps = append(gaps, interval{from: from, to: to})
			}
			return
		}
		if dur >= otherGapMin {
			gaps = append(gaps, interval{from: from, to: to})
		}
	}
	cur := window.from
	for _, iv := range merged {
		if iv.from > cur {
			add(cur, iv.from)
		}
		cur = iv.to
	}
	if cur < window.to {
		add(cur, window.to)
	}
	return gaps
}
