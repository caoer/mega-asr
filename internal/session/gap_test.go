package session

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caoer/mega-asr/internal/audio"
)

var (
	gapMain = audio.TakeInput{Source: "local", Name: "Rx", UID: "rx", Transport: "usb"}
	gapBack = audio.TakeInput{Source: "local", Name: "Studio", UID: "sd", Transport: "usb"}
)

// gapTake records main beside bk (nil: a backup that will not open) and ends
// it with Enter.
func gapTake(t *testing.T, in audio.TakeInput, main, bk []int16, lost ...audio.Span) (r *rig, base string) {
	r, base = backupRig(t, &fakeSource{}, func() audio.Source {
		if bk == nil {
			return &fakeSource{startErr: errors.New("no wired input beside the main one for a backup")}
		}
		return describedSource{&fakeSource{blocks: [][]int16{bk}}, gapBack}
	})
	r.c.NewSource = func() audio.Source {
		return struct {
			audio.Source
			audio.Described
			leaks
		}{&fakeSource{blocks: [][]int16{main}}, describedSource{in: in}, leaks{audio.Lost{Spans: lost}}}
	}
	r.c.Toggle()
	if bk != nil {
		r.backupRecording(t)
	}
	r.c.Enter()
	r.wait(t)
	return r, base
}

// leaks is what a source says it left out (audio.Mic.Lost).
type leaks struct{ lost audio.Lost }

func (l leaks) Lost() audio.Lost { return l.lost }

func wantSent(t *testing.T, r *rig, base, text string) {
	t.Helper()
	if got := strings.Replace(r.del.got(), "main main", "main", 1); got != "telegram|"+text+";telegram|⏎" || state(base) != "sent/" {
		t.Fatalf("delivered %q, state %s, ui %s; want %q sent", got, state(base), r.ui, text)
	}
	if ui := r.ui.String(); strings.Contains(ui, "未发送") {
		t.Fatalf("a whole take is said to lack something: %s", ui)
	}
}

func wantHeld(t *testing.T, r *rig, base, text, alert string) {
	t.Helper()
	if got := r.del.got(); got != "telegram|"+text || state(base) != "undelivered/incomplete" {
		t.Fatalf("delivered %q, state %s, ui %s; want %q pasted and its Enter held", got, state(base), r.ui, text)
	}
	if ui := r.ui.String(); !strings.Contains(ui, "alert:"+alert) || !strings.Contains(ui, "已粘贴未发送") {
		t.Fatalf("ui %s; want alert %q", ui, alert)
	}
}

// A main track that drops out for less than the no-signal notice takes has
// its words from the backup, and the take goes out whole.
func TestShortDropoutsAreFilled(t *testing.T) {
	sec := audio.Rate
	zeros := func(n int) []int16 { return make([]int16, n) }
	flapMain, flapBack := speech(3*sec, 500), noise(3*sec)
	for range 10 {
		flapMain = slices.Concat(flapMain, zeros(sec*3/2), noise(audio.Block))
		flapBack = slices.Concat(flapBack, speech(sec*3/2+audio.Block, 1500))
	}
	hole := slices.Concat(tone(2*sec, 500), zeros(sec*3/10), tone(2*sec, 500))
	for _, c := range []struct {
		name     string
		in       audio.TakeInput
		main, bk []int16
		lost     []audio.Span
		text     string
	}{
		{"zeros for the last 1.8 s before Enter", gapMain,
			slices.Concat(speech(3*sec, 500), zeros(sec*9/5)), slices.Concat(noise(3*sec), speech(sec*9/5, 1500)), nil, "main backup"},
		{"zeros for 1 s in the middle", gapMain,
			slices.Concat(speech(3*sec, 500), zeros(sec), speech(sec, 500)), slices.Concat(noise(3*sec), speech(sec, 1500), noise(sec)), nil, "main backup main"},
		{"flapping: 1.5 s of zeros and one live block, ten times", gapMain, flapMain, flapBack, nil, "main backup"},
		{"0.3 s a Bluetooth input says it left out", audio.TakeInput{Source: "local", Name: "Pods", UID: "p", Transport: "blue"},
			hole, speech(len(hole), 1500), []audio.Span{{From: 2 * sec, To: 2*sec + sec*3/10}}, "main backup main"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := gapTake(t, c.in, c.main, c.bk, c.lost...)
			wantSent(t, r, base, c.text)
		})
	}
}

