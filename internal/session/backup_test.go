package session

import (
	"context"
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

// noise is n samples of a live input's room noise, about -65 dBFS.
func noise(n int) []int16 { return tone(n, 2) }

// speech is n samples of a voice over room noise: 300 ms of tone at amp
// (peak amp·16) in every 500 ms.
func speech(n, amp int) []int16 {
	s := noise(n)
	for i := 0; i < n; i += audio.Rate / 2 {
		copy(s[i:min(i+audio.Rate*3/10, n)], tone(audio.Rate*3/10, amp))
	}
	return s
}

// words is the fake ASR's answer: "main" for a stretch of the main track's
// voice (peak up to 16000), "backup" for the backup's (above it).
func words(s []int16) string {
	var out []string
	for i := 0; i+audio.Block <= len(s); i += audio.Block {
		w := "backup"
		switch p := peak(s[i : i+audio.Block]); {
		case p < 100:
			continue
		case p <= 16000:
			w = "main"
		}
		if len(out) == 0 || out[len(out)-1] != w {
			out = append(out, w)
		}
	}
	return strings.Join(out, " ")
}

// backupRig is a rig on main whose takes record backup beside it, with an
// ASR that answers words; base is its first take's path.
func backupRig(t *testing.T, main *fakeSource, backup func() audio.Source) (r *rig, base string) {
	r, base = rig2020(t, main)
	r.c.NewBackup = func(audio.Source) audio.Source { return backup() }
	r.asr.answer = words
	return r, base
}

// take records one take from tap to tap and waits for its delivery.
func (r *rig) take(t *testing.T) {
	t.Helper()
	r.c.Toggle()
	r.c.Toggle()
	r.wait(t)
}

// line is the take's first record line of kind ev.
func line(base, ev string) store.Event {
	evs, _ := store.Read(base)
	for _, e := range evs {
		if e.Ev == ev {
			return e
		}
	}
	return store.Event{}
}

// backupKept reports whether the take at base left its backup track.
func backupKept(base string) bool {
	_, err := os.Stat(filepath.Join(filepath.Dir(base), store.BackupDir, filepath.Base(base)+".wav"))
	return err == nil
}

func backupOf(s []int16) func() audio.Source {
	return func() audio.Source { return &fakeSource{blocks: [][]int16{s}} }
}

// A Bluetooth input opened cold records zeros while the headset switches
// into call mode. Under audio.BluetoothWarmup that shows no notice, but the
// main track delivered nothing: the words the backup heard then are kept,
// and room noise leaves the main track as it is.
func TestBackupBluetoothWarmup(t *testing.T) {
	for _, c := range []struct {
		name        string
		backup      []int16
		text, audio string
	}{
		{"backup hears room noise", noise(audio.Rate * 6), "main", "main"},
		{"backup hears the voice", speech(audio.Rate*6, 2000), "backup main", "backup"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := backupRig(t, &fakeSource{blocks: [][]int16{make([]int16, audio.Rate*3), tone(audio.Rate*3, 1000)}}, backupOf(c.backup))
			r.c.NewSource = func() audio.Source { return btSource{r.src.clone()} }
			r.take(t)
			if r.del.got() != "telegram|"+c.text || line(base, "text").Audio != c.audio || r.ui.noSignals() != 0 {
				t.Fatalf("delivered %q, want %q; text audio %q, want %q; ui %s", r.del.got(), c.text, line(base, "text").Audio, c.audio, r.ui)
			}
		})
	}
}

// A main track that delivered nothing over the whole take was dead for all
// of it though no notice came on — zeros stopped before audio.DeadAfter, a
// pop as the input opened and zeros after it, a Bluetooth input still
// warming at the stop — and the backup stands in for all of it.
func TestBackupDeadMainWithoutNotice(t *testing.T) {
	for _, c := range []struct {
		name string
		main []int16
		bt   bool
	}{
		{"a wired input of zeros under DeadAfter", make([]int16, audio.Rate*3/2), false},
		{"a Bluetooth input still warming", make([]int16, audio.Rate*4), true},
		{"a pop as the input opens, then zeros under DeadAfter", slices.Concat(tone(audio.Block, 1000), make([]int16, audio.Rate*3/2)), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := backupRig(t, &fakeSource{blocks: [][]int16{c.main}}, backupOf(speech(len(c.main), 2000)))
			if c.bt {
				r.c.NewSource = func() audio.Source { return btSource{r.src.clone()} }
			}
			r.take(t)
			if r.del.got() != "telegram|backup" || line(base, "text").Audio != "backup" || !backupKept(base) || r.ui.noSignals() != 0 {
				t.Fatalf("delivered %q, text audio %q, backup kept %v, ui %s", r.del.got(), line(base, "text").Audio, backupKept(base), r.ui)
			}
		})
	}
}

// bursts is n samples of a quiet voice (peak 320) in runs of on samples,
// each followed by gap samples of gapOf: a gated input.
func bursts(n, on, gap int, gapOf func(int) []int16) []int16 {
	var s []int16
	for len(s) < n {
		s = slices.Concat(s, tone(on, 20), gapOf(gap))
	}
	return s[:n]
}

// A quiet or gated main track whose voice comes in runs shorter than
// audio.HeardAfter between digital silence is never heard as a whole, yet
// its chunks are decoded: without a backup its words are delivered from
// the main track; with one, the backup stands in for the whole take.
func TestGatedMainDecoded(t *testing.T) {
	zeros := func(n int) []int16 { return make([]int16, n) }
	for _, c := range []struct {
		name string
		main []int16
	}{
		{"one short word, then zeros", slices.Concat(tone(audio.Rate/4, 20), zeros(audio.Rate))},
		{"bursts between zeros", bursts(audio.Rate*3, audio.Rate/5, audio.Rate*3/10, zeros)},
		{"bursts between ±1 LSB", bursts(audio.Rate*3, audio.Rate/4, audio.Rate/4, digitalSilence)},
	} {
		t.Run(c.name+", no backup", func(t *testing.T) {
			r, base := rig2020(t, &fakeSource{blocks: [][]int16{c.main}})
			r.asr.answer = words
			r.take(t)
			if r.del.got() != "telegram|main" || line(base, "text").Audio != "main" {
				t.Fatalf("delivered %q, text audio %q", r.del.got(), line(base, "text").Audio)
			}
		})
		t.Run(c.name+", backup", func(t *testing.T) {
			r, base := backupRig(t, &fakeSource{blocks: [][]int16{c.main}}, backupOf(speech(len(c.main), 2000)))
			r.take(t)
			if r.del.got() != "telegram|backup" || line(base, "text").Audio != "backup" || !backupKept(base) {
				t.Fatalf("delivered %q, text audio %q, backup kept %v", r.del.got(), line(base, "text").Audio, backupKept(base))
			}
		})
	}
	t.Run("a chunk of bursts inside a heard take", func(t *testing.T) {
		main := slices.Concat(tone(audio.Rate, 20), bursts(audio.Rate*60, audio.Rate/5, audio.Rate*3/5, zeros), tone(audio.Rate/2, 20))
		r, _ := rig2020(t, &fakeSource{blocks: [][]int16{main}})
		r.asr.answer = words
		var got []Chunk
		r.c.OnChunks = func(_ string, cs []Chunk) { got = cs }
		r.take(t)
		if len(got) < 3 {
			t.Fatalf("%d chunks, want the middle one apart from the ends", len(got))
		}
		for i, ck := range got {
			if ck.Raw != "main" {
				t.Errorf("chunk %d [%v, %v): %q, want main", i+1, ck.Offset, ck.Offset+ck.Length, ck.Raw)
			}
		}
	})
}

// digitalSilence is n samples of ±1 LSB: not zeros, still digital silence.
func digitalSilence(n int) []int16 {
	s := make([]int16, n)
	for i := range s {
		s[i] = int16(i%2*2 - 1)
	}
	return s
}

