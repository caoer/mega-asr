package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/caoer/mega-asr/internal/asr"
	"github.com/caoer/mega-asr/internal/audio"
	"github.com/caoer/mega-asr/internal/store"
)

func TestStartStreamUsesOnlyItsSourceAndSink(t *testing.T) {
	r, base := rig2020(t, &fakeSource{n: audio.Rate}, "phone 派森")
	sink := &fakeDeliverer{front: "iPhone 键盘"}
	r.c.NewSource = func() audio.Source { t.Error("opened Mac microphone"); return r.src.clone() }
	r.c.NewBackup = func(audio.Source) audio.Source { t.Error("opened Mac backup"); return nil }
	id, err := r.c.StartStream(&fakeSource{n: audio.Rate}, sink, "keyboard")
	if err != nil || id != filepath.Base(base) {
		t.Fatalf("start = %q, %v", id, err)
	}
	if _, err := r.c.StartFrom("iphone"); !errors.Is(err, ErrRecording) {
		t.Fatalf("Mac start during phone take: %v", err)
	}
	if !r.c.StopFrom("keyboard", id) {
		t.Fatal("stop failed")
	}
	r.wait(t)
	if got := sink.got(); !strings.Contains(got, "phone Python") || r.del.got() != "" {
		t.Fatalf("sink %q, Mac %q", got, r.del.got())
	}
	if got := state(base); got != "pasted/" {
		t.Fatalf("final %q", got)
	}
}

func TestMacTakeAfterFailedPhoneStream(t *testing.T) {
	r, base := rig2020(t, &fakeSource{n: audio.Rate}, "phone partial", "Mac text")
	r.del.trace, r.del.received = true, "whole"
	sink := &fakeDeliverer{front: "iPhone 键盘"}
	src := &described{fakeSource: &fakeSource{n: audio.Rate, cut: true, cutErr: errors.New("phone sequence gap")}, in: audio.TakeInput{Source: "phone", Name: "fixture phone"}}
	if _, err := r.c.StartStream(src, sink, "keyboard"); err != nil {
		t.Fatal(err)
	}
	r.wait(t)
	if r.c.State() != Idle {
		t.Fatal("failed phone source held recording")
	}
	id, err := r.c.StartFrom("watch")
	if err != nil {
		t.Fatal(err)
	}
	if !r.c.SendFrom("watch", id) {
		t.Fatal("Mac stop failed")
	}
	r.wait(t)
	if sink.got() != "" || r.del.got() != "telegram|Mac text;telegram|⏎" {
		t.Fatalf("phone %q, Mac %q", sink.got(), r.del.got())
	}
	if state(base) != "undelivered/phone sequence gap" || state(filepath.Join(r.dir, id)) != "sent/" {
		t.Fatalf("phone %s, Mac %s", state(base), state(filepath.Join(r.dir, id)))
	}
	if r.del.starts != 1 || len(r.del.captured) != 1 || !r.del.allReleased() {
		t.Fatal("Mac source/target ownership did not recover")
	}
	if !strings.Contains(strings.Join(r.del.calls, ","), "telegram:received") {
		t.Fatal("Mac readback was not restored")
	}
}

func TestStoppedPhoneDecodeOverlapsNewMacTake(t *testing.T) {
	r, base := rig2020(t, &fakeSource{n: audio.Rate})
	r.c.WholeMax = 30 * time.Second
	r.asr.byTake = map[string]string{filepath.Base(base): "phone text", filepath.Base(base) + "-2": "Mac text"}
	r.asr.block = make(chan struct{})
	sink := &fakeDeliverer{front: "iPhone 键盘"}
	src := &described{fakeSource: &fakeSource{n: audio.Rate}, in: audio.TakeInput{Source: "phone", Name: "fixture phone"}}
	phoneID, err := r.c.StartStream(src, sink, "keyboard")
	if err != nil {
		t.Fatal(err)
	}
	if !r.c.StopFrom("keyboard", phoneID) {
		t.Fatal("phone stop failed")
	}
	macID, err := r.c.StartFrom("watch")
	if err != nil {
		t.Fatal(err)
	}
	if !r.c.StopFrom("watch", macID) {
		t.Fatal("Mac stop failed")
	}
	close(r.asr.block)
	r.wait(t)
	if sink.got() != "iPhone 键盘|phone text" || r.del.got() != "telegram|Mac text" {
		t.Fatalf("phone %q, Mac %q", sink.got(), r.del.got())
	}
	if state(base) != "pasted/" || state(filepath.Join(r.dir, macID)) != "pasted/" {
		t.Fatalf("phone %s, Mac %s", state(base), state(filepath.Join(r.dir, macID)))
	}
	if r.del.starts != 1 || len(r.del.captured) != 1 || !r.del.allReleased() || !sink.allReleased() {
		t.Fatal("per-take source/sink isolation failed")
	}
}