// A stretch on neither track is a gap: the text is pasted, its Enter is not
// pressed, and the alert says how much is missing and where.
func TestGapHoldsTheEnter(t *testing.T) {
	sec := audio.Rate
	zeros := func(n int) []int16 { return make([]int16, n) }
	for _, c := range []struct {
		name        string
		main, bk    []int16
		text, alert string
	}{
		{"the backup goes silent midway", zeros(6 * sec), slices.Concat(speech(2*sec, 2000), zeros(4*sec)), "backup", "录音缺 "},
		{"the backup stops short without an error", zeros(5 * sec), speech(3*sec, 2000), "backup", "录音缺 2.0 秒（0:03 处）"},
		{"the backup ended before the dropout", slices.Concat(speech(3*sec, 500), zeros(3*sec)), speech(2*sec, 2000), "main", "录音缺 3."},
		{"no backup, 1.5 s dropout", slices.Concat(tone(3*sec, 500), zeros(sec*3/2), tone(sec, 500)), nil, "main", "录音缺 1.5 秒（0:03 处）"},
		{"no backup, 2 s before the input delivers", slices.Concat(zeros(2*sec), noise(sec/2), tone(sec, 500)), nil, "main", "录音开头缺 2.0 秒"},
		{"no backup, a voice under way as the input delivers", slices.Concat(zeros(sec/2), tone(sec, 500), noise(sec)), nil, "main", "录音开头缺 0.5 秒"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := gapTake(t, gapMain, c.main, c.bk)
			wantHeld(t, r, base, c.text, c.alert)
		})
	}
}

// What only looks like a gap leaves the take as it always was: a stretch the
// backup recorded and heard nothing in, a quiet room under audio.DeadLevel, a
// Bluetooth headset's noise gate, an input that takes a moment to open before
// he speaks, the zeros of a stopped input's tail.
func TestNoGapGoesOutAsBefore(t *testing.T) {
	sec := audio.Rate
	zeros := func(n int) []int16 { return make([]int16, n) }
	headset := audio.TakeInput{Source: "local", Name: "Headset", UID: "headset", Transport: "blue"}
	for _, c := range []struct {
		name     string
		in       audio.TakeInput
		main, bk []int16
		text     string
	}{
		{"the backup heard nothing there", gapMain, slices.Concat(speech(3*sec, 500), zeros(sec)), noise(4 * sec), "main"},
		{"a quiet room", gapMain, slices.Concat(tone(sec, 500), digitalSilence(sec*3/2), tone(sec, 500)), nil, "main"},
		{"a headset's noise gate", headset, slices.Concat(tone(sec, 500), zeros(sec), tone(sec, 500)), nil, "main"},
		{"the input opens before he speaks", gapMain, slices.Concat(zeros(sec/2), noise(sec/2), tone(sec, 500)), nil, "main"},
		{"a headset's noise gate between short first words", headset, slices.Concat(noise(sec*2/5), zeros(sec/2), tone(sec/5, 500), zeros(sec/2), tone(sec, 500)), nil, "main"},
		{"a cold headset's blip, then its warm-up", headset, slices.Concat(noise(sec/20), zeros(2*sec), noise(sec/2), tone(sec, 500)), nil, "main"},
		{"a cold headset's warm-up", headset, slices.Concat(zeros(3*sec), noise(sec/2), tone(sec, 500)), nil, "main"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := gapTake(t, c.in, c.main, c.bk)
			wantSent(t, r, base, c.text)
		})
	}
}