// A Bluetooth warm-up whose first samples after the zeros are still digital
// silence runs on into the no-signal span: the spans do not overlap, and the
// backup's words stand in for both.
func TestBackupWarmupEndsInDigitalSilence(t *testing.T) {
	r, base := backupRig(t, &fakeSource{blocks: [][]int16{make([]int16, audio.Rate*3), digitalSilence(audio.Block), tone(audio.Rate, 1000)}},
		backupOf(speech(audio.Rate*4+audio.Block, 2000)))
	r.c.NewSource = func() audio.Source { return btSource{r.src.clone()} }
	r.take(t)
	if r.del.got() != "telegram|backup main" || line(base, "text").Audio != "backup" {
		t.Fatalf("delivered %q, text audio %q", r.del.got(), line(base, "text").Audio)
	}
}

// A backup that opens with digital silence holds room noise, not a voice:
// its zeros are no part of the room's floor, so the main track is decoded
// alone.
func TestBackupOpensWithZeros(t *testing.T) {
	bk := slices.Concat(make([]int16, audio.Rate), noise(audio.Rate*5))
	r, base := backupRig(t, &fakeSource{blocks: [][]int16{tone(audio.Rate*3, 1000), make([]int16, audio.Rate*3)}}, backupOf(bk))
	r.asr.answer = func(s []int16) string {
		if p := peak(s); p > 0 && p < 100 {
			return "Hmm." // a model's answer to room noise
		}
		return words(s)
	}
	r.take(t)
	if r.del.got() != "telegram|main" || line(base, "text").Audio != "main" {
		t.Fatalf("delivered %q, text audio %q", r.del.got(), line(base, "text").Audio)
	}
}

// live is a source the test feeds; it stays open until Stop.
type live struct {
	ch   chan []int16
	once sync.Once
}

func newLive() *live                                          { return &live{ch: make(chan []int16, 16)} }
func (l *live) Start(context.Context) (<-chan []int16, error) { return l.ch, nil }
func (l *live) Stop()                                         { l.once.Do(func() { close(l.ch) }) }
func (l *live) Err() error                                    { return nil }

// The tracks are lined up by when each delivered its first block, and the
// backup stands in for a dead span over the same time whichever input
// opened first: a wired backup that opens late, or a Bluetooth main whose
// first block comes after the backup's — the words said before it are the
// backup's alone.
func TestBackupLinesUp(t *testing.T) {
	sec := audio.Rate
	for _, c := range []struct {
		name      string
		mainFirst bool // the main track delivers first, the backup a second later; else the other way round
		main      [][]int16
		backup    []int16
		text      string
	}{
		{"backup opens a second late", true,
			[][]int16{tone(sec, 1000), make([]int16, 3*sec), tone(sec, 1000)},
			slices.Concat(noise(sec/2), speech(sec/2, 1500), noise(3*sec)), "main early main"},
		{"main opens a second late", false,
			[][]int16{make([]int16, 3*sec), tone(sec, 1000)},
			slices.Concat(speech(sec/2, 1500), noise(3*sec), speech(sec/2, 2000), noise(sec)), "early late main"},
	} {
		t.Run(c.name, func(t *testing.T) {
			main, bk := newLive(), newLive()
			r, base := backupRig(t, &fakeSource{}, func() audio.Source { return bk })
			r.c.NewSource = func() audio.Source { return main }
			r.asr.answer = func(s []int16) string { // by peak: the main's tone, the early and the late speech
				var out []string
				for i := 0; i+audio.Block <= len(s); i += audio.Block {
					w := "late"
					switch p := peak(s[i : i+audio.Block]); {
					case p < 100:
						continue
					case p <= 16000:
						w = "main"
					case p <= 24000:
						w = "early"
					}
					if len(out) == 0 || out[len(out)-1] != w {
						out = append(out, w)
					}
				}
				return strings.Join(out, " ")
			}
			r.c.Toggle()
			rest := c.main
			if c.mainFirst {
				main.ch <- rest[0]
				rest = rest[1:]
			} else {
				bk.ch <- c.backup
			}
			time.Sleep(time.Second)
			if c.mainFirst {
				bk.ch <- c.backup
			}
			for _, b := range rest {
				main.ch <- b
			}
			r.c.Toggle()
			r.wait(t)
			if r.del.got() != "telegram|"+c.text || line(base, "text").Audio != "backup" {
				t.Fatalf("delivered %q, want %q; text audio %q", r.del.got(), c.text, line(base, "text").Audio)
			}
		})
	}
}

// A main track that has delivered nothing when the take is stopped (an
// input that never delivered a block) was dead for the whole take: the backup
// stands in for all of it.
func TestBackupMainNeverStarted(t *testing.T) {
	r, base := backupRig(t, &fakeSource{}, backupOf(speech(audio.Rate*3, 2000)))
	r.c.NewSource = func() audio.Source { return newLive() }
	r.c.Toggle()
	r.backupRecording(t)
	r.c.Toggle()
	r.wait(t)
	if r.del.got() != "telegram|backup" || line(base, "text").Audio != "backup" || state(base) != "pasted/" {
		t.Fatalf("delivered %q, text audio %q, state %s", r.del.got(), line(base, "text").Audio, state(base))
	}
}

// slowOpen is a backup whose input takes until opened to start.
type slowOpen struct {
	fakeSource
	opened chan struct{}
}

func (s *slowOpen) Start(ctx context.Context) (<-chan []int16, error) {
	<-s.opened
	return s.fakeSource.Start(ctx)
}

// A main stream that ends on its own stops the take at once, while its
// backup is still opening; the take is decoded once the backup has ended.
func TestStreamEndWhileTheBackupOpens(t *testing.T) {
	opened := make(chan struct{})
	r, base := backupRig(t, &fakeSource{}, func() audio.Source {
		return &slowOpen{fakeSource: fakeSource{blocks: [][]int16{speech(audio.Rate, 2000)}}, opened: opened}
	})
	main := &endable{fakeSource: fakeSource{blocks: [][]int16{tone(audio.Rate*3, 1000)}}}
	r.c.NewSource = func() audio.Source { return main }
	r.c.Toggle()
	main.end(errors.New("Podium Condenser stopped delivering audio"))
	for deadline := time.Now().Add(2 * time.Second); r.c.State() == Recording; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			close(opened)
			t.Fatalf("the take records on while its backup opens; ui %s", r.ui)
		}
	}
	close(opened)
	r.wait(t)
	if st := line(base, "stop"); st.Kind != "stream_end" || r.del.got() != "telegram|main" {
		t.Fatalf("stop line %+v, delivered %q", st, r.del.got())
	}
}

// A backup above -80 dBFS that holds no voice never stands in for a dead
// main track: the main track is decoded, and the backup is kept.
func TestBackupWithoutVoice(t *testing.T) {
	r, base := backupRig(t, &fakeSource{blocks: [][]int16{make([]int16, audio.Rate*3)}}, backupOf(noise(audio.Rate*3)))
	r.take(t)
	if r.del.got() != "" || line(base, "text").Audio != "main" || state(base) != "empty/" || !backupKept(base) {
		t.Fatalf("delivered %q, text audio %q, state %s, backup kept %v", r.del.got(), line(base, "text").Audio, state(base), backupKept(base))
	}
}

// Speech the main track recorded is always delivered; the backup stands in
// for the dead span alone, and only where it holds a voice.
func TestBackupPartlyDeadMain(t *testing.T) {
	zeros := make([]int16, audio.Rate*3)
	for _, c := range []struct {
		name         string
		main, backup []int16
		text, audio  string
	}{
		{"dies mid-take, backup hears room noise", slices.Concat(tone(audio.Rate*3, 1000), zeros), noise(audio.Rate * 6), "main", "main"},
		{"dies mid-take, backup hears the voice", slices.Concat(tone(audio.Rate*3, 1000), zeros), speech(audio.Rate*6, 2000), "main backup", "backup"},
		{"main silent first, live later", slices.Concat(zeros, tone(audio.Rate*3, 1000)), speech(audio.Rate*6, 2000), "backup main", "backup"},
	} {
		t.Run(c.name, func(t *testing.T) {
			half := len(c.main) / 2
			r, base := backupRig(t, &fakeSource{blocks: [][]int16{c.main[:half], c.main[half:]}}, backupOf(c.backup))
			r.take(t)
			if r.del.got() != "telegram|"+c.text || line(base, "text").Audio != c.audio || !backupKept(base) {
				t.Fatalf("delivered %q, want %q; text audio %q, want %q; backup kept %v", r.del.got(), c.text, line(base, "text").Audio, c.audio, backupKept(base))
			}
		})
	}
}

