package audio

import (
	"math"
	"slices"
	"testing"
)

// level is n 20 ms blocks of a square wave whose RMS is db dBFS; zeros
// below the 16-bit range.
func level(db float64, n int) []int16 {
	a := int16(math.Round(32768 * math.Pow(10, db/20)))
	s := make([]int16, n*Block)
	for i := range s {
		s[i] = a * int16(1-2*(i%2))
	}
	return s
}

// The floor is the room's level: blocks of digital silence (a device that
// opens with zeros) are no part of the room, and a few quieter moments do
// not set it.
func TestFloor(t *testing.T) {
	for _, c := range []struct {
		name string
		s    []int16
		want float64
	}{
		{"a fifth of the blocks zeros", slices.Concat(level(-120, 100), level(-65, 400)), -65},
		{"a twentieth of the blocks quieter", slices.Concat(level(-65, 190), level(-76, 10)), -65},
		{"digital silence throughout", level(-120, 100), DeadLevel},
		{"shorter than a block", make([]int16, Block-1), DeadLevel},
	} {
		if got := Floor(c.s); math.Abs(got-c.want) > 0.5 {
			t.Errorf("%s: floor %.1f dBFS, want %.1f", c.name, got, c.want)
		}
	}
}

// A voice is 100 ms in a row of blocks VoiceMargin dB over the floor; a
// click or a key press, one loud block, is none however often it comes.
func TestVoiced(t *testing.T) {
	const room = -65
	var clicks []int16
	for range 20 {
		clicks = slices.Concat(clicks, level(-30, 1), level(room, 4))
	}
	for _, c := range []struct {
		name string
		s    []int16
		want bool
	}{
		{"clicks", clicks, false},
		{"a 100 ms syllable", slices.Concat(level(room, 20), level(-40, 5), level(room, 20)), true},
		{"80 ms", slices.Concat(level(room, 20), level(-40, 4), level(room, 20)), false},
		{"room noise", level(room, 50), false},
	} {
		if got := Voiced(c.s, Floor(c.s)); got != c.want {
			t.Errorf("%s: voiced %v, want %v", c.name, got, c.want)
		}
	}
}

// An Opening's voice is a run and SpeechBlocks in all over the window's
// floor: a cough (one 240 ms burst, as in the room of take
// 20261220-070849) is none, nor is the room or digital silence; two
// syllables are. It is done once SpeechWindow is fed, and keeps no more —
// unless a voice is sounding at its end (SpeechTail): speech from 9.8 s is
// heard out, a cough there is waited out and judged none, and chatter that
// never ends is judged once SpeechGrace is over.
func TestOpening(t *testing.T) {
	const room = -55
	window := int(SpeechWindow / BlockDuration)
	tail, grace := int(SpeechTail/BlockDuration), int(SpeechGrace/BlockDuration)
	var chatter []int16
	for range (window + grace) / 10 {
		chatter = slices.Concat(chatter, level(-40, 1), level(room, 9))
	}
	for _, c := range []struct {
		name string
		s    []int16
		want bool
	}{
		{"room", level(room, window), false},
		{"a cough", slices.Concat(level(room, 300), level(-40, 12), level(room, window-312)), false},
		{"two syllables", slices.Concat(level(room, 300), level(-40, 8), level(room, 5), level(-40, 8), level(room, window-321)), true},
		{"digital silence", level(-120, window), false},
		{"a voice past the window", slices.Concat(level(room, window), level(-40, 50)), false},
		{"speech from 9.8 s", slices.Concat(level(room, window-10), level(-40, 20)), true},
		{"speech from 9.98 s", slices.Concat(level(room, window-1), level(-40, 20)), true},
		{"a cough at the deadline", slices.Concat(level(room, window-6), level(-40, 12), level(room, tail)), false},
		{"chatter past the grace", chatter, false},
	} {
		var o Opening
		o.Add(c.s)
		if !o.Done() {
			t.Errorf("%s: not done after %v", c.name, SpeechWindow)
		}
		if got := o.Voiced(); got != c.want {
			t.Errorf("%s: voiced %v, want %v", c.name, got, c.want)
		}
	}
	var o Opening
	o.Add(level(room, window-1))
	if o.Done() {
		t.Error("done a block short of the window")
	}
	o = Opening{}
	o.Add(slices.Concat(level(room, window-6), level(-40, 12), level(room, tail-1)))
	if o.Done() {
		t.Error("done while a cough at the deadline is within SpeechTail")
	}
}