// A backup that opens after the dead main track leaves the take's opening on
// neither: he had not begun when it set in quiet and soon; he had when his
// voice was already sounding, or when it came late.
func TestBackupOpensLate(t *testing.T) {
	sec := audio.Rate
	for _, c := range []struct {
		name string
		late time.Duration
		bk   []int16
		held bool
	}{
		{"0.45 s, quiet", 450 * time.Millisecond, slices.Concat(noise(sec/5), speech(3*sec, 2000)), false},
		{"0.45 s, his voice under way", 450 * time.Millisecond, slices.Concat(tone(sec/2, 2000), noise(3*sec)), true},
		{"1.3 s", 1300 * time.Millisecond, slices.Concat(noise(sec/5), speech(3*sec, 2000)), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			main, bk := newLive(), newLive()
			r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, gapBack} })
			r.c.NewSource = func() audio.Source { return describedSource{main, gapMain} }
			r.c.Toggle()
			main.ch <- make([]int16, 3*sec)
			time.Sleep(c.late)
			bk.ch <- c.bk
			r.c.Enter()
			r.wait(t)
			if c.held {
				wantHeld(t, r, base, "backup", "录音开头缺 ")
			} else {
				wantSent(t, r, base, "backup")
			}
		})
	}
}

// A take that stopped by itself, its input gone, ends where nobody recorded
// on: an Enter pressed after that is held, though the backup has the tail.
func TestEnterAfterTheInputWentIsHeld(t *testing.T) {
	main := errLiveSource{live: newLive(), err: errors.New("Rx: device stopped delivering audio")}
	bk := newLive()
	r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, gapBack} })
	r.c.NewSource = func() audio.Source { return describedSource{main, gapMain} }
	r.asr.block = make(chan struct{})
	r.c.Toggle()
	bk.ch <- speech(audio.Rate*4, 2000)
	main.ch <- tone(audio.Rate*2, 500)
	r.backupRecording(t)
	time.Sleep(20 * time.Millisecond)
	main.Stop()
	for d := time.Now().Add(2 * time.Second); r.c.State() != Transcribing && time.Now().Before(d); {
		time.Sleep(time.Millisecond)
	}
	if !r.c.Enter() {
		t.Fatal("Enter not taken while transcribing")
	}
	close(r.asr.block)
	r.wait(t)
	wantHeld(t, r, base, "main backup", MsgStreamEndBackup("Rx", "Studio", false))
}

// hung is a backup that opens only when let go.
type hung struct {
	fakeSource
	open chan struct{}
}

func (h *hung) Start(ctx context.Context) (<-chan []int16, error) {
	<-h.open
	return h.fakeSource.Start(ctx)
}

// A backup device that hangs as it opens never holds a text back: a whole
// take goes out at once, a take with a dropout after a short wait, held.
func TestHungBackupDoesNotHoldTheText(t *testing.T) {
	sec := audio.Rate
	for _, c := range []struct {
		name string
		main []int16
		text string
		held bool
	}{
		{"a whole take", tone(3*sec, 500), "main", false},
		{"a dropout", slices.Concat(tone(sec, 500), make([]int16, sec)), "main", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &hung{open: make(chan struct{})}
			r, base := backupRig(t, &fakeSource{blocks: [][]int16{c.main}}, func() audio.Source { return h })
			r.c.Toggle()
			r.c.Enter()
			for d := time.Now().Add(2 * time.Second); r.c.Busy(); time.Sleep(time.Millisecond) {
				if time.Now().After(d) {
					t.Errorf("not delivered while the backup hangs: %q", r.del.got())
					break
				}
			}
			close(h.open)
			r.wait(t)
			if c.held {
				wantHeld(t, r, base, c.text, "录音缺 1.0 秒（0:01 处）")
			} else {
				wantSent(t, r, base, c.text)
			}
		})
	}
}