// backupRecording waits until the recording take's backup source records:
// a stop from here on goes through the source, not the flag its opening
// reads.
func (r *rig) backupRecording(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		r.c.mu.Lock()
		var b *backup
		if r.c.rec != nil {
			b = r.c.rec.backup
		}
		r.c.mu.Unlock()
		if b != nil {
			b.mu.Lock()
			on := b.src != nil
			b.mu.Unlock()
			if on {
				return
			}
		}
	}
	t.Fatal("the backup track never recorded")
}

// endable streams its blocks and stays open until Stop, or until end: the
// stream then ends on its own, Err saying why.
type endable struct {
	fakeSource
	err error
}

func (e *endable) end(err error) { e.err = err; e.stopOnce.Do(func() { close(e.ch) }) }
func (e *endable) Err() error    { return e.err }

// When the main stream ends by itself, the take ends at once as
// stream_end with the stream's reason, and its backup stops with it, whether
// or not the backup had started; the backup's audio from past the main
// track's last block is decoded and delivered after it, also when the main
// track delivered less than a take or nothing at all. A re-transcription
// rebuilds the same track from the record.
func TestBackupStreamEnd(t *testing.T) {
	ends := func(why string) func(r *rig, src audio.Source) {
		return func(r *rig, src audio.Source) {
			r.backupRecording(t)
			src.(*endable).end(errors.New(why))
		}
	}
	endsAfter := func(main []int16) func(*rig) audio.Source {
		return func(*rig) audio.Source { return &endable{fakeSource: fakeSource{blocks: [][]int16{main}}} }
	}
	endsLater := endsAfter(tone(audio.Rate*3, 1000))
	for _, c := range []struct {
		name string
		main func(r *rig) audio.Source
		end  func(r *rig, src audio.Source)
		why  string
		text string
	}{
		{"a local input stops while the backup records", endsLater, ends("Podium Condenser stopped delivering audio"),
			"Podium Condenser stopped delivering audio", "main backup"},
		{"a remote box drops while the backup records", endsLater, ends("remote mic micbox: connection reset by peer"),
			"remote mic micbox: connection reset by peer", "main backup"},
		{"cut before the backup opens", func(*rig) audio.Source {
			return &fakeSource{blocks: [][]int16{tone(audio.Rate*3, 1000)}, cut: true}
		}, func(*rig, audio.Source) {}, "stream cut", "main backup"},
		{"the input stops before its first block", endsAfter(nil), ends("Podium Condenser stopped delivering audio"),
			"Podium Condenser stopped delivering audio", "backup"},
		{"the input stops within 0.3 s, never heard", endsAfter(tone(audio.Rate/10, 1000)), ends("Podium Condenser stopped delivering audio"),
			"Podium Condenser stopped delivering audio", "backup"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := backupRig(t, &fakeSource{}, backupOf(speech(audio.Rate*4, 2000)))
			src := c.main(r)
			r.c.NewSource = func() audio.Source { return src }
			r.c.Toggle()
			c.end(r, src)
			r.wait(t)
			if st := line(base, "stop"); st.Kind != "stream_end" || st.Why != c.why {
				t.Fatalf("stop line %+v, want stream_end %q", st, c.why)
			}
			if r.del.got() != "telegram|"+c.text || line(base, "text").Audio != "backup" || !backupKept(base) {
				t.Fatalf("delivered %q, want %q; text audio %q, backup kept %v", r.del.got(), c.text, line(base, "text").Audio, backupKept(base))
			}
			if re, err := r.c.Retranscribe(context.Background(), filepath.Base(base), Engine{Name: "funasr"}); err != nil || re.Raw != c.text || re.Audio != "backup" {
				t.Fatalf("re-transcribed %q from %q, %v; want %q", re.Raw, re.Audio, err, c.text)
			}
		})
	}
}

// A cancelled take's backup is judged as any take's — kept and decoded where
// the main track was dead, for the take's text; removed when the main track
// was live — and the take is never delivered.
func TestBackupCancel(t *testing.T) {
	for _, c := range []struct {
		name  string
		main  []int16
		audio string
		kept  bool
	}{
		{"dead main", make([]int16, audio.Rate*3), "backup", true},
		{"live main", tone(audio.Rate*3, 1000), "main", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := backupRig(t, &fakeSource{blocks: [][]int16{c.main}}, backupOf(speech(audio.Rate*3, 2000)))
			r.c.Toggle()
			r.backupRecording(t)
			r.c.Cancel()
			r.wait(t)
			if r.del.got() != "" || state(base) != "cancelled/" || line(base, "text").Audio != c.audio || backupKept(base) != c.kept {
				t.Fatalf("delivered %q, state %s, text audio %q, backup kept %v", r.del.got(), state(base), line(base, "text").Audio, backupKept(base))
			}
		})
	}
}

// A streaming primary heard the main track's silence: it is aborted, and the
// chunk engine decodes the backup.
func TestBackupAbortsTheStream(t *testing.T) {
	r, base := backupRig(t, &fakeSource{blocks: [][]int16{make([]int16, audio.Rate*3)}}, backupOf(speech(audio.Rate*3, 2000)))
	st := &fakeStreamer{text: "hollow reply"} // what the fake model says to silence
	r.c.Stream, r.c.Engine, r.c.ChunkEngine = st, "doubao", "funasr"
	r.take(t)
	if st.aborted != 1 || r.del.got() != "telegram|backup" || line(base, "text").Engine != "funasr" {
		t.Fatalf("stream aborted %d times, delivered %q, text engine %q", st.aborted, r.del.got(), line(base, "text").Engine)
	}
}

// A take longer than WholeMax decoded from its backup is cut from the
// backup's own first sample — no chunk is empty or longer than the
// chunker's 30 s — and the main track's chunks queued while it recorded are
// not read.
func TestBackupLongTake(t *testing.T) {
	var bk []int16
	for range 8 {
		bk = slices.Concat(bk, speech(audio.Rate*4, 2000), noise(audio.Rate*2))
	}
	r, base := backupRig(t, &fakeSource{blocks: [][]int16{make([]int16, audio.Rate*40)}}, backupOf(bk))
	r.c.WholeMax = 5 * time.Second
	var mu sync.Mutex
	var lens []int
	r.asr.answer = func(s []int16) string {
		mu.Lock()
		lens = append(lens, len(s))
		mu.Unlock()
		if peak(s) == 0 {
			return "hollow reply" // what the fake model says to silence
		}
		return words(s)
	}
	r.take(t)
	mu.Lock()
	defer mu.Unlock()
	if slices.ContainsFunc(lens, func(n int) bool { return n == 0 || n > 30*audio.Rate }) || line(base, "text").Audio != "backup" || !strings.HasPrefix(r.del.got(), "telegram|backup") || strings.Contains(r.del.got(), "hollow") {
		t.Fatalf("chunk lengths %v; text audio %q; delivered %q", lens, line(base, "text").Audio, r.del.got())
	}
}

// A backup that never opens, or ends before the take stops, leaves a
// backup_off line with its reason, and the main track is delivered as usual.
func TestBackupOff(t *testing.T) {
	for _, c := range []struct {
		name   string
		backup *fakeSource
		why    string
	}{
		{"ends early with no reason of its own", &fakeSource{blocks: [][]int16{speech(audio.Rate/2, 2000)}, cut: true}, "stream cut"},
		{"ends early naming its device", &fakeSource{blocks: [][]int16{speech(audio.Rate, 2000)}, cut: true, cutErr: errors.New("Boom Mic stopped delivering audio")},
			"Boom Mic stopped delivering audio"},
		{"refused when opened", &fakeSource{startErr: errors.New("backup Handheld BT is not a wired input")}, "backup Handheld BT is not a wired input"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := backupRig(t, &fakeSource{blocks: [][]int16{tone(audio.Rate*3, 1000)}}, func() audio.Source { return c.backup })
			r.c.Toggle()
			r.c.mu.Lock()
			b := r.c.rec.backup
			r.c.mu.Unlock()
			<-b.done
			r.c.Toggle()
			r.wait(t)
			if off := line(base, "backup_off"); off.Why != c.why || r.del.got() != "telegram|main" {
				t.Fatalf("backup_off %+v, delivered %q", off, r.del.got())
			}
		})
	}
}

