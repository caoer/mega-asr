package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caoer/mega-asr/internal/audio"
	"github.com/caoer/mega-asr/internal/store"
)

var (
	gapMain = audio.TakeInput{Source: "local", Name: "Rx", UID: "rx", Transport: "usb"}
	gapBack = audio.TakeInput{Source: "local", Name: "Studio", UID: "sd", Transport: "usb"}
)

// gapTake records main beside bk (nil: a backup that will not open) and ends
// it with Enter.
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

func waitUntil(t *testing.T, check func() bool) {
	t.Helper()
	for d := time.Now().Add(3 * time.Second); !check(); time.Sleep(time.Millisecond) {
		if time.Now().After(d) {
			t.Fatal("condition timeout")
		}
	}
}

// A stretch on neither track is a gap: the text is pasted, its Enter is not
// pressed, the alert says how much is missing and where, the record carries a
// gap line, and the hold line is why:incomplete with no prose.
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
		{"no backup, 2.2 s mid dropout", slices.Concat(tone(2*sec, 500), zeros(sec*11/5), tone(sec, 500)), nil, "main", "录音缺 2.2 秒（0:02 处）"},
		{"no backup, 1.5 s silence from first sample", slices.Concat(zeros(sec*3/2), noise(sec/2), tone(sec, 500)), nil, "main", "录音开头缺 1.5 秒"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := gapTake(t, gapMain, c.main, c.bk)
			wantHeld(t, r, base, c.text, c.alert)
			g := line(base, "gap")
			if g.Ev != "gap" || g.DurS <= 0 {
				t.Fatalf("missing gap line in record: %+v", g)
			}
			h := line(base, "hold")
			if h.Why != "incomplete" || h.Err != "" {
				t.Fatalf("hold line = %+v; want why:incomplete with empty err", h)
			}
		})
	}
}

// What is not a gap under Design (B) goes out as before: a stretch the backup
// recorded and heard nothing in, a mid dropout under 2 s, opening silence up
// to 1 s, and Bluetooth silence under BluetoothWarmup (6 s).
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
		{"the backup heard nothing there", gapMain, slices.Concat(speech(3*sec, 500), zeros(3*sec)), noise(6 * sec), "main"},
		{"no backup, 1.5 s mid silence under 2 s", gapMain, slices.Concat(tone(sec, 500), zeros(sec*3/2), tone(sec, 500)), nil, "main"},
		{"opening silence up to 1 s", gapMain, slices.Concat(zeros(sec/2), noise(sec/2), tone(sec, 500)), nil, "main"},
		{"a headset's noise gate", headset, slices.Concat(tone(sec, 500), zeros(3*sec), tone(sec, 500)), nil, "main"},
		{"a cold headset's blip, then its warm-up", headset, slices.Concat(noise(sec/20), zeros(2*sec), noise(sec/2), tone(sec, 500)), nil, "main"},
		{"a cold headset's warm-up", headset, slices.Concat(zeros(3*sec), noise(sec/2), tone(sec, 500)), nil, "main"},
		{"Finding 12: Bluetooth pause of 2 s before Enter", headset, slices.Concat(tone(2*sec, 500), zeros(2*sec)), nil, "main"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := gapTake(t, c.in, c.main, c.bk)
			wantSent(t, r, base, c.text)
		})
	}
}

// A backup that opens late on a dead main holds Enter once the unrecorded
// opening exceeds 1 s, and sends when it is within 1 s.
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

// Finding 1: when main delivers 0 samples, a gap in the backup track is not
// erased by clamping to len(main).
func TestUnrecordedMainNeverDeliveredBackupGap(t *testing.T) {
	sec := audio.Rate
	bk := slices.Concat(speech(sec, 2000), make([]int16, sec*5/2), speech(sec, 2000))
	r, base := gapTake(t, gapMain, nil, bk)
	wantHeld(t, r, base, "backup", "录音缺 2.5 秒（0:01 处）")
}

// Finding 3: a short first word followed by a dropout is not treated as an
// opening, so an uncovered 0.8 s stretch after it is held rather than left out
// under the 1 s opening exemption.
func TestShortFirstWordThenDropoutIsNotOpening(t *testing.T) {
	sec := audio.Rate
	main, bk := newLive(), newLive()
	r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, gapBack} })
	r.c.NewSource = func() audio.Source { return describedSource{main, gapMain} }
	r.c.Toggle()
	m := slices.Concat(tone(sec/5, 500), make([]int16, sec*11/5), tone(sec, 500))
	main.ch <- m
	waitUntil(t, func() bool {
		r.c.mu.Lock()
		f := r.c.rec.file
		r.c.mu.Unlock()
		return f.Samples() > 0
	})
	time.Sleep(time.Second)
	bk.ch <- speech(sec*3, 2000)
	r.c.Enter()
	r.wait(t)
	if got := r.del.got(); strings.Contains(got, "⏎") || state(base) != "undelivered/incomplete" {
		t.Fatalf("delivered %q, state %s, ui %s; want held (short first word + dropout is not an opening)", got, state(base), r.ui)
	}
	if ui := r.ui.String(); strings.Contains(ui, "录音开头缺") || !strings.Contains(ui, "录音缺 ") {
		t.Fatalf("ui %s; want interior gap alert (not 录音开头缺)", ui)
	}
}

