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

const (
	backupOpenWait = 500 * time.Millisecond // max wait when the backup input is still opening
	backupWait     = 3 * time.Second        // max wait when a take has a dead stretch
	lateFirstMin   = 200 * time.Millisecond // opening delay / wired silence that wakes backup rescue
)

// firstBlocker is an audio.Source that records when its device callback
// received its first block, independent of channel read or WAV setup delay.
type firstBlocker interface {
	FirstBlock() time.Time
}

func sourceFirstBlock(src audio.Source, fallback time.Time) time.Time {
	if fb, ok := src.(firstBlocker); ok {
		if t := fb.FirstBlock(); !t.IsZero() {
			return t
		}
	}
	return fallback
}

// backup is a take's backup track (Controller.NewBackup), recording beside
// the main track on its own goroutine: opening a second input never delays
// the main track's first block.
type backup struct {
	path    string        // <store>/backup/<name>.wav
	keep    bool          // Controller.KeepBackup said so as the take started (immutable)
	started chan struct{} // closed once bs.Start has returned (or on early exit)
	done    chan struct{} // closed once its stream has drained and its WAV is closed

	startOnce sync.Once

	evMu      sync.Mutex // guards abandoned, finished, and record appends
	abandoned bool       // take no longer uses this backup: write no events, remove any file
	finished  bool       // WAV closed and final event check done

	mu      sync.Mutex
	src     audio.Source // set once it records
	file    *store.Take  // its WAV, set once it records
	stopped bool         // told to stop with the take

	// written before done is closed; read only after <-done
	device  string // the backup input's display name, when Described
	samples int
	first   time.Time // when its first block arrived (callback time when available)
	ended   bool      // stream ended before the take stopped
	why     string    // single-line reason when the backup failed or cut out early
	err     error     // final source/WAV result, read after done closes
}

func (b *backup) markStarted() { b.startOnce.Do(func() { close(b.started) }) }

// abandon tells a backup that its take is done with it: it writes nothing more
// to the take's record and removes any file it created.
func (b *backup) abandon() {
	if b == nil {
		return
	}
	b.evMu.Lock()
	b.abandoned = true
	done := b.finished
	b.evMu.Unlock()
	if done {
		if err := removeBackup(b.path); err != nil {
			log.Printf("session: %s: %v", filepath.Base(b.path), err)
		}
	}
}

func (b *backup) isAbandoned() bool {
	b.evMu.Lock()
	defer b.evMu.Unlock()
	return b.abandoned
}

// wait waits for the backup to drain, at most openLimit while still opening
// and at most totalLimit overall. It reports whether b.done closed in time.
func (b *backup) wait(openLimit, totalLimit time.Duration) bool {
	if b == nil {
		return false
	}
	select {
	case <-b.done:
		return true
	default:
	}
	deadline := time.Now().Add(totalLimit)
	openTimer := time.NewTimer(openLimit)
	defer openTimer.Stop()
	select {
	case <-b.done:
		return true
	case <-b.started:
	case <-openTimer.C:
		return false
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		select {
		case <-b.done:
			return true
		default:
			return false
		}
	}
	drainTimer := time.NewTimer(rem)
	defer drainTimer.Stop()
	select {
	case <-b.done:
		return true
	case <-drainTimer.C:
		return false
	}
}

// span is a stretch [from, to) of the main track's samples in which it
// delivered nothing: the whole take when it was never heard (no run of
// audio.HeardAfter above audio.DeadLevel), however short; a run of digital
// silence that turned the no-signal notice on, from the run's first block; a
// Bluetooth input's warm-up; opening silence or a late first block; or the
// time after its last block when its stream ended on its own. to is -1 when it
// lasted until the main track ended; the backup then stands in up to its own
// end.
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