// The backup's sample i is the main track's off+i: a dead span takes the
// backup's samples over the same time, and a span open at the end runs to
// the backup's end.
func TestSplice(t *testing.T) {
	sec := audio.Rate
	main := slices.Concat(tone(sec, 1000), make([]int16, 2*sec), tone(sec, 1000))
	bk := speech(4*sec, 2000) // opened 0.5 s into the main track
	out, used := splice(main, bk, sec/2, []span{{sec, 3 * sec}})
	if want := slices.Concat(main[:sec], bk[sec/2:5*sec/2], main[3*sec:]); used != 2*sec || !slices.Equal(out, want) {
		t.Fatalf("closed span: %d samples, %d used", len(out), used)
	}
	out, used = splice(main[:3*sec], bk, sec/2, []span{{sec, -1}})
	if want := slices.Concat(main[:sec], bk[sec/2:]); used != 7*sec/2 || !slices.Equal(out, want) {
		t.Fatalf("open span: %d samples, %d used", len(out), used)
	}
}

func TestBackupRescueCompletenessControlsSubmit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		seconds     int
		backupFails bool
		complete    bool
	}{
		{"complete healthy backup", 3, false, true},
		{"partial backup", 1, false, false},
		{"backup also fails during Stop", 3, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main := &fakeSource{blocks: [][]int16{make([]int16, 3*audio.Rate)}}
			r, base := backupRig(t, main, func() audio.Source {
				bk := &fakeSource{blocks: [][]int16{speech(tc.seconds*audio.Rate, 2000)}}
				if tc.backupFails {
					return &tailFailureSource{fakeSource: bk}
				}
				return bk
			})
			r.c.NewSource = func() audio.Source { return &tailFailureSource{fakeSource: main} }
			r.c.Toggle()
			r.backupRecording(t)
			r.c.Enter()
			r.wait(t)
			want := "telegram|backup"
			if tc.complete {
				want += ";telegram|⏎"
			}
			if got := r.del.got(); got != want {
				t.Fatalf("delivered %q, want %q", got, want)
			}
			if e := line(base, "capture_error"); !strings.Contains(e.Why, "255") {
				t.Fatalf("main failure diagnostic lost: %+v", e)
			}
			evs, err := store.Read(base)
			if err != nil {
				t.Fatal(err)
			}
			state := store.State(evs)
			if (state.Why == "incomplete") == tc.complete {
				t.Fatalf("complete=%v state=%+v", tc.complete, state)
			}
			if tc.complete && strings.Contains(r.ui.String(), "录音不完整") {
				t.Fatal(r.ui.String())
			}
			t.Logf("backup=%d s healthy=%v delivered=%q state=%+v", tc.seconds, !tc.backupFails, r.del.got(), state)
		})
	}
}

func TestSpliceCoverageRequiresEveryDeadSpan(t *testing.T) {
	sec := audio.Rate
	main := make([]int16, 3*sec)
	for _, tc := range []struct {
		name     string
		bk       []int16
		off      int
		dead     []span
		complete bool
	}{
		{"whole healthy track", speech(3*sec, 2000), sec / 100, []span{{0, -1}}, true},
		{"short whole track", speech(sec, 2000), 0, []span{{0, -1}}, false},
		{"missing prefix", speech(3*sec, 2000), sec / 2, []span{{sec / 4, sec}}, false},
		{"missing tail", speech(sec, 2000), 0, []span{{0, sec / 2}, {2 * sec, -1}}, false},
		{"silent span", slices.Concat(speech(sec, 2000), make([]int16, sec)), 0, []span{{0, sec}, {sec, 2 * sec}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, complete := spliceCoverage(main, tc.bk, tc.off, tc.dead)
			if complete != tc.complete {
				t.Fatalf("complete=%v want=%v", complete, tc.complete)
			}
		})
	}
}

// With KeepBackup a take keeps its backup track whatever the main track
// did, and backup/<name>.input.json names the backup's input; the take is
// decoded and delivered as without it. Without KeepBackup the files are as
// before: a live main track leaves no backup track, and no backup input
// record is written. A take too short to keep, whose backup holds no voice,
// keeps neither.
func TestKeepBackup(t *testing.T) {
	zeros := make([]int16, audio.Rate*3)
	podium := audio.TakeInput{Source: "local", Name: "Podium Condenser", UID: "AppleUSBAudioEngine:Podium:Condenser:1", Transport: "usb"}
	for _, c := range []struct {
		name         string
		keep         bool
		main, backup []int16
		text, audio  string
		files        string // backup/, sorted
	}{
		{"on, live main", true, tone(audio.Rate*3, 1000), speech(audio.Rate*3, 2000), "main", "main", "N.input.json,N.wav"},
		{"on, silent main", true, zeros, speech(audio.Rate*3, 2000), "backup", "backup", "N.input.json,N.wav"},
		{"on, too short, no voice on the backup", true, tone(audio.Rate/10, 1000), noise(audio.Rate / 10), "", "", ""},
		{"off, live main", false, tone(audio.Rate*3, 1000), speech(audio.Rate*3, 2000), "main", "main", ""},
		{"off, silent main", false, zeros, speech(audio.Rate*3, 2000), "backup", "backup", "N.wav"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, base := backupRig(t, &fakeSource{blocks: [][]int16{c.main}}, func() audio.Source {
				return described{&fakeSource{blocks: [][]int16{c.backup}}, podium}
			})
			r.c.KeepBackup = func() bool { return c.keep }
			r.c.Toggle()
			r.backupRecording(t)
			r.c.Toggle()
			r.wait(t)
			want := ""
			if c.text != "" {
				want = "telegram|" + c.text
			}
			if r.del.got() != want || line(base, "text").Audio != c.audio {
				t.Fatalf("delivered %q, text audio %q; want %q, %q", r.del.got(), line(base, "text").Audio, want, c.audio)
			}
			name := filepath.Base(base)
			if got, want := files(t, filepath.Join(r.dir, store.BackupDir)), strings.ReplaceAll(c.files, "N", name); got != want {
				t.Fatalf("backup/ holds %q, want %q", got, want)
			}
			if !strings.Contains(c.files, "input.json") {
				return
			}
			in, err := store.LoadInput(filepath.Join(r.dir, store.BackupDir, name))
			if err != nil || in != podium {
				t.Fatalf("backup input %+v, %v; want %+v", in, err, podium)
			}
			if bk, err := audio.ReadWAV(filepath.Join(r.dir, store.BackupDir, name+".wav")); err != nil || len(bk) != len(c.backup) {
				t.Fatalf("backup track %d samples, %v; want %d", len(bk), err, len(c.backup))
			}
		})
	}
}

type describedSource struct {
	audio.Source
	in audio.TakeInput
}

func (d describedSource) Input() audio.TakeInput { return d.in }