func TestStartStreamSinkErrorIsUndelivered(t *testing.T) {
	r, base := rig2020(t, &fakeSource{}, "saved text")
	sink := &fakeDeliverer{front: "iPhone 键盘", deliverErr: errors.New("phone session ended")}
	id, err := r.c.StartStream(&fakeSource{n: audio.Rate}, sink, "keyboard")
	if err != nil {
		t.Fatal(err)
	}
	r.c.StopFrom("keyboard", id)
	r.wait(t)
	if got := state(base); got != "undelivered/deliver_failed" || r.del.got() != "" {
		t.Fatalf("final %q, Mac %q", got, r.del.got())
	}
}

func TestStartStreamSourceErrorNeverDeliversPartialText(t *testing.T) {
	for _, n := range []int{1600, audio.Rate} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			r, base := rig2020(t, &fakeSource{}, "partial text")
			sink := &fakeDeliverer{front: "iPhone 键盘"}
			src := &fakeSource{n: n, cut: true, cutErr: errors.New("phone stream sequence gap")}
			if _, err := r.c.StartStream(src, sink, "keyboard"); err != nil {
				t.Fatal(err)
			}
			r.wait(t)
			if got := state(base); got != "undelivered/phone stream sequence gap" || sink.got() != "" || r.del.got() != "" {
				t.Fatalf("final %q, phone %q, Mac %q", got, sink.got(), r.del.got())
			}
		})
	}
}

// The Mac's own paths — Return, Esc, the tap key, its menu and control
// socket, a phone's or watch's iphone/watch command — never end a take a
// phone streams; only the keyboard connection does (remote checks it is the
// owner), and the exit drain may stop it but not cancel it.
func TestMacPathsNeverEndAPhoneStreamTake(t *testing.T) {
	r, base := rig2020(t, &fakeSource{n: audio.Rate}, "phone 派森")
	sink := &fakeDeliverer{front: "iPhone 键盘"}
	id, err := r.c.StartStream(&fakeSource{n: audio.Rate}, sink, "keyboard")
	if err != nil {
		t.Fatal(err)
	}
	if used, why := r.c.EnterWhy(); used || why != OwnerStream {
		t.Fatalf("Return: used %v, why %q", used, why)
	}
	r.c.ToggleAt("tap", time.Now())
	r.c.Cancel()
	for _, via := range []string{"iphone", "watch", "ctl", "menu", ""} {
		if r.c.StopFrom(via, id) || r.c.SendFrom(via, id) || r.c.CancelFrom(via, id) {
			t.Fatalf("via %q ended the phone's take", via)
		}
	}
	if r.c.CancelFrom(ViaExit, id) {
		t.Fatal("the exit drain cancelled the phone's take")
	}
	if r.c.State() != Recording || r.c.KeyPhase() != Idle {
		t.Fatalf("state %s, key phase %s", r.c.State(), r.c.KeyPhase())
	}
	if ph, got, _, owner := r.c.Published(); ph != Recording || got != id || owner != OwnerStream {
		t.Fatalf("published %s %q %q", ph, got, owner)
	}
	if n := strings.Count(r.ui.String(), "flash:"+MsgStreamTake()); n != 1 {
		t.Fatalf("%d stream flashes; ui %s", n, r.ui)
	}
	if !r.c.StopFrom("keyboard", id) {
		t.Fatal("keyboard stop refused")
	}
	r.wait(t)
	if got := sink.got(); got != "iPhone 键盘|phone Python" || r.del.got() != "" {
		t.Fatalf("sink %q, Mac %q", got, r.del.got())
	}
	if got := state(base); got != "pasted/" {
		t.Fatalf("final %q", got)
	}
}