// trackIntervals returns the stretches of s (starting at first relative to
// window.from) that the track actually recorded: from its first block to its
// last, less its silent stretches — silence from the very first sample on a
// wired input, 2 s or more under audio.DeadLevel (6 s on Bluetooth), or the
// whole track when it was never heard.
func trackIntervals(s []int16, first time.Duration, bt bool) []interval {
	if len(s) == 0 {
		return nil
	}
	nBlocks := len(s) / audio.Block
	if nBlocks == 0 {
		return nil
	}
	var mon audio.Monitor
	var hearing audio.Hearing
	silent := make([]bool, nBlocks)
	for i := range nBlocks {
		b := s[i*audio.Block : (i+1)*audio.Block]
		mon.Add(b)
		hearing.Add(b)
		silent[i] = mon.Silent() > 0
	}
	if !hearing.Heard() {
		return nil
	}
	limit := audio.DeadAfter
	if bt {
		limit = audio.BluetoothWarmup
	}
	end := samplesDuration(len(s))
	var out []interval
	cur := time.Duration(0)
	for i := 0; i < nBlocks; {
		if !silent[i] {
			i++
			continue
		}
		j := i + 1
		for j < nBlocks && silent[j] {
			j++
		}
		from := time.Duration(i) * audio.BlockDuration
		to := time.Duration(j) * audio.BlockDuration
		if j == nBlocks {
			to = end
		}
		if (!bt && i == 0) || to-from >= limit {
			if from > cur {
				out = append(out, interval{from: first + cur, to: first + from})
			}
			cur = to
		}
		i = j
	}
	if end > cur {
		out = append(out, interval{from: first + cur, to: first + end})
	}
	return out
}