// When the main mic delivers digital silence and a backup mic is recording,
// the overlay view names both the main and backup devices while recording,
// switches to the backup device while transcribing, records the backup device
// on backup_on, and alerts after delivery that the backup mic was used.
func TestBackupVisibilityAndAlert(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Podium Condenser", UID: "podium-uid", Transport: "usb"}
	sd := audio.TakeInput{Source: "local", Name: "Boom Mic", UID: "boom-uid", Transport: "usb"}
	main := newLive()
	bk := newLive()
	r, base := backupRig(t, &fakeSource{}, func() audio.Source {
		return describedSource{bk, sd}
	})
	r.c.NewSource = func() audio.Source { return describedSource{main, rx} }

	r.c.Toggle()
	// Feed backup first so backup_on arrives before no_signal.
	bk.ch <- speech(audio.Rate, 2000)
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, b, _ := r.c.RecordingDevice(); b == sd.Name {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("backup device never appeared in RecordingDevice")
		}
	}
	// Feed digital silence past DeadAfter on main.
	main.ch <- make([]int16, audio.Rate*3)
	bk.ch <- speech(audio.Rate*2, 2000)
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		dev, b, ns := r.c.RecordingDevice()
		if dev == rx.Name && b == sd.Name && ns {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("RecordingDevice = (%q, %q, %v), want (%q, %q, true)", dev, b, ns, rx.Name, sd.Name)
		}
	}
	r.c.Toggle()
	r.wait(t)

	if on := line(base, "backup_on"); on.Source != sd.Name {
		t.Fatalf("backup_on.Source = %q, want %q", on.Source, sd.Name)
	}
	r.ui.mu.Lock()
	views := slices.Clone(r.ui.views)
	r.ui.mu.Unlock()
	sawNoSigBackup := false
	sawFromBackup := false
	for _, v := range views {
		if v.Quality != nil && v.NoSignal && v.Device == rx.Name && v.BackupDevice == sd.Name {
			sawNoSigBackup = true
		}
		if v.Quality == nil && v.FromBackup && v.Device == sd.Name {
			sawFromBackup = true
		}
	}
	if !sawNoSigBackup {
		t.Fatalf("never saw recording view with NoSignal and BackupDevice=%q", sd.Name)
	}
	if !sawFromBackup {
		t.Fatalf("never saw transcribing view with FromBackup and Device=%q", sd.Name)
	}
	wantNotice := "notice:" + MsgBackupUsed(rx.Name, sd.Name)
	if !strings.Contains(r.ui.String(), wantNotice) {
		t.Fatalf("ui = %s; want %q", r.ui.String(), wantNotice)
	}
}

// A backup input that delivers only digital silence (e.g. denied Microphone
// grant or a hardware-muted backup) is never published as a live backup device
// on the view or menu; a live backup that later goes silent for DeadAfter is
// cleared so the HUD falls back to MsgNoSignal.
func TestBackupSilentNotPublished(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Podium Condenser", UID: "podium-uid", Transport: "usb"}
	sd := audio.TakeInput{Source: "local", Name: "Boom Mic", UID: "boom-uid", Transport: "usb"}
	waitFor := func(t *testing.T, what string, cond func() bool) {
		t.Helper()
		for d := time.Now().Add(2 * time.Second); !cond(); time.Sleep(time.Millisecond) {
			if time.Now().After(d) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}

	t.Run("both microphones silent", func(t *testing.T) {
		main, bk := newLive(), newLive()
		r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, sd} })
		r.c.NewSource = func() audio.Source { return describedSource{main, rx} }

		r.c.Toggle()
		bk.ch <- make([]int16, audio.Rate*4)
		main.ch <- make([]int16, audio.Rate*4)
		waitFor(t, "main no signal", func() bool { _, _, ns := r.c.RecordingDevice(); return ns })

		dev, b, ns := r.c.RecordingDevice()
		if dev != rx.Name || b != "" || !ns {
			t.Fatalf("RecordingDevice = (%q, %q, %v), want (%q, \"\", true)", dev, b, ns, rx.Name)
		}
		r.c.Toggle()
		r.wait(t)

		if state(base) != "empty/" {
			t.Fatalf("state = %s, want empty/", state(base))
		}
		r.ui.mu.Lock()
		views := slices.Clone(r.ui.views)
		r.ui.mu.Unlock()
		for _, v := range views {
			if v.BackupDevice != "" {
				t.Fatalf("silent backup published on view: %+v", v)
			}
		}
	})

	t.Run("single pop then silence never publishes backup", func(t *testing.T) {
		main, bk := newLive(), newLive()
		r, _ := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, sd} })
		r.c.NewSource = func() audio.Source { return describedSource{main, rx} }

		r.c.Toggle()
		bk.ch <- slices.Concat(tone(audio.Block, 1000), make([]int16, audio.Rate*3))
		main.ch <- make([]int16, audio.Rate*3)
		waitFor(t, "main no signal", func() bool { _, _, ns := r.c.RecordingDevice(); return ns })

		if _, b, _ := r.c.RecordingDevice(); b != "" {
			t.Fatalf("pop-only backup published as %q", b)
		}
		r.c.Toggle()
		r.wait(t)
	})

	t.Run("live backup goes silent then recovers", func(t *testing.T) {
		main, bk := newLive(), newLive()
		r, _ := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, sd} })
		r.c.NewSource = func() audio.Source { return describedSource{main, rx} }

		r.c.Toggle()
		bk.ch <- noise(audio.Rate)
		waitFor(t, "backup published", func() bool { _, b, _ := r.c.RecordingDevice(); return b == sd.Name })

		main.ch <- make([]int16, audio.Rate*3)
		waitFor(t, "main no signal", func() bool { _, _, ns := r.c.RecordingDevice(); return ns })

		bk.ch <- make([]int16, audio.Rate*3)
		waitFor(t, "backup cleared on silence", func() bool { _, b, _ := r.c.RecordingDevice(); return b == "" })

		bk.ch <- speech(audio.Rate, 2000)
		waitFor(t, "backup republished on signal back", func() bool { _, b, _ := r.c.RecordingDevice(); return b == sd.Name })

		r.c.Toggle()
		r.wait(t)
	})
}

// A cold Bluetooth take whose warm-up is filled by the backup while the
// headset records the rest of the take must keep naming the headset on the
// transcribing HUD and flash only the warm-up fill — never claiming the
// headset had no signal or that the whole take switched to backup.
func TestBackupBluetoothWarmupDoesNotClaimNoSignal(t *testing.T) {
	pods := audio.TakeInput{Source: "local", Name: "AirPods Pro", UID: "pods-uid", Transport: "blue"}
	boom := audio.TakeInput{Source: "local", Name: "Boom Mic", UID: "boom-uid", Transport: "usb"}
	r, base := backupRig(t, &fakeSource{}, func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{speech(audio.Rate*6, 2000)}}, boom}
	})
	r.c.NewSource = func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{make([]int16, audio.Rate), tone(audio.Rate*5, 1000)}}, pods}
	}
	r.take(t)

	if !strings.HasPrefix(r.del.got(), "telegram|backup main") || line(base, "text").Audio != "backup" {
		t.Fatalf("delivered=%q text.audio=%q", r.del.got(), line(base, "text").Audio)
	}
	if line(base, "no_signal").Ev != "" {
		t.Fatalf("unexpected no_signal event on Bluetooth warm-up")
	}
	r.ui.mu.Lock()
	views := slices.Clone(r.ui.views)
	r.ui.mu.Unlock()
	sawMainTrans := false
	for _, v := range views {
		if v.Quality == nil && !v.Started.IsZero() {
			if v.FromBackup || v.Device == boom.Name {
				t.Fatalf("transcribing view wrongly blamed backup: %+v", v)
			}
			if v.Device == pods.Name {
				sawMainTrans = true
			}
		}
	}
	if !sawMainTrans {
		t.Fatalf("transcribing view never kept main device %q", pods.Name)
	}
	ui := r.ui.String()
	if strings.Contains(ui, MsgBackupUsed(pods.Name, boom.Name)) || strings.Contains(ui, "无信号") || strings.Contains(ui, "no signal") {
		t.Fatalf("Bluetooth warm-up falsely claimed no signal: %s", ui)
	}
	if !strings.Contains(ui, "flash:开头 ") || !strings.Contains(ui, "由 Boom Mic 补齐（AirPods Pro 预热）") {
		t.Fatalf("ui = %s; want warm-up flash naming Boom Mic and AirPods Pro", ui)
	}
}