// A Mac take keeps its Return: while a phone's take records or transcribes
// after it, the key phase is the Mac take's, and Return turns that take into
// a send and leaves the phone's take as it is. Published names the
// recording take's owner, then the Mac's while its take is on its way, and
// OnState sees each change of phase, owner or key phase stored.
func TestReturnKeepsTheMacTake(t *testing.T) {
	r, base := rig2020(t, &fakeSource{n: audio.Rate})
	r.c.WholeMax = 30 * time.Second
	phoneBase := base + "-2"
	r.asr.byTake = map[string]string{filepath.Base(base): "mac text", filepath.Base(phoneBase): "phone text"}
	var seen []string
	r.c.OnState = func(s State) {
		ph, _, _, owner := r.c.Published()
		if ph != s {
			t.Errorf("OnState %s, published %s", s, ph)
		}
		seen = append(seen, s.String()+"/"+owner+"/"+r.c.KeyPhase().String())
	}
	r.asr.block = make(chan struct{})
	r.c.Toggle()
	r.c.Toggle() // the Mac take transcribes, held by the ASR
	sink := &fakeDeliverer{front: "iPhone 键盘"}
	id, err := r.c.StartStream(&fakeSource{n: audio.Rate}, sink, "keyboard")
	if err != nil {
		t.Fatal(err)
	}
	if ph, _, _, owner := r.c.Published(); ph != Recording || owner != OwnerStream || r.c.KeyPhase() != Transcribing {
		t.Fatalf("phone take recording: %s %q, key phase %s", ph, owner, r.c.KeyPhase())
	}
	if used, why := r.c.EnterWhy(); !used {
		t.Fatalf("Return while the phone's take records: %s", why)
	}
	if r.c.State() != Recording {
		t.Fatal("Return ended the phone's take")
	}
	if !r.c.StopFrom("keyboard", id) {
		t.Fatal("keyboard stop refused")
	}
	if ph, _, _, owner := r.c.Published(); ph != Transcribing || owner != OwnerMac || r.c.KeyPhase() != Transcribing {
		t.Fatalf("both transcribing: %s %q, key phase %s", ph, owner, r.c.KeyPhase())
	}
	if used, _ := r.c.EnterWhy(); !used {
		t.Fatal("a second Return found no Mac take")
	}
	close(r.asr.block)
	r.wait(t)
	if got := r.del.got(); got != "telegram|mac text;telegram|⏎" {
		t.Fatalf("Mac %q", got)
	}
	if got := sink.got(); got != "iPhone 键盘|phone text" {
		t.Fatalf("phone %q", got)
	}
	if state(base) != "sent/" || state(phoneBase) != "pasted/" {
		t.Fatalf("Mac %s, phone %s", state(base), state(phoneBase))
	}
	// After the Mac take delivers, the phone's take may start delivering
	// before the Mac take leaves the list (done closes its turn first).
	got := strings.Join(seen, ",")
	want := "recording/mac/recording,transcribing/mac/transcribing,recording/stream/transcribing,transcribing/mac/transcribing,delivering/mac/delivering,"
	if !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "/stream/idle,idle//idle") {
		t.Fatalf("OnState saw %s\nwant %s…/stream/idle,idle//idle", got, want)
	}
}

