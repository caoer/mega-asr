package session

import (
	"slices"
	"strings"
	"testing"

	"github.com/caoer/mega-asr/internal/audio"
)

// A take no press at the Mac started that hears only the room for its first
// audio.SpeechWindow cancels itself: kept as cancelled, nothing delivered,
// its stop line a cancel WhyNoSpeech. Speech in the window (or starting just
// before its end), a take pressed at
// the Mac, or a main track gone dead (the backup's to hear) leaves it
// recording until its stream ends.
func TestUnpressedTakeWithoutSpeechCancels(t *testing.T) {
	window := int(audio.SpeechWindow.Seconds()) * audio.Rate
	withSpeech := noise(window + audio.Rate)
	copy(withSpeech[3*audio.Rate:], speech(audio.Rate, 400))
	lateSpeech := noise(window + audio.Rate) // a voice from 9.8 s, still sounding at the deadline
	copy(lateSpeech[window-audio.Rate/5:], speech(audio.Rate, 400))
	for _, c := range []struct {
		name    string
		samples []int16
		start   func(*Controller)
		cancel  bool
	}{
		{"keyboard, room only", noise(window + audio.Rate), func(c *Controller) { c.StartFrom("keyboard") }, true},
		{"iphone, room only", noise(window + audio.Rate), func(c *Controller) { c.StartFrom("iphone") }, true},
		{"iphone, a second of speech", withSpeech, func(c *Controller) { c.StartFrom("iphone") }, false},
		{"iphone, speech from 9.8 s", lateSpeech, func(c *Controller) { c.StartFrom("iphone") }, false},
		{"pressed at the Mac, room only", noise(window + audio.Rate), func(c *Controller) { c.Toggle() }, false},
		{"iphone, main track dead", make([]int16, window+audio.Rate), func(c *Controller) { c.StartFrom("iphone") }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// A take the rule leaves ends with its stream (cut); one it cancels
			// stops its source, which then has no error to report.
			r, base := rig2020(t, &fakeSource{blocks: blocksOf(c.samples), cut: !c.cancel}, "text")
			c.start(r.c)
			r.wait(t)
			e := stopLine(t, base)
			// A take the rule leaves is never cancelled, whatever the why.
			if got := e.Kind == "cancel"; got != c.cancel || c.cancel && e.Why != WhyNoSpeech {
				t.Fatalf("stop line kind %q why %q; cancelled %v, want %v for no speech", e.Kind, e.Why, got, c.cancel)
			}
			if !c.cancel {
				return
			}
			if st := state(base); st != "cancelled/" {
				t.Fatalf("state %s, want cancelled", st)
			}
			if got := r.del.got(); got != "" {
				t.Fatalf("delivered %q", got)
			}
			if !strings.Contains(r.ui.String(), "flash:"+MsgNoSpeech()) {
				t.Fatalf("ui %s, want the no-speech flash", r.ui)
			}
		})
	}
}

// blocksOf cuts s into 20 ms blocks, as a microphone delivers it.
func blocksOf(s []int16) [][]int16 { return slices.Collect(slices.Chunk(s, audio.Block)) }