// Finding 4 (±1 LSB half): digital silence at ±1 LSB (under audio.DeadLevel)
// counts as silent identically to exact zeros.
func TestDigitalSilencePlusMinus1LSBCountsAsGap(t *testing.T) {
	sec := audio.Rate
	t.Run("opening 1.5 s ±1 LSB with no backup", func(t *testing.T) {
		m := slices.Concat(digitalSilence(sec*3/2), tone(2*sec, 500))
		r, base := gapTake(t, gapMain, m, nil)
		wantHeld(t, r, base, "main", "录音开头缺 1.5 秒")
	})
	t.Run("mid 2.5 s ±1 LSB on both main and backup", func(t *testing.T) {
		m := slices.Concat(tone(sec, 500), digitalSilence(sec*5/2), tone(sec, 500))
		b := slices.Concat(noise(sec), digitalSilence(sec*5/2), noise(sec))
		r, base := gapTake(t, gapMain, m, b)
		wantHeld(t, r, base, "main", "录音缺 2.5 秒（0:01 处）")
	})
}

// Finding 10: a main capture error is not cleared by a backup that ended
// cleanly before the main track stopped.
func TestMainCaptureErrNotClearedWhenBackupEndedEarly(t *testing.T) {
	sec := audio.Rate
	main := &fakeSource{blocks: [][]int16{tone(3*sec, 500)}}
	r, base := backupRig(t, main, func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{speech(sec, 2000)}}, gapBack}
	})
	r.c.NewSource = func() audio.Source {
		return describedSource{&tailFailureSource{fakeSource: main}, gapMain}
	}
	r.c.Toggle()
	r.backupRecording(t)
	r.c.Enter()
	r.wait(t)
	wantHeld(t, r, base, "main", "录音不完整")
}

// Finding 11: when a dead stretch is found and a track's WAV cannot be read,
// Enter is held as incomplete instead of sent.
func TestWavReadErrorWithDeadStretchHoldsEnter(t *testing.T) {
	sec := audio.Rate
	m := slices.Concat(tone(sec, 500), make([]int16, sec*11/5), tone(sec, 500))
	r, base := rig2020(t, &fakeSource{blocks: [][]int16{m}}, "prefix suffix")
	r.c.Toggle()
	if err := os.Remove(base + ".wav"); err != nil {
		t.Fatal(err)
	}
	r.c.Enter()
	r.wait(t)
	wantHeld(t, r, base, "prefix suffix", "录音不完整")
}

// Finding 13: a main track whose first live callback arrives late does not
// drop earlier voiced speech recorded by the backup.
func TestLateFirstMainCallbackRescuesBackupOpening(t *testing.T) {
	sec := audio.Rate
	m, b := newLive(), newLive()
	r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{b, gapBack} })
	r.c.NewSource = func() audio.Source { return describedSource{m, gapMain} }
	r.c.Toggle()
	r.backupRecording(t)
	b.ch <- speech(sec/2, 2000)
	waitUntil(t, func() bool { return line(base, "backup_on").Ev != "" })
	time.Sleep(500 * time.Millisecond)
	b.ch <- noise(sec)
	m.ch <- speech(sec, 500)
	r.c.Enter()
	r.wait(t)
	wantSent(t, r, base, "backup main")
}

type callbackTimedSource struct {
	audio.Source
	first time.Time
	gate  chan struct{}
}

func (s *callbackTimedSource) Start(ctx context.Context) (<-chan []int16, error) {
	if s.gate != nil {
		<-s.gate
	}
	return s.Source.Start(ctx)
}

func (s *callbackTimedSource) FirstBlock() time.Time { return s.first }

// Finding 14: first-block timestamps come from the callback boundary
// (FirstBlock), so setup/consumer delay does not shift the splice offset.
func TestFirstBlockFromCallbackAvoidsConsumerDelayDrift(t *testing.T) {
	sec := audio.Rate
	t0 := time.Now()
	main := slices.Concat(tone(sec, 500), make([]int16, sec*11/5), tone(sec, 500))
	bk := slices.Concat(noise(sec), tone(sec*11/5, 1500), noise(sec))
	gate := make(chan struct{})
	mSrc := &callbackTimedSource{Source: &fakeSource{blocks: [][]int16{main}}, first: t0}
	bSrc := &callbackTimedSource{Source: &fakeSource{blocks: [][]int16{bk}}, first: t0, gate: gate}
	r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bSrc, gapBack} })
	r.c.NewSource = func() audio.Source { return describedSource{mSrc, gapMain} }
	r.c.Toggle()
	waitUntil(t, func() bool {
		r.c.mu.Lock()
		f := r.c.rec.file
		r.c.mu.Unlock()
		return f.Samples() > 0
	})
	time.Sleep(350 * time.Millisecond)
	close(gate)
	r.backupRecording(t)
	r.c.Enter()
	r.wait(t)
	wantSent(t, r, base, "main backup main")
}