// The menu's quit and restart stop a take a phone streams — an exit that
// asked to cancel it too — and its text reaches the phone.
func TestExitStopsAStreamTake(t *testing.T) {
	r, base := rig2020(t, &fakeSource{n: audio.Rate}, "phone text")
	sink := &fakeDeliverer{front: "iPhone 键盘"}
	id, err := r.c.StartStream(&fakeSource{n: audio.Rate}, sink, "keyboard")
	if err != nil {
		t.Fatal(err)
	}
	if r.c.CancelFrom(ViaExit, id) || !r.c.StopFrom(ViaExit, "") {
		t.Fatal("the exit drain cancelled, or did not stop, the phone's take")
	}
	r.wait(t)
	if got := sink.got(); got != "iPhone 键盘|phone text" || r.del.got() != "" {
		t.Fatalf("sink %q, Mac %q", got, r.del.got())
	}
	if got := state(base); got != "pasted/" {
		t.Fatalf("final %q", got)
	}
}

// A Return after an Esc is the app's, whatever a phone does next: a phone
// take starting, stopping or being cancelled after the cancel leaves the
// earlier Mac take a paste. Only the Mac's own takes set or clear it.
func TestReturnAfterACancelStaysTheApps(t *testing.T) {
	for _, phoneEnd := range []string{"stop", "cancel"} {
		t.Run(phoneEnd, func(t *testing.T) {
			r, base := rig2020(t, &fakeSource{n: audio.Rate})
			r.c.WholeMax = 30 * time.Second
			r.asr.byTake = map[string]string{filepath.Base(base): "mac text", filepath.Base(base) + "-2": "cancelled text", filepath.Base(base) + "-3": "phone text"}
			r.asr.block = make(chan struct{})
			r.c.Toggle()
			r.c.Toggle() // Mac take A transcribes
			r.c.Toggle()
			r.c.Cancel() // Mac take B: Esc
			sink := &fakeDeliverer{front: "iPhone 键盘"}
			id, err := r.c.StartStream(&fakeSource{n: audio.Rate}, sink, "keyboard")
			if err != nil {
				t.Fatal(err)
			}
			if used, why := r.c.EnterWhy(); used || why != "after a cancel" {
				t.Fatalf("Return while the phone records: used %v, why %q", used, why)
			}
			if phoneEnd == "stop" && !r.c.StopFrom("keyboard", id) || phoneEnd == "cancel" && !r.c.CancelFrom("keyboard", id) {
				t.Fatalf("keyboard %s refused", phoneEnd)
			}
			if used, why := r.c.EnterWhy(); used || why != "after a cancel" {
				t.Fatalf("Return after the phone's %s: used %v, why %q", phoneEnd, used, why)
			}
			close(r.asr.block)
			r.wait(t)
			if got := r.del.got(); got != "telegram|mac text" {
				t.Fatalf("Mac %q: the cancel's Return reached take A", got)
			}
		})
	}
}

// A phone take cancelled from the keyboard does not make the next Return
// the app's: it still sends the Mac take on its way.
func TestPhoneCancelLeavesTheMacReturn(t *testing.T) {
	r, base := rig2020(t, &fakeSource{n: audio.Rate})
	r.c.WholeMax = 30 * time.Second
	r.asr.byTake = map[string]string{filepath.Base(base): "mac text", filepath.Base(base) + "-2": "phone text"}
	r.asr.block = make(chan struct{})
	r.c.Toggle()
	r.c.Toggle() // Mac take A transcribes
	id, err := r.c.StartStream(&fakeSource{n: audio.Rate}, &fakeDeliverer{front: "iPhone 键盘"}, "keyboard")
	if err != nil {
		t.Fatal(err)
	}
	if !r.c.CancelFrom("keyboard", id) {
		t.Fatal("keyboard cancel refused")
	}
	if used, why := r.c.EnterWhy(); !used {
		t.Fatalf("Return after a phone cancel: %s", why)
	}
	close(r.asr.block)
	r.wait(t)
	if got := r.del.got(); got != "telegram|mac text;telegram|⏎" {
		t.Fatalf("Mac %q", got)
	}
}

// partialSink is a phone's sink that hears how many chunks failed and how many
// samples the Mac heard.
type partialSink struct {
	*fakeDeliverer
	failed  []int // one per DeliverStream with failed > 0
	samples []int // one per DeliverStream
}

