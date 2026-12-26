package session

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/caoer/mega-asr/internal/audio"
	"github.com/caoer/mega-asr/internal/store"
)

// backup is a take's backup track (Controller.NewBackup), recording beside
// the main track on its own goroutine: opening a second input never delays
// the main track's first block.
type backup struct {
	path string        // <store>/backup/<name>.wav
	done chan struct{} // closed once its stream has drained and its WAV is closed

	mu      sync.Mutex
	src     audio.Source // set once it records
	file    *store.Take  // its WAV, set once it records
	stopped bool         // told to stop with the take

	// written before done is closed
	keep    bool   // Controller.KeepBackup said so as the take started
	device  string // the backup input's display name, when Described
	samples int
	first   time.Time // when its first block arrived
	open    openTrack // leading silence before first sound above audio.DeadLevel
	ended   bool      // stream ended before the take stopped
	why     string    // single-line reason when the backup failed or cut out early
	err     error     // final source/WAV result, read after done closes
}

// span is a stretch [from, to) of the main track's samples in which it
// delivered nothing: the whole take when it was never heard (no run of
// audio.HeardAfter above audio.DeadLevel), however short; a run of digital silence that turned the
// no-signal notice on, from the run's first block; a Bluetooth input's
// warm-up; or the time after its last block when its stream ended on its
// own. to is -1 when it lasted until the main track ended; the backup then
// stands in up to its own end.
type span struct{ from, to int }

// openSpan is dead with a span from from, open at its end: the last span
// runs on instead when it reaches from — a Bluetooth warm-up whose first
// samples are digital silence too. The spans never overlap.
func openSpan(dead []span, from int) []span {
	if n := len(dead); n > 0 && dead[n-1].to >= from {
		dead[n-1].to = -1
		return dead
	}
	return append(dead, span{from: from, to: -1})
}

// endSpans is dead once the main track has ended, total samples long: the
// whole take when it was never heard (no run of audio.HeardAfter above
// audio.DeadLevel) — no block at all, zeros stopped before the notice, a
// pop as the input opened and zeros after it, a Bluetooth input still
// warming — else, when its stream ended on its own (cut), a span after its
// last block unless one is open already.
func endSpans(dead []span, total int, heard, cut bool) []span {
	switch {
	case !heard:
		return []span{{from: 0, to: -1}}
	case cut && (len(dead) == 0 || dead[len(dead)-1].to >= 0):
		return append(dead, span{from: total, to: -1})
	}
	return dead
}

// startBackup opens the take's backup track for its main source src. Why a
// take has no backup, or lost it before the take stopped, is its record's
// backup_off line.
func (c *Controller) startBackup(r *take, src audio.Source) *backup {
	name := filepath.Base(r.base)
	dir := filepath.Join(c.Store.Dir, store.BackupDir)
	b := &backup{path: filepath.Join(dir, name+".wav"), done: make(chan struct{})}
	off := func(why string) {
		log.Printf("session: %s: backup track off: %s", name, why)
		c.note(r, store.Event{Ev: "backup_off", Why: why, AfterS: seconds(time.Since(r.tapAt))})
	}
	go func() {
		defer close(b.done)
		b.keep = c.KeepBackup != nil && c.KeepBackup()
		bs := c.NewBackup(src)
		if bs == nil {
			return
		}
		ch, err := bs.Start(context.Background())
		if err != nil {
			off(err.Error())
			return
		}
		file, err := store.Store{Dir: dir}.Create(name)
		if err != nil {
			off(err.Error())
			bs.Stop()
			for range ch {
			}
			return
		}
		b.mu.Lock()
		b.src, b.file = bs, file
		stopped := b.stopped
		b.mu.Unlock()
		if stopped {
			go bs.Stop()
		}
		from := ""
		if d, ok := bs.(audio.Described); ok {
			in := d.Input()
			b.device = in.DeviceName()
			from = " from " + b.device
			if b.keep {
				if err := (store.Store{Dir: dir}).SaveInput(file.Base(), in); err != nil {
					log.Printf("session: %s: backup input record: %v", name, err)
				}
			}
		}
		var werr error
		var bkMon audio.Monitor
		var bkHearing audio.Hearing
		bkLive := false
		for s := range ch {
			if b.samples == 0 && len(s) > 0 {
				b.first = time.Now()
				log.Printf("session: %s: backup track%s", name, from)
				c.note(r, store.Event{Ev: "backup_on", AfterS: seconds(time.Since(r.tapAt)), Source: b.device})
			}
			if werr = file.Write(s); werr != nil {
				break
			}
			b.samples += len(s)
			b.open.add(s)
			bkMon.Add(s)
			bkHearing.Add(s)
			if b.device != "" {
				live := bkHearing.Heard() && bkMon.Silent() < audio.DeadAfter
				if live != bkLive {
					bkLive = live
					c.mu.Lock()
					if c.rec == r {
						if live {
							r.backupDevice = b.device
						} else {
							r.backupDevice = ""
						}
						c.updateLocked()
					}
					c.mu.Unlock()
				}
			}
		}
		cerr := file.Close()
		if cerr != nil {
			log.Printf("session: close %s: %v", b.path, cerr)
		}
		b.mu.Lock()
		ended := !b.stopped
		b.mu.Unlock()
		b.ended = ended
		if ended || (werr != nil && !r.interrupted.Load()) {
			c.mu.Lock()
			if c.rec == r {
				r.backupDevice = ""
				c.updateLocked()
			}
			c.mu.Unlock()
		}
		switch {
		case werr != nil && r.interrupted.Load(): // Interrupt closed the WAV and wrote the take's last lines
		case werr != nil:
			b.why = werr.Error()
			off(b.why)
		case ended: // before the take stopped
			why := MsgStreamCut()
			if err := bs.Err(); err != nil {
				why = err.Error()
			}
			b.why = why
			off(why)
		}
		bs.Stop()
		for range ch {
		}
		b.err = errors.Join(werr, cerr, bs.Err())
		if ended {
			b.err = errors.Join(b.err, errors.New(MsgStreamCut()))
		}
		if b.why == "" && b.err != nil {
			b.why = b.err.Error()
		}
	}()
	return b
}

