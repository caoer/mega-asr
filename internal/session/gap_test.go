package session

import (
	"encoding/json"
	"errors"
	"os"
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

func gapTake(t *testing.T, in audio.TakeInput, main, bk []int16) (r *rig, base string) {
	t.Helper()
	r, base = backupRig(t, &fakeSource{}, func() audio.Source {
		if bk == nil {
			return &fakeSource{startErr: errors.New("no wired input beside the main one for a backup")}
		}
		return describedSource{&fakeSource{blocks: [][]int16{bk}}, gapBack}
	})
	r.c.NewSource = func() audio.Source {
		var blocks [][]int16
		if main != nil {
			blocks = [][]int16{main}
		}
		return describedSource{&fakeSource{blocks: blocks}, in}
	}
	r.c.Toggle()
	if bk != nil {
		r.backupRecording(t)
	}
	r.c.Enter()
	r.wait(t)
	return r, base
}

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
		t.Fatalf("ui %s; want alert containing %q and 已粘贴未发送", ui, alert)
	}
}

// On a wired input that was digitally silent from its first sample, when the
// first sound on either track arrives more than 1 s after Start, an Enter is
// held, the alert says how much of the start is missing, the record carries a
// gap line, and the hold line is why:incomplete with no prose.
func TestOpeningGapHoldsEnter(t *testing.T) {
	sec := audio.Rate
	zeros := func(n int) []int16 { return make([]int16, n) }
	for _, c := range []struct {
		name        string
		main, bk    []int16
		text, alert string
	}{
		{"no backup, 1.5 s zeros from first sample", slices.Concat(zeros(sec*3/2), noise(sec/2), tone(sec, 500)), nil, "main", "录音开头缺 1.5 秒"},
		{"no backup, 1.5 s ±1 LSB from first sample", slices.Concat(digitalSilence(sec*3/2), tone(2*sec, 500)), nil, "main", "录音开头缺 1.5 秒"},
		{"1.5 s opening zeros with unused backup (not spliced) still held", slices.Concat(zeros(sec*3/2), tone(2*sec, 500)), noise(sec * 4), "main", "录音开头缺 1.5 秒"},
		{"dead main, backup opens with 1.5 s zeros then speech", zeros(4 * sec), slices.Concat(zeros(sec*3/2), speech(2*sec, 2000)), "backup", "录音开头缺 1.5 秒"},
		{"20 ms open pop then zeros (never heard), backup opens with 1.5 s zeros then speech", slices.Concat(tone(audio.Block, 1000), zeros(4*sec)), slices.Concat(zeros(sec*3/2), speech(2*sec, 2000)), "backup", "录音开头缺 1.5 秒"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := gapTake(t, gapMain, c.main, c.bk)
			wantHeld(t, r, base, c.text, c.alert)
			g := line(base, "gap")
			if g.Ev != "gap" || g.AfterS != 0 || g.DurS < 1.4 {
				t.Fatalf("gap line = %+v; want after_s=0 dur_s>=1.4", g)
			}
			h := line(base, "hold")
			if h.Why != "incomplete" || h.Err != "" {
				t.Fatalf("hold line = %+v; want why:incomplete with empty err", h)
			}
		})
	}
}

// A backup opening late on a dead wired main holds Enter past 1 s and sends
// within 1 s.
func TestBackupOpensLate(t *testing.T) {
	sec := audio.Rate
	for _, c := range []struct {
		name string
		late time.Duration
		held bool
	}{
		{"0.45 s", 450 * time.Millisecond, false},
		{"1.3 s", 1300 * time.Millisecond, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			main, bk := newLive(), newLive()
			r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, gapBack} })
			r.c.NewSource = func() audio.Source { return describedSource{main, gapMain} }
			r.c.Toggle()
			main.ch <- make([]int16, 3*sec)
			time.Sleep(c.late)
			bk.ch <- slices.Concat(noise(sec/5), speech(3*sec, 2000))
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