func (p *partialSink) DeliverStream(t Target, text string, failed, samples int) error {
	p.mu.Lock()
	if failed > 0 {
		p.failed = append(p.failed, failed)
	}
	p.samples = append(p.samples, samples)
	p.mu.Unlock()
	return p.Deliver(t, text)
}

// A phone take says how many samples the Mac heard and, when chunks fail, how
// many failed (with no Return).
func TestStreamTextSaysItsFailedChunks(t *testing.T) {
	for _, c := range []struct {
		name, fail, got, failed string
	}{
		{"one chunk failed", "2", "iPhone 键盘|one three", "[1]"},
		{"none failed", "", "iPhone 键盘|one two three;iPhone 键盘|⏎", "[]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, _ := rig2020(t, &fakeSource{n: audio.Rate}, "one", "two", "three")
			if n, err := strconv.Atoi(c.fail); err == nil {
				r.asr.fail = map[int]bool{n: true}
			}
			r.c.NewChunker = func() Chunker { return &everyN{n: audio.Rate} }
			sink := &partialSink{fakeDeliverer: &fakeDeliverer{front: "iPhone 键盘"}}
			id, err := r.c.StartStream(&fakeSource{n: 3 * audio.Rate}, sink, "keyboard")
			if err != nil {
				t.Fatal(err)
			}
			if !r.c.SendFrom("keyboard", id) {
				t.Fatal("stop failed")
			}
			r.wait(t)
			sink.mu.Lock()
			failed := fmt.Sprint(sink.failed)
			samples := fmt.Sprint(sink.samples)
			sink.mu.Unlock()
			wantSamples := fmt.Sprintf("[%d]", 3*audio.Rate)
			if got := sink.got(); got != c.got || failed != c.failed || samples != wantSamples {
				t.Fatalf("phone got %q, failed %s, samples %s (want %s)", got, failed, samples, wantSamples)
			}
		})
	}
}

// When the Mac stops a phone stream early (MaxDuration), it reports only the
// samples it actually heard, never the phone's full recording (F1).
func TestStreamEarlyMacStopReportsOnlyHeardSamples(t *testing.T) {
	r, _ := rig2020(t, &fakeSource{n: audio.Rate}, "first second only")
	r.c.MaxDuration = 30 * time.Millisecond
	sink := &partialSink{fakeDeliverer: &fakeDeliverer{front: "iPhone 键盘"}}
	src := &fakeSource{blocks: [][]int16{noise(audio.Rate)}} // stays open until Mac auto-stops
	if _, err := r.c.StartStream(src, sink, "keyboard"); err != nil {
		t.Fatal(err)
	}
	r.wait(t)
	sink.mu.Lock()
	samples := append([]int(nil), sink.samples...)
	sink.mu.Unlock()
	if len(samples) != 1 || samples[0] != audio.Rate {
		t.Fatalf("samples = %v, want [%d]", samples, audio.Rate)
	}
}

// A phone take whose WAV lost its end to a failed write, its stream primary
// failed too, is a text with a hole: the phone hears the count, not a whole
// text.
func TestStreamWriteErrorIsAHole(t *testing.T) {
	r, _ := rig2020(t, &fakeSource{n: audio.Rate}, "the first second")
	r.c.Stream = &fakeStreamer{err: errors.New("doubao down")}
	sink := &partialSink{fakeDeliverer: &fakeDeliverer{front: "iPhone 键盘"}}
	src := &fakeSource{blocks: [][]int16{noise(audio.Rate)}}
	if _, err := r.c.StartStream(src, sink, "keyboard"); err != nil {
		t.Fatal(err)
	}
	for {
		r.c.mu.Lock()
		n := r.c.rec.file.Samples()
		if n >= audio.Rate {
			_ = r.c.rec.file.Close() // the next block's write fails
		}
		r.c.mu.Unlock()
		if n >= audio.Rate {
			break
		}
		time.Sleep(time.Millisecond)
	}
	src.ch <- noise(audio.Rate)
	r.wait(t)
	sink.mu.Lock()
	failed := fmt.Sprint(sink.failed)
	sink.mu.Unlock()
	if got := sink.got(); got != "iPhone 键盘|the first second" || failed != "[1]" {
		t.Fatalf("phone got %q, failed %s", got, failed)
	}
}