// A take where the main microphone worked, dropped to digital silence mid-take
// (raising no_signal), and returned reports only the partial fill rather than
// claiming the whole take switched to backup.
func TestBackupPartialMidTakeDropout(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Podium Condenser", UID: "podium-uid", Transport: "usb"}
	sd := audio.TakeInput{Source: "local", Name: "Boom Mic", UID: "boom-uid", Transport: "usb"}
	r, _ := backupRig(t, &fakeSource{}, func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{speech(audio.Rate*7, 2000)}}, sd}
	})
	r.c.NewSource = func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{tone(audio.Rate*2, 1000), make([]int16, audio.Rate*3), tone(audio.Rate*2, 1000)}}, rx}
	}
	r.take(t)

	ui := r.ui.String()
	wantNotice := "notice:" + MsgBackupPartial(rx.Name, sd.Name, 3*time.Second)
	if !strings.Contains(ui, wantNotice) {
		t.Fatalf("ui = %s; want %q", ui, wantNotice)
	}
	if strings.Contains(ui, MsgBackupUsed(rx.Name, sd.Name)) {
		t.Fatalf("partial dropout claimed whole-take switch: %s", ui)
	}
}

type errLiveSource struct {
	*live
	err error
}

func (e errLiveSource) Err() error { return e.err }

// When the main microphone delivers only silence (no capture error) and the
// backup dies midway, Enter follows the pre-existing send rule (captureErr is
// nil) while the overlay alerts truthfully that audio is missing and the
// backup was lost — without saying "not sent" or claiming a clean switch.
func TestBackupLostMidwayAlertsMissingWithoutChangingSend(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Rx", UID: "rx-uid", Transport: "usb"}
	sd := audio.TakeInput{Source: "local", Name: "Studio", UID: "sd-uid", Transport: "usb"}
	main := newLive()
	bk := errLiveSource{live: newLive(), err: errors.New("Studio: device stopped delivering audio")}
	r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, sd} })
	r.c.NewSource = func() audio.Source { return describedSource{main, rx} }

	r.c.Toggle()
	bk.ch <- speech(audio.Rate*2, 2000)
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, b, _ := r.c.RecordingDevice(); b == sd.Name {
			break
		}
		if time.Now().After(d) {
			t.Fatal("backup never published")
		}
	}
	main.ch <- make([]int16, audio.Rate*5)
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, _, ns := r.c.RecordingDevice(); ns {
			break
		}
		if time.Now().After(d) {
			t.Fatal("main never went no-signal")
		}
	}
	bk.Stop()
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, b, _ := r.c.RecordingDevice(); b == "" {
			break
		}
		if time.Now().After(d) {
			t.Fatal("backup never cleared after drop")
		}
	}
	main.ch <- make([]int16, audio.Rate*5)
	r.c.Enter()
	r.wait(t)

	if got := r.del.got(); got != "telegram|backup;telegram|⏎" {
		t.Fatalf("delivered = %q, want pre-existing send rule preserved", got)
	}
	if st := state(base); st != "sent/" {
		t.Fatalf("state = %s, want sent/", st)
	}
	ui := r.ui.String()
	if !strings.Contains(ui, "alert:缺失约 ") || !strings.Contains(ui, "备用麦 Studio 中断") {
		t.Fatalf("ui = %s; want missing-audio + backup-lost alert", ui)
	}
	if strings.Contains(ui, "未发送") || strings.Contains(ui, MsgBackupUsed(rx.Name, sd.Name)) {
		t.Fatalf("unexpected wording in ui: %s", ui)
	}
}

// When the main microphone disconnects mid-take (stream_end) and the backup
// covers the tail or whole take, the overlay alerts that the microphone
// disconnected and recording stopped automatically — never claiming "no signal".
func TestBackupMainUnpluggedAlertsStreamEnd(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Rx", UID: "rx-uid", Transport: "usb"}
	sd := audio.TakeInput{Source: "local", Name: "Studio", UID: "sd-uid", Transport: "usb"}
	for _, tc := range []struct {
		name      string
		mainAudio []int16
		whole     bool
	}{
		{"live then unplugged", tone(audio.Rate*2, 1000), false},
		{"unplugged before audio", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main := errLiveSource{live: newLive(), err: errors.New("Rx: device stopped delivering audio")}
			bk := newLive()
			r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, sd} })
			r.c.NewSource = func() audio.Source { return describedSource{main, rx} }

			r.c.Toggle()
			bk.ch <- speech(audio.Rate*4, 2000)
			for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
				if _, b, _ := r.c.RecordingDevice(); b == sd.Name {
					break
				}
				if time.Now().After(d) {
					t.Fatal("backup never published")
				}
			}
			if len(tc.mainAudio) > 0 {
				main.ch <- tc.mainAudio
			}
			main.Stop()
			r.wait(t)

			if st := line(base, "stop"); st.Kind != "stream_end" {
				t.Fatalf("stop = %+v, want stream_end", st)
			}
			wantAlert := "alert:" + MsgStreamEndBackup(rx.Name, sd.Name, tc.whole)
			ui := r.ui.String()
			if !strings.Contains(ui, wantAlert) {
				t.Fatalf("ui = %s; want %q", ui, wantAlert)
			}
			if strings.Contains(ui, MsgBackupUsed(rx.Name, sd.Name)) {
				t.Fatalf("stream_end emitted MsgBackupUsed: %s", ui)
			}
		})
	}
}

type slowStopLiveSource struct {
	*live
	releaseStop chan struct{}
	stopCalled  chan struct{}
}

func (s *slowStopLiveSource) Stop() {
	select {
	case <-s.stopCalled:
	default:
		close(s.stopCalled)
	}
	<-s.releaseStop
	s.live.Stop()
}

// Stopping a no-signal take must keep NoSignal and BackupDevice on the
// transcribing view during the drain before takeBackup decides (never
// reverting to a calm white dead main mic), and clear BackupDevice while
// keeping NoSignal if takeBackup finds no usable voice on the backup.
func TestBackupDrainKeepsNoSignalAndBackupView(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Podium Condenser", UID: "podium-uid", Transport: "usb"}
	sd := audio.TakeInput{Source: "local", Name: "Boom Mic", UID: "boom-uid", Transport: "usb"}

	t.Run("voiced backup stays amber through drain then switches", func(t *testing.T) {
		main := &slowStopLiveSource{live: newLive(), releaseStop: make(chan struct{}), stopCalled: make(chan struct{})}
		bk := newLive()
		r, _ := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, sd} })
		r.c.NewSource = func() audio.Source { return describedSource{main, rx} }

		r.c.Toggle()
		bk.ch <- speech(audio.Rate*3, 2000)
		main.ch <- make([]int16, audio.Rate*3)
		for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
			if _, b, ns := r.c.RecordingDevice(); b == sd.Name && ns {
				break
			}
			if time.Now().After(d) {
				t.Fatal("never reached NoSignal with backup active")
			}
		}

		r.c.Toggle()
		<-main.stopCalled

		r.ui.mu.Lock()
		mid := slices.Clone(r.ui.views)
		r.ui.mu.Unlock()
		last := mid[len(mid)-1]
		if last.Quality != nil || last.Started.IsZero() || !last.NoSignal || last.BackupDevice != sd.Name || last.Device != rx.Name {
			close(main.releaseStop)
			r.wait(t)
			t.Fatalf("drain view = %+v; want Quality=nil, NoSignal=true, Device=%q, BackupDevice=%q", last, rx.Name, sd.Name)
		}

		close(main.releaseStop)
		r.wait(t)

		r.ui.mu.Lock()
		after := slices.Clone(r.ui.views[len(mid):])
		r.ui.mu.Unlock()
		sawBackup := false
		for _, v := range after {
			if v.Quality == nil && v.FromBackup && v.Device == sd.Name {
				sawBackup = true
			}
		}
		if !sawBackup {
			t.Fatalf("never switched to FromBackup after drain")
		}
	})

	t.Run("unvoiced backup clears BackupDevice and keeps NoSignal while transcribing", func(t *testing.T) {
		main := newLive()
		bk := newLive()
		r, _ := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, sd} })
		r.c.NewSource = func() audio.Source { return describedSource{main, rx} }
		gate := make(chan struct{})
		r.asr.block = gate

		r.c.Toggle()
		bk.ch <- noise(audio.Rate * 3)
		main.ch <- make([]int16, audio.Rate*3)
		for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
			if _, b, ns := r.c.RecordingDevice(); b == sd.Name && ns {
				break
			}
			if time.Now().After(d) {
				t.Fatal("never reached NoSignal with backup active")
			}
		}
		r.c.Toggle()
		for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
			r.ui.mu.Lock()
			v := r.ui.views[len(r.ui.views)-1]
			r.ui.mu.Unlock()
			if v.Quality == nil && !v.Started.IsZero() && v.NoSignal && v.BackupDevice == "" && v.Device == rx.Name {
				break
			}
			if time.Now().After(d) {
				close(gate)
				r.wait(t)
				t.Fatalf("last view = %+v; want NoSignal=true, BackupDevice=\"\", Device=%q", v, rx.Name)
			}
		}
		close(gate)
		r.wait(t)
	})
}

