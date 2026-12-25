package session

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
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
	ended   bool      // stream ended before the take stopped
	why     string    // single-line reason when the backup failed or cut out early
	err     error     // final source/WAV result, read after done closes
}

// span is a stretch [from, to) of the main track's samples in which it
// delivered nothing (deadTrack). to is -1 when it lasted until the main track
// ended; the backup then stands in up to its own end.
type span struct{ from, to int }

// deadTrack follows where a main track delivers nothing, as its samples come:
//
//   - the whole take while it has never been heard (audio.Hearing);
//   - exact zeros for audio.LostAfter: a live analog path holds none. Past
//     its opening a Bluetooth input's zeros count from audio.DeadAfter only: a
//     headset's noise gate sends them between words;
//   - digital silence that turned the no-signal notice on, from its first
//     block.
//
// What the input left out itself (audio.Lost) and the time after a
// stream that ended on its own are added at the end (spans).
type deadTrack struct {
	bluetooth bool
	warming   bool // a Bluetooth input with no live sample yet
	noSignal  bool // View.NoSignal
	went      bool // it raised no_signal, or its warm-up delivered nothing
	total     int  // samples so far

	mon     audio.Monitor
	hearing audio.Hearing
	zeros   int // the run of zeros up to now
	quiet   int // where the current no-signal stretch began
	dead    []span
}

func newDeadTrack(bluetooth bool) *deadTrack {
	return &deadTrack{bluetooth: bluetooth, warming: bluetooth}
}

const (
	lostSamples = int(audio.LostAfter * audio.Rate / time.Second)
	deadSamples = int(audio.DeadAfter * audio.Rate / time.Second)
)

func (d *deadTrack) add(s []int16) {
	for i, v := range s {
		if i%audio.Block == 0 {
			d.hearing.Add(s[i:min(i+audio.Block, len(s))])
		}
		if v == 0 {
			d.zeros++
			continue
		}
		if at := d.total + i; d.zerosDead(at) {
			d.dead = append(d.dead, span{at - d.zeros, at})
		}
		d.zeros = 0
		if d.warming {
			d.warming = false
			d.went = d.went || d.total > 0
		}
	}
	d.mon.Add(s)
	after := audio.DeadAfter
	if d.warming {
		after = audio.BluetoothWarmup
	}
	silent := d.mon.Silent()
	if on := silent >= after; on != d.noSignal {
		d.noSignal = on
		if on {
			d.went = true
			judged := (d.total + len(s)) / audio.Block // blocks the monitor has judged
			d.quiet = (judged - int(silent/audio.BlockDuration)) * audio.Block
		} else {
			d.dead = append(d.dead, span{d.quiet, d.total})
		}
	}
	d.total += len(s)
}

// zerosDead reports whether the run of zeros that ends at sample at is a dead
// stretch.
func (d *deadTrack) zerosDead(at int) bool {
	if d.bluetooth && at-d.zeros >= audio.MinSamples {
		return d.zeros >= deadSamples
	}
	return d.zeros >= lostSamples
}