// hungBackup is a backup that opens only when released.
type hungBackup struct {
	fakeSource
	open chan struct{}
}

func (h *hungBackup) Start(ctx context.Context) (<-chan []int16, error) {
	<-h.open
	return h.fakeSource.Start(ctx)
}

// Finding 15: a backup that hangs blocks neither Controller.Wait nor delivery,
// writes nothing to the record of a finished take, and leaves no file behind.
func TestHungBackupNeverBlocksWaitOrLeaks(t *testing.T) {
	sec := audio.Rate
	for _, c := range []struct {
		name string
		main []int16
		held bool
	}{
		{"a whole take does not wait", tone(3*sec, 500), false},
		{"a dead stretch waits at most 0.5 s while opening", slices.Concat(tone(sec, 500), make([]int16, sec*11/5), tone(sec, 500)), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &hungBackup{open: make(chan struct{}), fakeSource: fakeSource{blocks: [][]int16{speech(3*sec, 2000)}}}
			r, base := backupRig(t, &fakeSource{blocks: [][]int16{c.main}}, func() audio.Source { return h })
			r.c.Toggle()
			r.c.Enter()
			done := make(chan struct{})
			go func() {
				r.c.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				close(h.open)
				t.Fatalf("Controller.Wait blocked on hung backup")
			}
			if c.held {
				wantHeld(t, r, base, "main", "录音缺 2.2 秒（0:01 处）")
			} else {
				wantSent(t, r, base, "main")
			}
			evsBefore, err := store.Read(base)
			if err != nil {
				t.Fatal(err)
			}
			// Release the hung backup after the take finished: it must write no
			// post-final events and leave no files in backup/.
			close(h.open)
			time.Sleep(100 * time.Millisecond)
			evsAfter, err := store.Read(base)
			if err != nil {
				t.Fatal(err)
			}
			if len(evsAfter) != len(evsBefore) {
				t.Fatalf("hung backup wrote post-final events: before=%d after=%d (%+v)", len(evsBefore), len(evsAfter), evsAfter[len(evsBefore):])
			}
			if got := files(t, filepath.Join(r.dir, store.BackupDir)); got != "" {
				t.Fatalf("hung backup left files behind: %q", got)
			}
		})
	}
}

// Finding 17: trimming a rescued whole take keeps every sample taken from the
// backup even when the backup voice is quieter than the main track's noise floor.
func TestRescuedQuieterBackupTailNotTrimmed(t *testing.T) {
	sec := audio.Rate
	m := slices.Concat(tone(sec, 500), tone(20*sec, 40), make([]int16, sec*22/10))
	b := slices.Concat(noise(225*sec/10), tone(3*sec/10, 20), noise(4*sec/10))
	r, base := backupRig(t, &fakeSource{blocks: [][]int16{m}}, backupOf(b))
	r.c.WholeMax = time.Minute
	r.asr.answer = func(s []int16) string {
		if slices.Contains(s, int16(-300)) {
			return "main last"
		}
		return "main"
	}
	r.c.Toggle()
	r.backupRecording(t)
	r.c.Enter()
	r.wait(t)
	wantSent(t, r, base, "main last")
}

// Finding 18: an Enter pressed during transcription after an auto stop
// (MaxDuration) is held as incomplete.
func TestEnterAfterAutoStopIsHeld(t *testing.T) {
	r, base := rig2020(t, &fakeSource{n: audio.Rate}, "prefix")
	r.c.MaxDuration = 50 * time.Millisecond
	r.asr.block = make(chan struct{})
	r.c.Toggle()
	waitUntil(t, func() bool { return r.c.State() == Transcribing })
	used := r.c.Enter()
	close(r.asr.block)
	r.wait(t)
	if !used || line(base, "stop").Kind != "auto" {
		t.Fatalf("setup: used=%v stop=%+v", used, line(base, "stop"))
	}
	wantHeld(t, r, base, "prefix", "")
}

// A take that stopped by itself (stream_end) holds an Enter pressed after
// that, even when the backup has the tail.
func TestEnterAfterStreamEndIsHeld(t *testing.T) {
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
	waitUntil(t, func() bool { return r.c.State() == Transcribing })
	if !r.c.Enter() {
		t.Fatal("Enter not taken while transcribing")
	}
	close(r.asr.block)
	r.wait(t)
	wantHeld(t, r, base, "main backup", MsgStreamEndBackup("Rx", "Studio", false))
}