// Quiet starts (room sound above DeadLevel, nobody speaking), short opening
// silence (<= 1 s), and Bluetooth inputs (warm-up, noise gate, pauses) are
// never held.
func TestQuietStartAndBluetoothNeverHeld(t *testing.T) {
	sec := audio.Rate
	zeros := func(n int) []int16 { return make([]int16, n) }
	headset := audio.TakeInput{Source: "local", Name: "Headset", UID: "headset", Transport: "blue"}
	for _, c := range []struct {
		name     string
		in       audio.TakeInput
		main, bk []int16
		text     string
	}{
		{"wired quiet room start (3 s room noise, nobody speaking)", gapMain, slices.Concat(noise(3*sec), tone(sec, 500)), nil, "main"},
		{"wired opening silence up to 1 s", gapMain, slices.Concat(zeros(sec/2), noise(sec/2), tone(sec, 500)), nil, "main"},
		{"non-BT wireless (Continuity) input never held", audio.TakeInput{Source: "local", Name: "iPhone", UID: "ip", Transport: "ccwl"}, slices.Concat(zeros(sec*3/2), tone(2*sec, 500)), nil, "main"},
		{"remote mic input never held", audio.TakeInput{Source: "remote", Name: "micbox", Host: "micbox"}, slices.Concat(zeros(sec*3/2), tone(2*sec, 500)), nil, "main"},
		{"bluetooth cold warm-up 3 s, no backup", headset, slices.Concat(zeros(3*sec), noise(sec/2), tone(sec, 500)), nil, "main"},
		{"bluetooth blip then 2 s warm-up", headset, slices.Concat(noise(sec/20), zeros(2*sec), noise(sec/2), tone(sec, 500)), nil, "main"},
		{"bluetooth pause of 2 s before Enter", headset, slices.Concat(tone(2*sec, 500), zeros(2*sec)), nil, "main"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := gapTake(t, c.in, c.main, c.bk)
			wantSent(t, r, base, c.text)
		})
	}
}

// A paste take (right Option, not Enter) is not held even with opening silence,
// while still writing the gap line so the Takes page knows it is not whole.
func TestPasteWithOpeningSilenceIsNotHeld(t *testing.T) {
	sec := audio.Rate
	m := slices.Concat(make([]int16, sec*3/2), tone(2*sec, 500))
	r, base := rig2020(t, &fakeSource{blocks: [][]int16{m}})
	r.asr.answer = words
	r.c.NewSource = func() audio.Source { return describedSource{&fakeSource{blocks: [][]int16{m}}, gapMain} }
	r.take(t)
	if r.del.got() != "telegram|main" || state(base) != "pasted/" {
		t.Fatalf("delivered %q, state %s; want pasted/", r.del.got(), state(base))
	}
	if g := line(base, "gap"); g.Ev != "gap" || g.DurS < 1.4 {
		t.Fatalf("gap line = %+v; want gap recorded", g)
	}
}

// The gap line explicitly serializes after_s:0 and dur_s, and hold incomplete
// carries no prose in err.
func TestGapEventJSONFields(t *testing.T) {
	sec := audio.Rate
	m := slices.Concat(make([]int16, sec*3/2), tone(2*sec, 500))
	_, base := gapTake(t, gapMain, m, nil)
	raw, err := os.ReadFile(base + ".events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	var sawGap, sawHold bool
	for _, ln := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(ln), &obj); err != nil {
			t.Fatal(err)
		}
		switch obj["ev"] {
		case "gap":
			sawGap = true
			if _, ok := obj["after_s"]; !ok {
				t.Fatalf("gap line omits after_s: %s", ln)
			}
			if _, ok := obj["dur_s"]; !ok {
				t.Fatalf("gap line omits dur_s: %s", ln)
			}
		case "hold":
			sawHold = true
			if obj["why"] != "incomplete" {
				t.Fatalf("hold line why=%v: %s", obj["why"], ln)
			}
			if _, hasErr := obj["err"]; hasErr {
				t.Fatalf("hold line carries prose err: %s", ln)
			}
		}
	}
	if !sawGap || !sawHold {
		t.Fatalf("sawGap=%v sawHold=%v in:\n%s", sawGap, sawHold, raw)
	}
}

// On a <= WholeMax take where both WAV write and the whole chunk fail, the
// alert names the save failure rather than claiming the take was saved.
func TestFullDiskAndFailedWholeTakeNamesSaveFailure(t *testing.T) {
	src := newLive()
	r, _ := rig2020(t, &fakeSource{})
	r.c.NewSource = func() audio.Source { return src }
	r.c.WholeMax = time.Minute
	r.asr.fail = map[int]bool{1: true}
	r.c.Toggle()
	r.c.mu.Lock()
	f := r.c.rec.file
	r.c.mu.Unlock()
	_ = f.Close()
	src.ch <- tone(audio.Rate, 500)
	r.wait(t)
	if ui := r.ui.String(); !strings.Contains(ui, MsgSaveFailed()) || strings.Contains(ui, "已存入历史") {
		t.Fatalf("ui = %s; want save failure without claiming saved", ui)
	}
}