// An undescribed backup source (empty device name) must not pair FromBackup=true
// with the main microphone's name.
func TestBackupUndescribedDoesNotLabelMainAsBackup(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Podium Condenser", UID: "podium-uid", Transport: "usb"}
	r, _ := backupRig(t, &fakeSource{}, backupOf(speech(audio.Rate*3, 2000)))
	r.c.NewSource = func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{make([]int16, audio.Rate*3)}}, rx}
	}
	r.take(t)
	r.ui.mu.Lock()
	views := slices.Clone(r.ui.views)
	r.ui.mu.Unlock()
	for _, v := range views {
		if v.FromBackup && v.Device == rx.Name {
			t.Fatalf("undescribed backup labeled main mic as backup: %+v", v)
		}
	}
}

// When the backup fills a Bluetooth warm-up span and then disconnects later
// while the main microphone records the rest of the take cleanly, nothing is
// missing: Enter must still send and the take must not be marked incomplete.
func TestBackupDiesAfterWarmupStillSends(t *testing.T) {
	pods := audio.TakeInput{Source: "local", Name: "AirPods Pro", UID: "pods-uid", Transport: "blue"}
	boom := audio.TakeInput{Source: "local", Name: "Boom Mic", UID: "boom-uid", Transport: "usb"}
	main := newLive()
	bk := errLiveSource{live: newLive(), err: errors.New("Boom Mic: device stopped delivering audio")}
	r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, boom} })
	r.c.NewSource = func() audio.Source { return describedSource{main, pods} }

	r.c.Toggle()
	bk.ch <- speech(audio.Rate*2, 2000)
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, b, _ := r.c.RecordingDevice(); b == boom.Name {
			break
		}
		if time.Now().After(d) {
			t.Fatal("backup never published")
		}
	}
	main.ch <- make([]int16, audio.Rate)
	main.ch <- tone(audio.Rate*2, 1000)
	bk.Stop()
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, b, _ := r.c.RecordingDevice(); b == "" {
			break
		}
		if time.Now().After(d) {
			t.Fatal("backup never cleared after drop")
		}
	}
	main.ch <- tone(audio.Rate*2, 1000)
	r.c.Enter()
	r.wait(t)

	if got := r.del.got(); !strings.HasSuffix(got, ";telegram|⏎") {
		t.Fatalf("delivered = %q, want Enter submitted", got)
	}
	if st := state(base); st != "sent/" {
		t.Fatalf("state = %s, want sent/", st)
	}
	if sub := line(base, "deliver").Submit; sub != "ok" {
		t.Fatalf("deliver.Submit = %q, want ok", sub)
	}
	if ui := r.ui.String(); strings.Contains(ui, "录音不完整") {
		t.Fatalf("unexpected incomplete alert when warm-up was fully covered: %s", ui)
	}
}

func TestSpanCutShort(t *testing.T) {
	sec := audio.Rate
	main10 := make([]int16, 10*sec)
	for _, tc := range []struct {
		name       string
		main       []int16
		bkLen      int
		off        int
		dead       []span
		endedEarly bool
		want       bool
	}{
		{"dies after 1s warmup covered", main10, 2 * sec, 0, []span{{0, sec}}, true, false},
		{"dies after 1s warmup with +50ms open delay", main10, 2 * sec, sec / 20, []span{{0, sec}}, true, false},
		{"dies midway through 1s warmup", main10, sec / 2, 0, []span{{0, sec}}, true, true},
		{"dies at 2s during 10s silent main", main10, 2 * sec, 0, []span{{0, -1}}, true, true},
		{"dies at 6s after mid-take dropout [2s,5s)", main10, 6 * sec, 0, []span{{2 * sec, 5 * sec}}, true, false},
		{"dies at 3s during mid-take dropout [2s,5s)", main10, 3 * sec, 0, []span{{2 * sec, 5 * sec}}, true, true},
		{"main delivered nothing, backup ended early", nil, 2 * sec, 0, []span{{0, -1}}, true, true},
		{"main delivered nothing, backup stopped with take", nil, 2 * sec, 0, []span{{0, -1}}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, got := spanCutShort(tc.main, make([]int16, tc.bkLen), tc.off, tc.dead, tc.endedEarly); got != tc.want {
				t.Fatalf("spanCutShort = %v, want %v", got, tc.want)
			}
		})
	}
}

// A named backup that dies while the take records must clear BackupDevice on
// the published view as well as RecordingDevice.
func TestBackupDeathClearsDevice(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Podium Condenser", UID: "podium-uid", Transport: "usb"}
	sd := audio.TakeInput{Source: "local", Name: "Boom Mic", UID: "boom-uid", Transport: "usb"}
	main := newLive()
	bk := &endable{fakeSource: fakeSource{blocks: [][]int16{speech(audio.Rate, 2000)}}}
	r, _ := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, sd} })
	r.c.NewSource = func() audio.Source { return describedSource{main, rx} }

	r.c.Toggle()
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, b, _ := r.c.RecordingDevice(); b == sd.Name {
			break
		}
		if time.Now().After(d) {
			t.Fatal("backup never published")
		}
	}
	bk.end(errors.New("Boom Mic stopped delivering audio"))
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, b, _ := r.c.RecordingDevice(); b == "" {
			break
		}
		if time.Now().After(d) {
			t.Fatal("backup never cleared after death")
		}
	}
	r.ui.mu.Lock()
	last := r.ui.views[len(r.ui.views)-1]
	r.ui.mu.Unlock()
	if last.BackupDevice != "" {
		t.Fatalf("view still names dead backup %q", last.BackupDevice)
	}
	main.ch <- tone(audio.Rate, 1000)
	r.c.Toggle()
	r.wait(t)
}

// Failure alerts (captureErr and failed ASR chunks) must win over the
// informational backup-used notice.
func TestBackupIncompleteAlertWinsOverBackupNotice(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Podium Condenser", UID: "podium-uid", Transport: "usb"}
	sd := audio.TakeInput{Source: "local", Name: "Boom Mic", UID: "boom-uid", Transport: "usb"}
	r, _ := backupRig(t, &fakeSource{}, func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{speech(audio.Rate*4, 2000)}}, sd}
	})
	r.c.NewSource = func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{make([]int16, audio.Rate*4)}}, rx}
	}
	r.c.WholeMax = time.Second
	r.c.NewChunker = func() Chunker { return &everyN{n: 2 * audio.Rate} }
	r.asr.fail = map[int]bool{2: true}
	r.take(t)

	ui := r.ui.String()
	if !strings.Contains(ui, "alert:"+MsgIncomplete()) {
		t.Fatalf("ui = %s; want MsgIncomplete alert", ui)
	}
	if strings.Contains(ui, MsgBackupUsed(rx.Name, sd.Name)) {
		t.Fatalf("backup notice shadowed MsgIncomplete: %s", ui)
	}
}