// stop ends the backup track with its take; safe on nil and more than once.
func (b *backup) stop() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return
	}
	b.stopped = true
	if b.src != nil {
		go b.src.Stop()
	}
}

// closeFile patches the backup WAV's header to the samples written and
// closes it (Interrupt); safe on nil and more than once.
func (b *backup) closeFile() {
	if b == nil {
		return
	}
	b.mu.Lock()
	f := b.file
	b.mu.Unlock()
	if f != nil {
		f.Close()
	}
}

// takeBackup runs once the main track has ended, total samples long, with
// dead the spans in which it delivered nothing. It waits for the backup
// track, which is stopping, and removes it when the main track had no such
// span, unless the take keeps its backup (Controller.KeepBackup) and both
// tracks hold audio and the take is long enough to keep. Where the backup holds a voice over a span, it queues the main track
// with the backup's audio in that span's place and reports true, however
// little the main track delivered; the main track's chunks already queued
// are left to the ASR and not read. A cancelled take is judged the same
// way, for its kept text.
func (c *Controller) takeBackup(r *take, total int, dead []span, mainHeard, hadNoSignal bool) bool {
	b := r.backup
	if b == nil {
		return false
	}
	<-b.done
	name := filepath.Base(r.base)
	remove := func() {
		if err := removeBackup(b.path); err != nil {
			log.Printf("session: %s: %v", name, err)
		}
	}
	clearBackupDevice := func() {
		c.mu.Lock()
		if r.backupDevice != "" {
			r.backupDevice = ""
			c.updateLocked()
		}
		c.mu.Unlock()
	}
	if len(dead) == 0 || b.samples == 0 {
		clearBackupDevice()
		if !b.keep || b.samples == 0 || audio.TooShort(total) {
			remove()
		}
		return false
	}
	bk, err := audio.ReadWAV(b.path)
	var main []int16
	if err == nil {
		main, err = audio.ReadWAV(r.base + ".wav")
	}
	if err != nil {
		clearBackupDevice()
		log.Printf("session: %s: backup track: %v", name, err)
		return false
	}
	// The tracks line up by their first blocks' arrival, to within a block:
	// a Bluetooth main can deliver its first a second or more after the
	// backup's. A main track that delivered nothing leaves the backup alone.
	off := 0
	if !r.first.IsZero() {
		off = int(b.first.Sub(r.first) * audio.Rate / time.Second)
	}
	s, used, complete := spliceCoverage(main, bk, off, dead)
	if used == 0 {
		clearBackupDevice()
		if audio.TooShort(total) { // the take is not kept, nor its backup
			remove()
			return false
		}
		log.Printf("session: %s: main track dead in %d spans; no voice on the backup track there, kept at %s", name, len(dead), b.path)
		return false
	}
	log.Printf("session: %s: main track dead in %d spans; decoding %.2f s of the backup track %s in their place", name, len(dead), float64(used)/audio.Rate, b.path)
	c.mu.Lock()
	r.fromBackup = true
	r.backupWhole = !mainHeard
	r.backupHadNoSignal = hadNoSignal
	r.backupUsed = samplesDuration(used)
	if b.device != "" {
		r.backupDevice = b.device
	}
	c.updateLocked()
	c.mu.Unlock()
	r.backupComplete = complete && b.err == nil
	r.backupErr = b.err
	r.backupWhy = b.why
	if b.err != nil {
		r.backupMissing, r.backupCutShort = spanCutShort(main, bk, off, dead, b.ended)
	}
	if len(r.chunks) > 0 { // queued while it streamed; their files go with them
		old, dir := r.chunks, r.dir
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			for _, ck := range old {
				<-ck.done
			}
			os.RemoveAll(dir)
		}()
		r.chunks, r.dir = nil, r.dir+"-backup"
	}
	r.chunker = c.newChunker() // cut the spliced track from its own first sample
	c.cut(r, s, false)
	return true
}