// A WAV write error is a hole regardless of primary (chunk ASR, succeeding
// streaming primary, Mac-own take with Enter, or write error under 0.3 s) (F2).
func TestWriteErrorIsAHoleOutsideQueueTake(t *testing.T) {
	triggerWriteErr := func(r *rig, src *fakeSource, after int) {
		for {
			r.c.mu.Lock()
			rec := r.c.rec
			n := 0
			if rec != nil {
				n = rec.file.Samples()
				if n >= after {
					_ = rec.file.Close()
				}
			}
			r.c.mu.Unlock()
			if n >= after {
				break
			}
			time.Sleep(time.Millisecond)
		}
		src.ch <- noise(after)
	}

	t.Run("phone stream with chunk primary", func(t *testing.T) {
		r, _ := rig2020(t, &fakeSource{n: audio.Rate}, "first second only")
		sink := &partialSink{fakeDeliverer: &fakeDeliverer{front: "iPhone 键盘"}}
		src := &fakeSource{blocks: [][]int16{noise(audio.Rate)}}
		if _, err := r.c.StartStream(src, sink, "keyboard"); err != nil {
			t.Fatal(err)
		}
		triggerWriteErr(r, src, audio.Rate)
		r.wait(t)
		sink.mu.Lock()
		failed := fmt.Sprint(sink.failed)
		sink.mu.Unlock()
		if got := sink.got(); got != "iPhone 键盘|first second only" || failed != "[1]" {
			t.Fatalf("got %q, failed %s", got, failed)
		}
	})

	t.Run("phone stream with succeeding streaming primary", func(t *testing.T) {
		r, _ := rig2020(t, &fakeSource{n: audio.Rate})
		r.c.Stream = &fakeStreamer{text: "truncated doubao text"}
		sink := &partialSink{fakeDeliverer: &fakeDeliverer{front: "iPhone 键盘"}}
		src := &fakeSource{blocks: [][]int16{noise(audio.Rate)}}
		if _, err := r.c.StartStream(src, sink, "keyboard"); err != nil {
			t.Fatal(err)
		}
		triggerWriteErr(r, src, audio.Rate)
		r.wait(t)
		sink.mu.Lock()
		failed := fmt.Sprint(sink.failed)
		sink.mu.Unlock()
		if got := sink.got(); got != "iPhone 键盘|truncated doubao text" || failed != "[1]" {
			t.Fatalf("got %q, failed %s", got, failed)
		}
	})

	t.Run("Mac take with chunk primary keeps Enter on WAV write error", func(t *testing.T) {
		src := &fakeSource{blocks: [][]int16{noise(audio.Rate)}}
		r, _ := rig2020(t, src, "mac text from memory")
		r.asr.block = make(chan struct{})
		r.c.NewSource = func() audio.Source { return src }
		r.c.Toggle()
		triggerWriteErr(r, src, audio.Rate)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if _, _, ok := r.c.Recording(); !ok {
				break
			}
			time.Sleep(time.Millisecond)
		}
		if !r.c.Enter() {
			t.Fatal("Enter not accepted while transcribing")
		}
		close(r.asr.block)
		r.wait(t)
		if got := r.del.got(); got != "telegram|mac text from memory;telegram|⏎" {
			t.Fatalf("del got %q (Mac-own chunk primary from memory keeps Enter)", got)
		}
	})

	t.Run("phone stream write error under 0.3s is undelivered not empty", func(t *testing.T) {
		r, _ := rig2020(t, &fakeSource{n: audio.Rate})
		sink := &partialSink{fakeDeliverer: &fakeDeliverer{front: "iPhone 键盘"}}
		src := &fakeSource{blocks: [][]int16{noise(audio.Block)}} // 20 ms
		id, err := r.c.StartStream(src, sink, "keyboard")
		if err != nil {
			t.Fatal(err)
		}
		triggerWriteErr(r, src, audio.Block)
		r.wait(t)
		evs, err := store.Read(filepath.Join(r.dir, id))
		if err != nil {
			t.Fatal(err)
		}
		st := store.State(evs)
		if st.State != "undelivered" || st.Why == "empty" {
			t.Fatalf("state=%s why=%s, want undelivered (not empty)", st.State, st.Why)
		}
	})

	t.Run("unpatched WAV header with audio bytes errors in ReadWAV", func(t *testing.T) {
		tk, err := rStoreCreate(t)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := audio.ReadWAV(tk); err == nil {
			t.Fatal("ReadWAV accepted unpatched WAV header with audio bytes as empty")
		}
	})
}

