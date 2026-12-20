package audio

import (
	"math"
	"slices"
	"time"
)

// VoiceMargin and VoiceRun judge a voice over a noise floor: VoiceRun 20 ms
// blocks in a row, each VoiceMargin dB or more above the floor. Room noise
// holds no such run, and a click or a key press is shorter than one.
const (
	VoiceMargin = 8
	VoiceRun    = 5
)

// Floor is s's noise floor: the 10th-percentile level of its live 20 ms
// blocks, those above DeadLevel, in dBFS; DeadLevel when it has none. Digital
// silence (a device opening with zeros) is no part of the room, so the floor
// never falls below DeadLevel.
func Floor(s []int16) float64 { return floorOf(blockLevels(s)) }

// Voiced reports whether s holds a voice over floor (see VoiceRun).
func Voiced(s []int16, floor float64) bool { return voicedOver(blockLevels(s), floor) }

// SpeechWindow is how soon a take started without a press must hear a voice:
// one that has held none by then is cancelled. Room noise is no voice
// (Voiced), though it passes Hearing.
const SpeechWindow = 10 * time.Second

// SpeechTail and SpeechGrace keep a voice that starts just before the
// SpeechWindow ends from being cut off: while a block VoiceMargin over the
// window's floor lies within the last SpeechTail, the judgment waits, up to
// SpeechGrace past the window.
const (
	SpeechTail  = 500 * time.Millisecond
	SpeechGrace = 2 * time.Second
)

// Opening judges a stream's first SpeechWindow: whether it holds a voice
// over that span's own floor (Floor, Voiced), waiting out one that is still
// sounding at its end (SpeechTail). For one goroutine.
type Opening struct {
	m      meter
	levels []float64
	floor  float64 // the window's floor, once the window is fed
	done   bool
}

const (
	windowBlocks = int(SpeechWindow / BlockDuration)
	tailBlocks   = int(SpeechTail / BlockDuration)
	graceBlocks  = int(SpeechGrace / BlockDuration)
)

// Add feeds samples; those past the judgment are not kept.
func (o *Opening) Add(s []int16) {
	if o.done {
		return
	}
	o.m.add(s, func(level float64, _ bool) {
		if o.done {
			return
		}
		o.levels = append(o.levels, level)
		n := len(o.levels)
		if n == windowBlocks {
			o.floor = floorOf(o.levels)
		}
		if n >= windowBlocks {
			o.done = n >= windowBlocks+graceBlocks || o.Voiced() || !o.sounding()
		}
	})
}

// Done reports whether the judgment is in: the whole window has been fed,
// and past it no voice is still sounding (SpeechTail) or SpeechGrace is over.
func (o *Opening) Done() bool { return o.done }

// SpeechBlocks is how many 20 ms blocks, VoiceMargin over the floor, an
// Opening's voice holds in all, beside Voiced's run: a cough or a knock is
// one burst of 100–240 ms, a spoken word more.
const SpeechBlocks = 15

// Voiced reports whether what has been fed holds a voice over its floor
// (the window's, once it is fed): a VoiceRun and SpeechBlocks in all.
func (o *Opening) Voiced() bool {
	floor := o.floorNow()
	n := 0
	for _, l := range o.levels {
		if l >= floor+VoiceMargin {
			n++
		}
	}
	return n >= SpeechBlocks && voicedOver(o.levels, floor)
}

// sounding reports whether a block of the last SpeechTail is VoiceMargin
// over the floor.
func (o *Opening) sounding() bool {
	floor := o.floorNow()
	return slices.ContainsFunc(o.levels[max(len(o.levels)-tailBlocks, 0):], func(l float64) bool { return l >= floor+VoiceMargin })
}

func (o *Opening) floorNow() float64 {
	if len(o.levels) >= windowBlocks {
		return o.floor
	}
	return floorOf(o.levels)
}

// floorOf is Floor over block levels.
func floorOf(levels []float64) float64 {
	var l []float64
	for _, x := range levels {
		if x > DeadLevel {
			l = append(l, x)
		}
	}
	if len(l) == 0 {
		return DeadLevel
	}
	slices.Sort(l)
	return l[int(0.10*float64(len(l)-1))]
}

// voicedOver is Voiced over block levels.
func voicedOver(levels []float64, floor float64) bool {
	run := 0
	for _, l := range levels {
		if l < floor+VoiceMargin {
			run = 0
			continue
		}
		if run++; run >= VoiceRun {
			return true
		}
	}
	return false
}

// Dead reports whether s is digital silence throughout: no 20 ms block of
// it, a partial last one included, is above DeadLevel.
func Dead(s []int16) bool {
	for i := 0; i < len(s); i += Block {
		b := s[i:min(i+Block, len(s))]
		var acc float64
		for _, v := range b {
			f := float64(v) / 32768
			acc += f * f
		}
		if DBFS(math.Sqrt(acc/float64(len(b)))) > DeadLevel {
			return false
		}
	}
	return true
}

// blockLevels is the RMS of each whole 20 ms block of s, in dBFS.
func blockLevels(s []int16) []float64 {
	var out []float64
	for i := 0; i+Block <= len(s); i += Block {
		var acc float64
		for _, v := range s[i : i+Block] {
			f := float64(v) / 32768
			acc += f * f
		}
		out = append(out, DBFS(math.Sqrt(acc/Block)))
	}
	return out
}