// spans is where the ended track delivered nothing, in order, those parted by
// less than audio.HeardAfter of sound joined: an input that flaps, or sends a
// blip as it opens and is silent after it. lost is what the input left out;
// cut says its stream ended on its own.
func (d *deadTrack) spans(lost []audio.Span, cut bool) []span {
	if !d.hearing.Heard() {
		return []span{{0, -1}}
	}
	all := slices.Clone(d.dead)
	for _, l := range lost {
		all = append(all, span{l.From, min(l.To, d.total)})
	}
	if d.noSignal {
		all = append(all, span{d.quiet, -1})
	}
	if d.zerosDead(d.total) {
		all = append(all, span{d.total - d.zeros, -1})
	}
	if cut {
		all = append(all, span{d.total, -1})
	}
	slices.SortFunc(all, func(a, b span) int { return a.from - b.from })
	var out []span
	for _, s := range all {
		n := len(out) - 1
		switch {
		case n < 0 || out[n].to >= 0 && s.from-out[n].to >= audio.MinSamples:
			out = append(out, s)
		case s.to < 0:
			out[n].to = -1
		case out[n].to >= 0:
			out[n].to = max(out[n].to, s.to)
		}
	}
	if len(out) > 0 && out[0].from < audio.MinSamples {
		out[0].from = 0
	}
	return out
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

// backupWait bounds the wait for a stopped backup to drain, and
// backupOpenWait the wait for one still opening, which holds next to nothing
// of the take: a device that hangs never holds a text back.
const (
	backupWait     = 3 * time.Second
	backupOpenWait = 500 * time.Millisecond
)

// drained waits for a stopping backup's end and reports whether it came:
// the fields behind done are to be read only then.
func (b *backup) drained() bool {
	b.mu.Lock()
	wait := backupWait
	if b.src == nil {
		wait = backupOpenWait
	}
	b.mu.Unlock()
	select {
	case <-b.done:
		return true
	case <-time.After(wait):
		return false
	}
}

// takeBackup runs once the main track has ended, total samples long, with
// dead the spans in which it delivered nothing and end where the take was
// stopped, in its samples: past it lies the tail the input keeps streaming
// for. unsaved is what the main track's WAV could not take. With no such span
// the take does not wait for the backup, which is removed once it has ended
// unless the take keeps it (Controller.KeepBackup) and is long enough to
// keep. Else, where the backup holds a voice over a span, it queues the main
// track with the backup's audio in that span's place and reports true,
// however little the main track delivered; the main track's chunks already
// queued are left to the ASR and not read. What neither track recorded is
// r.gaps, with or without a backup. A cancelled take is judged the same way,
// for its kept text.
func (c *Controller) takeBackup(r *take, total, end int, dead []span, mainHeard bool, unsaved []int16) bool {
	b := r.backup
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
	if len(dead) == 0 || b == nil && r.sink != nil { // a phone judges its own track
		if b != nil {
			clearBackupDevice()
			c.wg.Add(1)
			go func() {
				defer c.wg.Done()
				<-b.done
				if !b.keep || b.samples == 0 || audio.TooShort(total) {
					remove()
				}
			}()
		}
		return false
	}
	main, err := audio.ReadWAV(r.base + ".wav")
	if err != nil {
		clearBackupDevice()
		log.Printf("session: %s: main track: %v", name, err)
		return false
	}
	main = append(main, unsaved...)
	var bk []int16
	off, healthy := 0, false
	switch {
	case b == nil:
	case !b.drained():
		log.Printf("session: %s: the backup track did not end in time; going on without it", name)
	case b.samples == 0:
		remove()
	default:
		if bk, err = audio.ReadWAV(b.path); err != nil {
			log.Printf("session: %s: backup track: %v", name, err)
		}
		healthy = err == nil && b.err == nil
		// The tracks line up by their first blocks' arrival, to within a block:
		// a Bluetooth main can deliver its first a second or more after the
		// backup's, and its sound lags. A main track that delivered nothing
		// began when its input opened.
		began := r.first
		if began.IsZero() {
			began = r.recAt
		}
		off = int(b.first.Sub(began) * audio.Rate / time.Second)
		if r.bluetooth {
			off += int(audio.BluetoothLag * audio.Rate / time.Second)
		}
	}
	res := rescue(main, bk, off, dead, end, r.bluetooth)
	if len(main) == 0 && !healthy { // how long he spoke is not known
		res.gaps = append(res.gaps, span{max(off+len(bk), 0), -1})
	}
	if c.OnChunks == nil {
		r.gaps = res.gaps
	}
	// A stretch the main track's samples do not bound, past a stream that
	// failed or of an input that delivered none, is covered by a backup that
	// ran to the stop.
	r.covered = healthy && len(res.gaps) == 0
	if len(r.gaps) > 0 {
		log.Printf("session: %s: on neither track: %v", name, r.gaps)
	}
	if res.used == 0 {
		clearBackupDevice()
		if len(bk) > 0 && audio.TooShort(total) { // the take is not kept, nor its backup
			remove()
			return false
		}
		log.Printf("session: %s: main track dead in %d spans; no voice on the backup track there", name, len(dead))
		return false
	}
	log.Printf("session: %s: main track dead in %d spans; decoding %.2f s of the backup track %s in their place", name, len(dead), float64(res.used)/audio.Rate, b.path)
	c.mu.Lock()
	r.fromBackup = true
	r.backupWhole = !mainHeard
	r.backupWarmup = r.bluetooth && res.opening
	r.backupUsed = samplesDuration(res.used)
	if b.device != "" {
		r.backupDevice = b.device
	}
	c.updateLocked()
	c.mu.Unlock()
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
	c.cut(r, res.out, false)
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

// rescued is what rescue makes of a take's two tracks.
type rescued struct {
	out     []int16 // the main track with the backup standing in; main itself when used is 0
	used    int     // the backup's samples in out
	opening bool    // they stand in for the main track's opening alone
	gaps    []span  // on neither track, in the main track's samples
}

// openingMax is how much of a take's opening may be on no track with nothing
// said to be missing: every input takes a moment to open, and he starts to
// speak once it has.
const openingMax = audio.Rate

// rescue is the main track with each dead span in which the backup holds a
// voice (audio.Voiced over the whole backup's floor) replaced by the backup's
// samples over the same time; the backup's sample i is the main track's
// off+i, and a span from the main track's first sample takes the backup from
// its own first, recorded before the main track's when off is below 0.
//
// A stretch of a dead span up to end where the backup delivered nothing
// either is a gap from audio.LostAfter on. At the opening it is one only
// when a voice is already sounding as the first track sets in, its beginning
// lost, or when it is longer than openingMax, unless a Bluetooth input was
// still warming up, which the overlay shows. Where the backup recorded and
// holds no voice nothing was said: that is no gap.
func rescue(main, bk []int16, off int, dead []span, end int, bluetooth bool) (r rescued) {
	floor := audio.Floor(bk)
	r.opening = true
	at := 0 // main's samples up to here are in out
	for _, d := range dead {
		to := d.to
		if to < 0 {
			to = max(len(main), off+len(bk))
		}
		for _, h := range holes(bk, off, d.from, to) {
			h.to = min(h.to, max(end, d.from))
			n := nothing(main, h.from, h.to)
			if n < lostSamples {
				continue
			}
			if h.from == 0 && (n <= openingMax || bluetooth) && !underway(main, bk, off, h.to) {
				continue
			}
			r.gaps = append(r.gaps, h)
		}
		lo, hi := min(max(d.from-off, 0), len(bk)), min(max(to-off, 0), len(bk))
		if d.from == 0 {
			lo = 0
		}
		if lo >= hi {
			continue
		}
		vlo, vhi := lo, hi
		if hi-lo < 2*lostSamples { // too short to hold a word: judged with what surrounds it
			vlo, vhi = max(lo-audio.VoiceRun*audio.Block, 0), min(hi+audio.VoiceRun*audio.Block, len(bk))
		}
		if !audio.Voiced(bk[vlo:vhi], floor) {
			continue
		}
		if d.from > 0 { // the main track stays before the backup's first sample and past its last
			r.out = append(r.out, main[at:min(off+lo, len(main))]...)
			to = off + hi
		}
		r.out = append(r.out, bk[lo:hi]...)
		at = min(to, len(main))
		r.used += hi - lo
		r.opening = r.opening && d.from == 0
	}
	if r.used == 0 {
		return rescued{out: main, gaps: r.gaps}
	}
	r.out = append(r.out, main[at:]...)
	return r
}

// holes is where in [from, to) of the main track the backup delivered
// nothing: before its first sample, past its last, and its own zeros.
func holes(bk []int16, off, from, to int) (out []span) {
	add := func(a, b int) {
		if a, b = max(a, from), min(b, to); a < b {
			if n := len(out) - 1; n >= 0 && out[n].to == a {
				out[n].to = b
				return
			}
			out = append(out, span{a, b})
		}
	}
	add(from, off)
	for _, z := range zeroRuns(bk) {
		add(off+z.from, off+z.to)
	}
	add(max(off+len(bk), from), to)
	return out
}

// zeroRuns is s's runs of exact zeros that no live input sends.
func zeroRuns(s []int16) (out []span) {
	from := 0
	for i := 0; i <= len(s); i++ {
		if i < len(s) && s[i] == 0 {
			continue
		}
		if i-from >= lostSamples/2 {
			out = append(out, span{from, i})
		}
		from = i + 1
	}
	return out
}

// nothing is how many samples of [from, to) the main track did not deliver:
// its runs of zeros there and what lies past its end.
func nothing(main []int16, from, to int) (n int) {
	if to <= from {
		return 0
	}
	for _, z := range zeroRuns(main[min(from, len(main)):min(to, len(main))]) {
		n += z.to - z.from
	}
	return n + to - max(from, min(to, len(main)))
}

// underway reports whether a voice is already sounding where the first track
// to deliver sets in, at main's sample at: the backup, or the main track
// itself. With neither there, nothing followed.
func underway(main, bk []int16, off, at int) bool {
	const edge = (audio.VoiceRun + 2) * audio.Block // a voice two blocks in had its start recorded
	for _, t := range []struct {
		s  []int16
		at int
	}{{bk, at - off}, {main, at}} {
		if t.at < 0 || t.at+edge > len(t.s) {
			continue
		}
		if w := t.s[t.at : t.at+edge]; !audio.Dead(w) {
			return audio.Voiced(w, audio.Floor(t.s))
		}
	}
	return true
}