type draftEditor struct {
	mu        sync.Mutex
	names     []string
	field     map[string]string
	submitted map[string]string
}

func newDraftEditor(names ...string) *draftEditor {
	return &draftEditor{names: names, field: map[string]string{}, submitted: map[string]string{}}
}
func (e *draftEditor) Capture() Target {
	e.mu.Lock()
	defer e.mu.Unlock()
	name := e.names[0]
	if len(e.names) > 1 {
		e.names = e.names[1:]
	}
	return &target{name: name}
}
func (e *draftEditor) Deliver(t Target, s string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.field[t.String()] += s
	return nil
}
func (e *draftEditor) Submit(t Target) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.submitted[t.String()] += e.field[t.String()]
	e.field[t.String()] = ""
	return nil
}

// Finding 19: an Enter pressed before the alert of an earlier held take in the
// same input is held too, so it never submits that incomplete draft. An Enter
// to a different input, or pressed after the alert appeared, goes out.
func TestSecondTakeEnterBeforeEarlierHeldAlertIsHeld(t *testing.T) {
	sec := audio.Rate
	t.Run("same input, Enter before alert", func(t *testing.T) {
		r, base := rig2020(t, &fakeSource{})
		e := newDraftEditor("same chat")
		r.c.Deliver = e
		r.asr.block = make(chan struct{})
		r.asr.answer = func(s []int16) string {
			if peak(s) > 16000 {
				return "next"
			}
			return "partial "
		}
		m := slices.Concat(tone(sec, 500), make([]int16, sec*11/5), tone(sec, 500))
		r.c.NewSource = func() audio.Source { return &fakeSource{blocks: [][]int16{m}} }
		r.c.Toggle()
		r.c.Enter()
		r.c.NewSource = func() audio.Source { return &fakeSource{blocks: [][]int16{tone(sec, 1500)}} }
		r.c.Toggle()
		r.c.Enter()
		close(r.asr.block)
		r.wait(t)
		if strings.Contains(e.submitted["same chat"], "partial") {
			t.Fatalf("first=%s, submitted=%q, ui=%s", state(base), e.submitted["same chat"], r.ui)
		}
		if e.field["same chat"] != "partialnext" {
			t.Fatalf("field=%q, want both pasted unsent", e.field["same chat"])
		}
	})
	t.Run("different input still sends", func(t *testing.T) {
		r, _ := rig2020(t, &fakeSource{})
		e := newDraftEditor("chat A", "chat B")
		r.c.Deliver = e
		r.asr.block = make(chan struct{})
		r.asr.answer = func(s []int16) string {
			if peak(s) > 16000 {
				return "next"
			}
			return "partial"
		}
		m := slices.Concat(tone(sec, 500), make([]int16, sec*11/5), tone(sec, 500))
		r.c.NewSource = func() audio.Source { return &fakeSource{blocks: [][]int16{m}} }
		r.c.Toggle()
		r.c.Enter()
		r.c.NewSource = func() audio.Source { return &fakeSource{blocks: [][]int16{tone(sec, 1500)}} }
		r.c.Toggle()
		r.c.Enter()
		close(r.asr.block)
		r.wait(t)
		if e.submitted["chat A"] != "" || e.submitted["chat B"] != "next" {
			t.Fatalf("submitted=%+v; want chat A unsent and chat B sent", e.submitted)
		}
	})
	t.Run("same input, Enter pressed after earlier alert still sends", func(t *testing.T) {
		r, _ := rig2020(t, &fakeSource{})
		e := newDraftEditor("same chat")
		r.c.Deliver = e
		r.asr.answer = func(s []int16) string {
			if peak(s) > 16000 {
				return "next"
			}
			return "partial "
		}
		m := slices.Concat(tone(sec, 500), make([]int16, sec*11/5), tone(sec, 500))
		r.c.NewSource = func() audio.Source { return &fakeSource{blocks: [][]int16{m}} }
		r.c.Toggle()
		r.c.Enter()
		r.wait(t)
		// Alert for take 1 has appeared; user now dictates take 2 and presses Enter.
		time.Sleep(5 * time.Millisecond)
		r.c.NewSource = func() audio.Source { return &fakeSource{blocks: [][]int16{tone(sec, 1500)}} }
		r.c.Toggle()
		r.c.Enter()
		r.wait(t)
		if e.submitted["same chat"] != "partialnext" {
			t.Fatalf("submitted=%q; want send after alert", e.submitted["same chat"])
		}
	})
}

// Finding 23: gap lines carry explicit after_s and dur_s (including after_s:0
// for opening gaps), and hold incomplete carries no prose in err.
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
