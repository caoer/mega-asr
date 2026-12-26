package session

import (
	"slices"
	"testing"
	"time"

	"github.com/caoer/mega-asr/internal/audio"
)

func TestOpeningGap(t *testing.T) {
	sec := time.Second
	ms := time.Millisecond
	for _, c := range []struct {
		name      string
		wired     bool
		mainSil   bool
		mainSound time.Duration
		bkSound   time.Duration
		want      time.Duration
	}{
		{"quiet room start never held", true, false, 0, -1, 0},
		{"quiet room start with late main never held", true, false, 3 * sec, -1, 0},
		{"wired opening silence up to 1 s left out", true, true, sec, -1, 0},
		{"wired opening silence over 1 s held", true, true, 1500 * ms, -1, 1500 * ms},
		{"dead main, backup within 1 s left out", true, true, -1, 450 * ms, 0},
		{"dead main, backup over 1 s held", true, true, -1, 3700 * ms, 3700 * ms},
		{"main silent 2 s, backup live at 0.45 s left out", true, true, 2 * sec, 450 * ms, 0},
		{"main silent 1.5 s, backup live at 2 s picks earlier", true, true, 1500 * ms, 2 * sec, 1500 * ms},
		{"neither track heard returns 0", true, true, -1, -1, 0},
		{"bluetooth never held", false, true, 3 * sec, -1, 0},
		{"bluetooth dead main + late backup never held", false, true, -1, 3 * sec, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := openingGap(c.wired, c.mainSil, c.mainSound, c.bkSound); got != c.want {
				t.Fatalf("openingGap(%v, %v, %v, %v) = %v, want %v", c.wired, c.mainSil, c.mainSound, c.bkSound, got, c.want)
			}
		})
	}
}

func TestOpenTrack(t *testing.T) {
	sec := audio.Rate
	t0 := time.Now()
	t.Run("room noise from block 0 is not silent from start", func(t *testing.T) {
		var o openTrack
		o.add(noise(sec))
		if o.silentFromStart() || o.firstSound(t0, t0) != 0 {
			t.Fatalf("silentFromStart=%v firstSound=%v", o.silentFromStart(), o.firstSound(t0, t0))
		}
	})
	t.Run("1.5 s zeros then live in 10 ms blocks", func(t *testing.T) {
		var o openTrack
		s := slices.Concat(make([]int16, sec*3/2), noise(sec))
		for i := 0; i < len(s); i += audio.Block / 2 {
			o.add(s[i:min(i+audio.Block/2, len(s))])
		}
		if !o.silentFromStart() || o.firstSound(t0, t0) != 1500*time.Millisecond {
			t.Fatalf("silentFromStart=%v firstSound=%v", o.silentFromStart(), o.firstSound(t0, t0))
		}
	})
	t.Run("1.5 s ±1 LSB digital silence then live", func(t *testing.T) {
		var o openTrack
		o.add(slices.Concat(digitalSilence(sec*3/2), tone(sec, 500)))
		if !o.silentFromStart() || o.firstSound(t0, t0) != 1500*time.Millisecond {
			t.Fatalf("silentFromStart=%v firstSound=%v", o.silentFromStart(), o.firstSound(t0, t0))
		}
	})
	t.Run("sub-block zeros (<320 samples) is silent from start", func(t *testing.T) {
		var o openTrack
		o.add(make([]int16, audio.Block/2))
		if !o.silentFromStart() || o.firstSound(t0, t0) >= 0 {
			t.Fatalf("silentFromStart=%v firstSound=%v", o.silentFromStart(), o.firstSound(t0, t0))
		}
	})
	t.Run("all zeros never has sound", func(t *testing.T) {
		var o openTrack
		o.add(make([]int16, 2*sec))
		if !o.silentFromStart() || o.firstSound(t0, t0) >= 0 {
			t.Fatalf("silentFromStart=%v firstSound=%v", o.silentFromStart(), o.firstSound(t0, t0))
		}
	})
}
