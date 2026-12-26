package session

import (
	"time"

	"github.com/caoer/mega-asr/internal/audio"
)

const openingGapMax = time.Second

// openingGap reports how long a wired take's start was recorded on neither
// microphone, or 0 when it is within openingGapMax (1 s), when main was not
// digitally silent from its first sample (a quiet room is recorded and never
// held), or on Bluetooth (warm-up and noise-gate pauses are never held).
// mainSound and backupSound are the times from input Start to each track's
// first block above audio.DeadLevel (< 0 when a track never had sound).
func openingGap(wired, mainSilentFromStart bool, mainSound, backupSound time.Duration) time.Duration {
	if !wired || !mainSilentFromStart {
		return 0
	}
	first := time.Duration(-1)
	for _, t := range [2]time.Duration{mainSound, backupSound} {
		if t >= 0 && (first < 0 || t < first) {
			first = t
		}
	}
	if first <= openingGapMax {
		return 0
	}
	return first
}

// openTrack records whether a stream began with digital silence
// (<= audio.DeadLevel from block 0) and how long that silence lasted before
// the first live block. After the first live block, add is a no-op.
type openTrack struct {
	mon     audio.Monitor
	samples int
	silent  int  // leading full blocks <= audio.DeadLevel
	done    bool // true once a full block above audio.DeadLevel arrived
}

func (o *openTrack) add(s []int16) {
	if o.done {
		return
	}
	for pos := 0; pos < len(s) && !o.done; {
		n := min(audio.Block-o.samples%audio.Block, len(s)-pos)
		prev := o.samples / audio.Block
		o.mon.Add(s[pos : pos+n])
		o.samples += n
		if cur := o.samples / audio.Block; cur > prev {
			if o.mon.Silent() > 0 {
				o.silent = cur
			} else {
				o.done = true
			}
		}
		pos += n
	}
}

func (o *openTrack) silentFromStart() bool { return o.silent > 0 || !o.done }

func (o *openTrack) firstSound(first, recAt time.Time) time.Duration {
	if !o.done {
		return -1
	}
	return max(first.Sub(recAt), 0) + time.Duration(o.silent)*audio.BlockDuration
}