// When the main microphone was heard, backup fills an earlier gap and later
// dies, and main pauses in zeros before returning, Enter still sends (only
// whole-backup loss withholds Enter) while the notice reports the backup loss.
func TestBackupPartialDiesBeforeLaterZeroPauseStillSends(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Rx", UID: "rx-uid", Transport: "usb"}
	sd := audio.TakeInput{Source: "local", Name: "Studio", UID: "sd-uid", Transport: "usb"}
	main := newLive()
	bk := &endable{fakeSource: fakeSource{blocks: [][]int16{speech(audio.Rate*6, 2000)}}}
	r, base := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, sd} })
	r.c.NewSource = func() audio.Source { return describedSource{main, rx} }

	r.c.Toggle()
	main.ch <- tone(audio.Rate, 1000)
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, b, _ := r.c.RecordingDevice(); b == sd.Name {
			break
		}
		if time.Now().After(d) {
			t.Fatal("backup never published")
		}
	}
	main.ch <- make([]int16, audio.Rate*3)
	main.ch <- tone(audio.Rate*3, 1000)
	bk.end(errors.New("Studio stopped delivering audio"))
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, b, _ := r.c.RecordingDevice(); b == "" {
			break
		}
		if time.Now().After(d) {
			t.Fatal("backup never cleared")
		}
	}
	main.ch <- make([]int16, audio.Rate*3)
	main.ch <- tone(audio.Rate*2, 1000)
	r.c.Enter()
	r.wait(t)

	if got := r.del.got(); !strings.HasSuffix(got, ";telegram|⏎") {
		t.Fatalf("delivered = %q, want Enter submitted", got)
	}
	if st := state(base); st != "sent/" {
		t.Fatalf("state = %s, want sent/", st)
	}
	if ui := r.ui.String(); !strings.Contains(ui, "alert:缺失约 ") || !strings.Contains(ui, "备用麦 Studio 中断") {
		t.Fatalf("ui = %s; want alert reporting backup gap/loss", ui)
	}
}

// When a main WAV write fails after a backup-filled warm-up, MsgSaveFailed
// must be alerted first (never cleared or hidden behind the warm-up message),
// without altering the pre-existing send rule.
func TestBackupWriteErrorAlertsSaveFailedFirst(t *testing.T) {
	pods := audio.TakeInput{Source: "local", Name: "AirPods", UID: "pods-uid", Transport: "blue"}
	sd := audio.TakeInput{Source: "local", Name: "Studio", UID: "sd-uid", Transport: "usb"}
	main, bk := newLive(), newLive()
	r, _ := backupRig(t, &fakeSource{}, func() audio.Source { return describedSource{bk, sd} })
	r.c.NewSource = func() audio.Source { return describedSource{main, pods} }

	r.c.Toggle()
	bk.ch <- speech(audio.Rate*6, 2000)
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, b, _ := r.c.RecordingDevice(); b == sd.Name {
			break
		}
		if time.Now().After(d) {
			t.Fatal("backup never published")
		}
	}
	main.ch <- make([]int16, audio.Rate)
	main.ch <- tone(audio.Rate*2, 1000)
	for d := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		r.c.mu.Lock()
		n := 0
		if r.c.rec != nil {
			n = r.c.rec.file.Samples()
		}
		r.c.mu.Unlock()
		if n >= audio.Rate*3 {
			break
		}
		if time.Now().After(d) {
			t.Fatal("main audio never hit disk")
		}
	}
	r.c.mu.Lock()
	f := r.c.rec.file
	r.c.mu.Unlock()
	_ = f.Close()
	main.ch <- tone(audio.Rate*2, 1000)
	r.wait(t)

	ui := r.ui.String()
	if !strings.Contains(ui, "alert:"+MsgSaveFailed()) {
		t.Fatalf("ui = %s; want alert %q", ui, MsgSaveFailed())
	}
	if strings.Contains(ui, "预热") {
		t.Fatalf("warm-up flash hid write_error alert: %s", ui)
	}
}

// A refine note on a warm-up-filled take is combined with the warm-up flash
// into one single flash rather than overwriting it.
func TestBackupWarmupCombinesRefineNote(t *testing.T) {
	pods := audio.TakeInput{Source: "local", Name: "AirPods Pro", UID: "pods-uid", Transport: "blue"}
	boom := audio.TakeInput{Source: "local", Name: "Boom Mic", UID: "boom-uid", Transport: "usb"}
	r, _ := backupRig(t, &fakeSource{}, func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{speech(audio.Rate*6, 2000)}}, boom}
	})
	r.c.NewSource = func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{make([]int16, audio.Rate), tone(audio.Rate*5, 1000)}}, pods}
	}
	r.c.Refine = step(func(_ context.Context, in RefineInput) (string, *store.Event) {
		return in.Text, &store.Event{Ev: "refine", Edits: []store.RefineEdit{{From: "a", To: "b"}}}
	})
	r.take(t)

	ui := r.ui.String()
	if !strings.Contains(ui, "flash:开头 ") || !strings.Contains(ui, " · a → b") {
		t.Fatalf("ui = %s; want single combined warm-up + refine flash", ui)
	}
}

// A fallback input's DeviceNote stays on the view through recording and
// transcribing so the overlay keeps naming the disconnected pinned device.
func TestFallbackDeviceNoteStaysOnView(t *testing.T) {
	note := "Podium Condenser not connected — using Built-in Microphone"
	in := audio.TakeInput{Source: "local", Name: "Built-in Microphone", UID: "BuiltInMicrophoneDevice", Transport: "bltn", Note: note}
	r := newRig(t, &fakeSource{n: audio.Rate}, "hello")
	r.c.NewSource = func() audio.Source { return described{r.src.clone(), in} }
	r.take(t)
	r.ui.mu.Lock()
	views := slices.Clone(r.ui.views)
	r.ui.mu.Unlock()
	sawRec, sawTrans := false, false
	for _, v := range views {
		if v.Quality != nil && v.Device == in.Name && v.DeviceNote == note {
			sawRec = true
		}
		if v.Quality == nil && !v.Started.IsZero() && v.Device == in.Name && v.DeviceNote == note {
			sawTrans = true
		}
	}
	if !sawRec || !sawTrans {
		t.Fatalf("sawRec=%v sawTrans=%v; want both true", sawRec, sawTrans)
	}
}

// What the overlay says of a take the backup rescued is not said once a newer
// take records: it would read as said of that one.
func TestRescueNoticeNotSaidOverANewerTake(t *testing.T) {
	rx := audio.TakeInput{Source: "local", Name: "Rx", UID: "rx", Transport: "usb"}
	sd := audio.TakeInput{Source: "local", Name: "Studio", UID: "sd", Transport: "usb"}
	first := true
	r, _ := backupRig(t, &fakeSource{}, func() audio.Source {
		return describedSource{&fakeSource{blocks: [][]int16{speech(audio.Rate*3, 2000)}}, sd}
	})
	r.c.NewSource = func() audio.Source {
		s := tone(audio.Rate*3, 500)
		if first {
			s, first = make([]int16, audio.Rate*3), false
		}
		return describedSource{&fakeSource{blocks: [][]int16{s}}, rx}
	}
	gate := make(chan struct{})
	r.asr.block = gate
	r.c.Toggle()
	r.backupRecording(t)
	r.c.Toggle()
	r.c.Toggle() // the next take
	close(gate)
	for d := time.Now().Add(2 * time.Second); r.del.got() == "" && time.Now().Before(d); {
		time.Sleep(time.Millisecond)
	}
	r.c.Toggle()
	r.wait(t)
	if got := r.del.got(); got != "telegram|backup;telegram|main" {
		t.Fatalf("delivered %q", got)
	}
	if ui := r.ui.String(); strings.Contains(ui, MsgBackupUsed("Rx", "Studio")) {
		t.Fatalf("the first take's notice came over the second: %s", ui)
	}
}

// A disk that is full and a chunk that failed are both said: the text lacks
// something, and the recording cannot be saved.
func TestFullDiskAndFailedChunkAreBothSaid(t *testing.T) {
	src := newLive()
	r, _ := rig2020(t, &fakeSource{}, "one", "two", "three")
	r.c.NewSource = func() audio.Source { return src }
	r.c.WholeMax = 0
	r.c.NewChunker = func() Chunker { return &everyN{n: audio.Rate} }
	r.asr.fail = map[int]bool{1: true}
	r.c.Toggle()
	r.c.mu.Lock()
	f := r.c.rec.file
	r.c.mu.Unlock()
	_ = f.Close()
	src.ch <- tone(audio.Rate*5/2, 500)
	r.wait(t)
	if ui := r.ui.String(); !strings.Contains(ui, "alert:"+MsgIncomplete()+" · "+MsgSaveFailed()) {
		t.Fatalf("delivered %q, ui %s", r.del.got(), ui)
	}
}