// startBackup opens the take's backup track for its main source src. Why a
// take has no backup, or lost it before the take stopped, is its record's
// backup_off line.
func (c *Controller) startBackup(r *take, src audio.Source) *backup {
	name := filepath.Base(r.base)
	dir := filepath.Join(c.Store.Dir, store.BackupDir)
	b := &backup{
		path:    filepath.Join(dir, name+".wav"),
		keep:    c.KeepBackup != nil && c.KeepBackup(),
		started: make(chan struct{}),
		done:    make(chan struct{}),
	}
	note := func(e store.Event) {
		b.evMu.Lock()
		defer b.evMu.Unlock()
		if b.abandoned {
			return
		}
		c.note(r, e)
	}
	off := func(why string) {
		log.Printf("session: %s: backup track off: %s", name, why)
		note(store.Event{Ev: "backup_off", Why: why, AfterS: seconds(time.Since(r.tapAt))})
	}
	go func() {
		defer close(b.done)
		defer b.markStarted()
		bs := c.NewBackup(src)
		if bs == nil {
			return
		}
		ch, err := bs.Start(context.Background())
		b.markStarted()
		if err != nil {
			off(err.Error())
			return
		}
		if b.isAbandoned() {
			bs.Stop()
			for range ch {
			}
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
			if b.keep && !b.isAbandoned() {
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
				b.first = sourceFirstBlock(bs, time.Now())
				log.Printf("session: %s: backup track%s", name, from)
				note(store.Event{Ev: "backup_on", AfterS: seconds(time.Since(r.tapAt)), Source: b.device})
			}
			if werr = file.Write(s); werr != nil {
				break
			}
			b.samples += len(s)
			bkMon.Add(s)
			bkHearing.Add(s)
			if b.device != "" && !b.isAbandoned() {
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
		if (ended || (werr != nil && !r.interrupted.Load())) && !b.isAbandoned() {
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
		b.evMu.Lock()
		abandoned := b.abandoned
		b.finished = true
		b.evMu.Unlock()
		if abandoned {
			if err := removeBackup(b.path); err != nil {
				log.Printf("session: %s: %v", name, err)
			}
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
// dead the spans in which it delivered nothing. A take with no dead stretch
// (needCheck false) does not wait for the backup unless KeepBackup asks to
// keep it. One with a dead stretch waits at most backupWait (backupOpenWait
// while still opening), checks unrecordedGaps over the take's window, and
// where the backup holds a voice over a dead span queues the spliced track
// keeping every sample taken from the backup untrimmed.
func (c *Controller) takeBackup(r *take, total int, dead []span, mainHeard, hadNoSignal, needCheck bool) bool {
	b := r.backup
	name := filepath.Base(r.base)
	clearBackupDevice := func() {
		c.mu.Lock()
		if r.backupDevice != "" {
			r.backupDevice = ""
			c.updateLocked()
		}
		c.mu.Unlock()
	}
	if !needCheck {
		clearBackupDevice()
		if b == nil {
			return false
		}
		if b.keep && !audio.TooShort(total) {
			if !b.wait(backupOpenWait, backupWait) {
				b.abandon()
			}
			return false
		}
		b.abandon()
		return false
	}

	drained := false
	if b != nil {
		drained = b.wait(backupOpenWait, backupWait)
		if !drained {
			b.abandon()
		}
	}
	remove := func() {
		if !drained {
			return
		}
		if err := removeBackup(b.path); err != nil {
			log.Printf("session: %s: %v", name, err)
		}
	}

	main, err := audio.ReadWAV(r.base + ".wav")
	if err != nil {
		clearBackupDevice()
		log.Printf("session: %s: main track: %v", name, err)
		r.wavReadErr = err
		if b != nil && !drained {
			b.abandon()
		}
		return false
	}
	var bk []int16
	if drained && b.samples > 0 {
		bk, err = audio.ReadWAV(b.path)
		if err != nil {
			clearBackupDevice()
			log.Printf("session: %s: backup track: %v", name, err)
			r.wavReadErr = err
			return false
		}
	}

	c.mu.Lock()
	stopAt, kind := r.stopAt, r.kind
	c.mu.Unlock()
	wall := max(stopAt.Sub(r.recAt), 0)
	var mainStart, mainEnd time.Duration
	if len(main) > 0 {
		if !r.first.IsZero() {
			mainStart = r.first.Sub(r.recAt)
		}
		mainEnd = mainStart + samplesDuration(len(main))
	}
	var bkStart, bkEnd time.Duration
	if len(bk) > 0 {
		if !b.first.IsZero() {
			bkStart = b.first.Sub(r.recAt)
		}
		bkEnd = bkStart + samplesDuration(len(bk))
	}
	windowTo := wall
	if len(main) > 0 {
		windowTo = max(windowTo, mainEnd)
		if kind == "stream_end" {
			windowTo = max(windowTo, bkEnd)
		}
	} else {
		windowTo = max(windowTo, bkEnd)
	}
	mainInts := trackIntervals(main, mainStart, r.bt)
	bkInts := trackIntervals(bk, bkStart, false)
	if !audio.TooShort(total) || len(bk) > 0 || windowTo > openingGapMax {
		r.gaps = unrecordedGaps(interval{from: 0, to: windowTo}, mainInts, bkInts)
	}

	if len(dead) == 0 || len(bk) == 0 {
		clearBackupDevice()
		if drained && (!b.keep || b.samples == 0 || audio.TooShort(total)) {
			remove()
		}
		return false
	}

	// The tracks line up by their first blocks' callback times: a Bluetooth
	// main can deliver its first a second or more after the backup's. A main
	// track that delivered nothing leaves the backup alone.
	off := 0
	if !r.first.IsZero() && !b.first.IsZero() {
		off = int(b.first.Sub(r.first) * audio.Rate / time.Second)
	}
	s, used, keepLo, keepHi, _ := spliceCoverage(main, bk, off, dead)
	bkCoveredToStop := len(r.gaps) == 0 && drained && b.err == nil && !b.ended &&
		len(bkInts) > 0 && bkInts[len(bkInts)-1].to >= windowTo-otherGapMin
	if used == 0 {
		clearBackupDevice()
		r.backupComplete = bkCoveredToStop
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
	r.backupComplete = bkCoveredToStop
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
	c.cutKeep(r, s, false, keepLo, keepHi)
	return true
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
	out, used, _, _, _ = spliceCoverage(main, bk, off, dead)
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

// spliceCoverage also reports the sample range [keepLo, keepHi) in out taken
// from the backup (so whole-take trimming preserves rescued speech) and
// whether the backup covers every dead span.
func spliceCoverage(main, bk []int16, off int, dead []span) (out []int16, used, keepLo, keepHi int, complete bool) {
	floor := audio.Floor(bk)
	at := 0 // main's samples up to here are in out
	keepLo = -1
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
		s0 := len(out)
		out = append(out, bk[lo:hi]...)
		s1 := len(out)
		if keepLo < 0 || s0 < keepLo {
			keepLo = s0
		}
		if s1 > keepHi {
			keepHi = s1
		}
		at = min(to, len(main))
		used += hi - lo
	}
	if used == 0 {
		return main, 0, 0, 0, false
	}
	return append(out, main[at:]...), used, keepLo, keepHi, complete
}