func rStoreCreate(t *testing.T) (string, error) {
	t.Helper()
	s := store.Store{Dir: t.TempDir()}
	tk, err := s.Create("20200417-104200")
	if err != nil {
		return "", err
	}
	if err := tk.Write(noise(audio.Rate)); err != nil {
		return "", err
	}
	// Simulate Close() failing to patch header: copy raw bytes without closing cleanly.
	wav := tk.Base() + ".wav"
	_ = tk.Close()
	// Zero the data size field at offset 40..44 to reproduce an unpatched header.
	b, err := os.ReadFile(wav)
	if err != nil {
		return "", err
	}
	b[40], b[41], b[42], b[43] = 0, 0, 0, 0
	if err := os.WriteFile(wav, b, 0644); err != nil {
		return "", err
	}
	return wav, nil
}

type wavTamperStreamer struct {
	wavPath string
	samples []int16
}

func (w wavTamperStreamer) Open() asr.Stream { return wavTamperStream(w) }

type wavTamperStream wavTamperStreamer

func (wavTamperStream) Write([]int16) {}
func (wavTamperStream) Abort()        {}
func (w wavTamperStream) Finish(context.Context) (string, error) {
	if err := audio.SaveWAV(w.wavPath, w.samples); err != nil {
		return "", err
	}
	return "", errors.New("stream down")
}

// When streaming primary fails with writeErr == nil and the WAV on disk has a
// different sample count than recorded total, queueTake marks a failed chunk so
// the phone never treats the fallback text as whole.
func TestQueueTakeSampleMismatchIsAHole(t *testing.T) {
	r, base := rig2020(t, &fakeSource{n: audio.Rate}, "half take")
	r.c.Stream = wavTamperStreamer{wavPath: base + ".wav", samples: noise(audio.Rate / 2)}
	sink := &partialSink{fakeDeliverer: &fakeDeliverer{front: "iPhone 键盘"}}
	src := &fakeSource{n: audio.Rate}
	id, err := r.c.StartStream(src, sink, "keyboard")
	if err != nil {
		t.Fatal(err)
	}
	if !r.c.StopFrom("keyboard", id) {
		t.Fatal("stop failed")
	}
	r.wait(t)
	sink.mu.Lock()
	failed := fmt.Sprint(sink.failed)
	sink.mu.Unlock()
	if got := sink.got(); got != "iPhone 键盘|half take" || failed != "[1]" {
		t.Fatalf("phone got %q, failed %s, want failed [1]", got, failed)
	}
}