// firstSound is when the backup track's first block above audio.DeadLevel
// arrived relative to recAt, or -1 if it never had sound. Read after <-b.done.
func (b *backup) firstSound(recAt time.Time) time.Duration {
	if b == nil || b.first.IsZero() {
		return -1
	}
	return b.open.firstSound(b.first, recAt)
}

// removeBackup removes the backup track at path, backup/<name>.wav, and
// the record of its input beside it, when they exist.
func removeBackup(path string) error {
	var errs []error
	for _, p := range []string{path, strings.TrimSuffix(path, ".wav") + ".input.json"} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// splice is the main track with each dead span in which the backup holds a
// voice (audio.Voiced over the whole backup's floor) replaced by the
// backup's samples over the same time; the backup's sample i is the main
// track's off+i, and a span from the main track's first sample takes the
// backup from its own first, recorded before the main track's when off is
// below 0. used counts the backup's samples taken; with 0, out is main.
func splice(main, bk []int16, off int, dead []span) (out []int16, used int) {
	out, used, _ = spliceCoverage(main, bk, off, dead)
	return out, used
}

// spanCutShort reports whether a backup that failed or ended early fell short
// of any dead span's end, and how much audio across those spans was not covered.
func spanCutShort(main, bk []int16, off int, dead []span, endedEarly bool) (time.Duration, bool) {
	bkEnd := off + len(bk)
	var miss int
	cut := false
	for _, d := range dead {
		if d.to < 0 {
			if len(main) == 0 {
				return 0, endedEarly
			}
			if bkEnd < len(main) {
				miss += len(main) - max(bkEnd, d.from)
				cut = true
			}
		} else if bkEnd < d.to {
			miss += d.to - max(bkEnd, d.from)
			cut = true
		}
	}
	return samplesDuration(miss), cut
}

// spliceCoverage also reports whether the backup covers every dead span.
// A voiced but clipped portion is useful text, but cannot establish a complete take.
func spliceCoverage(main, bk []int16, off int, dead []span) (out []int16, used int, complete bool) {
	floor := audio.Floor(bk)
	at := 0 // main's samples up to here are in out
	complete = true
	for _, d := range dead {
		to := d.to
		if to < 0 {
			to = max(len(main), off+len(bk))
		}
		lo, hi := min(max(d.from-off, 0), len(bk)), min(max(to-off, 0), len(bk))
		if d.from == 0 {
			lo = 0
		}
		need := to - d.from
		if d.from == 0 && d.to < 0 {
			need = len(main) // the whole backup aligns from its own first sample
		}
		if hi-lo < need || off+len(bk) < d.from {
			complete = false
		}
		if need == 0 && lo == hi {
			continue
		}
		if lo >= hi || !audio.Voiced(bk[lo:hi], floor) {
			complete = false
			continue
		}
		out = append(out, main[at:min(d.from, len(main))]...)
		out = append(out, bk[lo:hi]...)
		at = min(to, len(main))
		used += hi - lo
	}
	if used == 0 {
		return main, 0, false
	}
	return append(out, main[at:]...), used, complete
}