// A Mac decode cut short by the CLI's [loop] guard keeps the words before the
// loop while counting the window in failed_chunks so the phone never treats a
// loop-cut take as whole. A discarded hot-word loop pass (paired with
// "[hotwords] pass ended at the loop guard") does not taint an intact plain pass.
func TestStartStreamCutWindowCountsInFailedChunks(t *testing.T) {
	writeFakeCLI := func(t *testing.T, script string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "bin", "llama-funasr-cli")
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	serveLoopScript := `#!/bin/sh
echo "[ready]" >&2
while IFS= read -r line; do
  echo "[loop] period 3 at token 24; cut to 9 tokens" >&2
  echo "[stage] vad 0.01s enc 0.01s llm 0.05s audio 1.0s" >&2
  echo "half an order before loop"
  echo "[done]" >&2
done
`
	serveHWLoopOnlyScript := `#!/bin/sh
echo "[ready]" >&2
while IFS= read -r line; do
  echo "[loop] period 2 at token 18; cut to 6 tokens" >&2
  echo "[hotwords] pass ended at the loop guard" >&2
  echo "[stage] vad 0.01s enc 0.01s llm 0.05s audio 1.0s" >&2
  echo "intact plain pass"
  echo "[done]" >&2
done
`
	oneshotLoopScript := `#!/bin/sh
echo "[loop] period 3 at token 24; cut to 9 tokens" >&2
echo "oneshot before loop"
`

	t.Run("resident plain-pass loop cut increments failed_chunks and keeps text", func(t *testing.T) {
		root := writeFakeCLI(t, serveLoopScript)
		res := &asr.Resident{Root: root}
		t.Cleanup(res.Stop)
		r, _ := rig2020(t, &fakeSource{n: audio.Rate})
		r.c.ASR = res
		sink := &partialSink{fakeDeliverer: &fakeDeliverer{front: "iPhone 键盘"}}
		id, err := r.c.StartStream(&fakeSource{n: audio.Rate}, sink, "keyboard")
		if err != nil {
			t.Fatal(err)
		}
		if !r.c.StopFrom("keyboard", id) {
			t.Fatal("stop failed")
		}
		r.wait(t)
		sink.mu.Lock()
		failed, samples := fmt.Sprint(sink.failed), fmt.Sprint(sink.samples)
		sink.mu.Unlock()
		if got := sink.got(); got != "iPhone 键盘|half an order before loop" || failed != "[1]" || samples != fmt.Sprintf("[%d]", audio.Rate) {
			t.Fatalf("got=%q failed=%s samples=%s, want failed=[1] samples=[%d]", got, failed, samples, audio.Rate)
		}
	})

	t.Run("resident discarded hotword loop drop keeps failed_chunks zero", func(t *testing.T) {
		root := writeFakeCLI(t, serveHWLoopOnlyScript)
		res := &asr.Resident{Root: root}
		t.Cleanup(res.Stop)
		r, _ := rig2020(t, &fakeSource{n: audio.Rate})
		r.c.ASR = res
		sink := &partialSink{fakeDeliverer: &fakeDeliverer{front: "iPhone 键盘"}}
		id, err := r.c.StartStream(&fakeSource{n: audio.Rate}, sink, "keyboard")
		if err != nil {
			t.Fatal(err)
		}
		if !r.c.StopFrom("keyboard", id) {
			t.Fatal("stop failed")
		}
		r.wait(t)
		sink.mu.Lock()
		failed, samples := fmt.Sprint(sink.failed), fmt.Sprint(sink.samples)
		sink.mu.Unlock()
		if got := sink.got(); got != "iPhone 键盘|intact plain pass" || failed != "[]" || samples != fmt.Sprintf("[%d]", audio.Rate) {
			t.Fatalf("got=%q failed=%s samples=%s, want failed=[] samples=[%d]", got, failed, samples, audio.Rate)
		}
	})

	t.Run("oneshot FunASR plain-pass loop cut increments failed_chunks and keeps text", func(t *testing.T) {
		root := writeFakeCLI(t, oneshotLoopScript)
		r, _ := rig2020(t, &fakeSource{n: audio.Rate})
		r.c.ASR = asr.FunASR{Root: root}
		sink := &partialSink{fakeDeliverer: &fakeDeliverer{front: "iPhone 键盘"}}
		id, err := r.c.StartStream(&fakeSource{n: audio.Rate}, sink, "keyboard")
		if err != nil {
			t.Fatal(err)
		}
		if !r.c.StopFrom("keyboard", id) {
			t.Fatal("stop failed")
		}
		r.wait(t)
		sink.mu.Lock()
		failed := fmt.Sprint(sink.failed)
		sink.mu.Unlock()
		if got := sink.got(); got != "iPhone 键盘|oneshot before loop" || failed != "[1]" {
			t.Fatalf("got=%q failed=%s, want failed=[1]", got, failed)
		}
	})
}
