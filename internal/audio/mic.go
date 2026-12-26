package audio

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"
)

// ErrMicUnsupported is what Mic.Start returns off macOS.
var ErrMicUnsupported = errors.New("local mic capture needs macOS")

// Mic records one of this Mac's input devices through an IOProc on the
// device itself — no aggregate and no process tap, so macOS asks for the
// Microphone grant only. A pinned device that is not connected falls back
// to a wired input (see pickInput) and Note says so. A device that stops
// calling back for MicStall ends the stream with an error naming it.
type Mic struct {
	UID string // input device UID; "" or "default" is the system default input
	// Name is the pinned device's display name, for the note when it is not
	// connected; empty names it by UID.
	Name    string
	Channel int           // 0 mixes every channel to mono; n records channel n alone, 1-based as XVF
	Tail    time.Duration // kept streaming after Stop: the last syllable is in flight
	// Warm keeps a Bluetooth input's device running this long after the
	// take ends (see holdWarm on macOS), so the next take on it starts at
	// once; 0 closes it with the take.
	Warm time.Duration
	// Backup makes this Mic a take's backup track, opened beside the main
	// input: UID is capture.backup ("auto" or an input's UID) and Not the
	// UID of the input the main track opened; pickBackup chooses. A backup
	// never touches the main input's warm hold.
	Backup bool
	Not    string

	micState // per-OS
}

// MicStall is how long a device may stop calling back before the stream
// ends; the first block gets micFirstBlock, since a Bluetooth headset
// switches profile before it delivers.
const (
	MicStall      = 2 * time.Second
	micFirstBlock = 5 * time.Second
)

// BluetoothWarmup bounds the digital silence a Bluetooth input opened cold
// may deliver before the voice: macOS moves the headset to its call profile
// only when an input opens, and that switch is not instant. Silence past the
// bound counts as no signal.
const BluetoothWarmup = 6 * time.Second

// BluetoothTail is the minimum post-stop tail kept for a Bluetooth input
// when Mic.Tail is positive: measured AirPods Pro uplink lag reaches ~300 ms
// (p90), so 300 ms alone clips the final syllable on Bluetooth routes.
const BluetoothTail = 650 * time.Millisecond

// micBufferTargetFrames48k is the per-process Core Audio IO buffer size
// requested at 48 kHz (42.67 ms per cycle, 4x the default 512-frame 10.67 ms
// cycle). Scaled proportionally for other sample rates and clamped to the
// device's kAudioDevicePropertyBufferFrameSizeRange.
const micBufferTargetFrames48k = 2048

// micBufferFrames computes the per-process buffer frame size to request for a
// device running at rate Hz, given its current size cur and supported range
// [minF, maxF] (0 when unknown). It picks the nearest power of two in 256..4096
// to ~42.67 ms (2048 at 44.1/48 kHz, 1024 at 24 kHz, 512 at 16 kHz, 256 at
// 8 kHz, 4096 at 96 kHz), clamped to [minF, maxF], so rate drops (e.g. 48->16
// kHz) do not lock in an oversized buffer.
func micBufferFrames(rate float64, cur, minF, maxF uint32) uint32 {
	if rate <= 0 {
		return cur
	}
	want := uint32(math.Round(rate * (float64(micBufferTargetFrames48k) / 48000.0)))
	p := uint32(256)
	for p*2 <= want && p < 4096 {
		p <<= 1
	}
	if p < 4096 && want > p && (want-p) > (p*2-want) {
		p <<= 1
	}
	target := p
	if minF > 0 && target < minF {
		target = minF
	}
	if maxF > 0 && target > maxF {
		target = maxF
	}
	return target
}

func effectiveTail(tail time.Duration, d inputDev) time.Duration {
	if tail > 0 && d.bluetooth() && tail < BluetoothTail {
		return BluetoothTail
	}
	return tail
}

// inputDev is an input device as Mic chooses among them.
type inputDev struct {
	id        uint32
	uid       string
	name      string
	channels  int
	transport string // kAudioDevicePropertyTransportType as its four chars: "bltn", "usb ", "blue"…
	def       bool   // the system default input
}

// builtIn is the Mac's own microphone.
func (d inputDev) builtIn() bool { return d.transport == "bltn" }

// bluetooth is a Bluetooth (Classic or LE) input: opening it switches the
// headset into call mode.
func (d inputDev) bluetooth() bool { return d.transport == "blue" || d.transport == "blea" }

// wired is an input a fallback may open: not Bluetooth (opening a headset's
// mic switches it into call mode), not wireless (AirPlay, an iPhone over
// Continuity), not virtual or an aggregate (another app's device).
func (d inputDev) wired() bool {
	switch d.transport {
	case "blue", "blea", "airp", "ccwl", "virt", "grup", "fgrp":
		return false
	}
	return true
}

// pickInput chooses the device for uid among devs: the default for "" or
// "default"; the one with that UID when connected; else, with a note naming
// both (pin names the absent device; empty uses the UID), the first of: the
// built-in input unless the lid is closed (Apple silicon then disconnects it
// and it delivers zeros while still listed), the default if it is wired, the
// first other wired input.
func pickInput(uid, pin string, devs []inputDev, lidClosed bool) (inputDev, string, error) {
	find := func(ok func(inputDev) bool) (inputDev, bool) {
		for _, d := range devs {
			if ok(d) {
				return d, true
			}
		}
		return inputDev{}, false
	}
	if uid == "" || uid == "default" {
		if d, ok := find(func(d inputDev) bool { return d.def }); ok {
			return d, "", nil
		}
		return inputDev{}, "", errors.New("no input device")
	}
	if d, ok := find(func(d inputDev) bool { return d.uid == uid }); ok {
		return d, "", nil
	}
	if pin == "" {
		pin = uid
	}
	usable := func(d inputDev) bool { return d.wired() && !(lidClosed && d.builtIn()) }
	for _, ok := range []func(inputDev) bool{
		func(d inputDev) bool { return d.builtIn() && usable(d) },
		func(d inputDev) bool { return d.def && usable(d) },
		usable,
	} {
		if d, found := find(ok); found {
			return d, fmt.Sprintf("%s not connected — using %s", pin, d.name), nil
		}
	}
	return inputDev{}, "", fmt.Errorf("%s not connected — no wired mic", pin)
}

// BackupAuto is capture.backup's value that lets pickBackup choose.
const BackupAuto = "auto"

// pickBackup chooses a take's backup input among devs. It is never the main
// input (UID not), never an input that is not wired (a Bluetooth headset
// would switch into call mode, an iPhone over Continuity is not at the
// desk), and never the built-in of a closed lid, which delivers zeros. uid
// "auto" takes the first such input other than the built-in, else the
// built-in; another uid is that input alone, and an error when it is absent
// or not allowed.
func pickBackup(uid, not string, devs []inputDev, lidClosed bool) (inputDev, error) {
	ok := func(d inputDev) bool { return d.uid != not && d.wired() && !(lidClosed && d.builtIn()) }
	if uid != BackupAuto {
		for _, d := range devs {
			switch {
			case d.uid != uid:
			case ok(d):
				return d, nil
			case d.uid == not:
				return inputDev{}, fmt.Errorf("backup %s is the main input", d.name)
			default:
				return inputDev{}, fmt.Errorf("backup %s is not a wired input", d.name)
			}
		}
		return inputDev{}, fmt.Errorf("backup %s not connected", uid)
	}
	for _, want := range []func(inputDev) bool{
		func(d inputDev) bool { return ok(d) && !d.builtIn() },
		ok,
	} {
		for _, d := range devs {
			if want(d) {
				return d, nil
			}
		}
	}
	return inputDev{}, errors.New("no wired input beside the main one for a backup")
}

// warmAct is what a Mic's Start does with the warm Bluetooth input.
type warmAct int

const (
	warmDrop  warmAct = iota // let the held device go: this take is on another input
	warmHold                 // hold this take's Bluetooth input warm
	warmLeave                // a backup track: the hold is the main input's
)

// warmFor is Start's warmAct for input d.
func warmFor(backup bool, warm time.Duration, d inputDev) warmAct {
	switch {
	case backup:
		return warmLeave
	case warm > 0 && d.bluetooth():
		return warmHold
	}
	return warmDrop
}

func checkChannel(d inputDev, ch int) error {
	if ch < 0 || ch > d.channels {
		return fmt.Errorf("%s has channels 1..%d, not %d", d.name, d.channels, ch)
	}
	return nil
}

// ioBuf is one AudioBuffer of an IOProc's input: ch interleaved channels.
type ioBuf struct {
	ch int
	s  []float32
}

// monoOf makes one mono block of bufs, whose channels are numbered across
// the buffers in order from 1: channel 0 averages them all, n takes channel
// n alone. The shortest buffer bounds the block.
func monoOf(bufs []ioBuf, channel int) []float32 {
	frames := -1
	total := 0
	for _, b := range bufs {
		if n := len(b.s) / b.ch; frames < 0 || n < frames {
			frames = n
		}
		total += b.ch
	}
	if frames <= 0 {
		return nil
	}
	out := make([]float32, frames)
	if channel > 0 {
		for _, b := range bufs {
			if channel > b.ch {
				channel -= b.ch
				continue
			}
			for i := range out {
				out[i] = b.s[i*b.ch+channel-1]
			}
			return out
		}
		return out
	}
	for _, b := range bufs {
		for i := range out {
			for c := range b.ch {
				out[i] += b.s[i*b.ch+c]
			}
		}
	}
	for i := range out {
		out[i] /= float32(total)
	}
	return out
}

// sampleJumpTracker counts audio lost on Core Audio's input path: jumps in
// mSampleTime across consecutive callbacks and blocks dropped when micRing
// overruns. Only the single IO thread calls observe / observeDropped; lost
// may be called concurrently.
type sampleJumpTracker struct {
	rate       float64
	havePrev   bool
	prevSample float64
	prevFrames int
	skips      atomic.Int64
	samples    atomic.Int64
}

// maxSampleJumpDuration bounds plausible sample-time jumps (filtering clock
// resets/wrap glitches while still counting multi-second freezes past MicStall).
const maxSampleJumpDuration = 60 * time.Second

func (t *sampleJumpTracker) observe(sample float64, frames int) {
	if sample < 0 || frames <= 0 {
		t.havePrev = false
		return
	}
	if t.havePrev {
		jump := sample - t.prevSample - float64(t.prevFrames)
		maxJump := maxSampleJumpDuration.Seconds() * t.rate
		if jump >= 1 && (t.rate <= 0 || jump <= maxJump) {
			t.skips.Add(1)
			t.samples.Add(int64(math.Round(jump)))
		}
	}
	t.prevSample = sample
	t.prevFrames = frames
	t.havePrev = true
}

// observeDropped records a callback whose frames were dropped because micRing
// was full, plus any preceding HAL sample-time jump.
func (t *sampleJumpTracker) observeDropped(sample float64, frames int) {
	if frames <= 0 {
		return
	}
	if sample >= 0 {
		t.observe(sample, frames)
	} else {
		t.havePrev = false
	}
	t.skips.Add(1)
	t.samples.Add(int64(frames))
}

func (t *sampleJumpTracker) lost() (int, time.Duration) {
	n := int(t.skips.Load())
	if n == 0 || t.rate <= 0 {
		return 0, 0
	}
	samples := t.samples.Load()
	return n, time.Duration(math.Round(float64(samples) / t.rate * float64(time.Second)))
}

// micRingCap is the SPSC ring buffer capacity in device-rate mono samples
// (power of two: 524,288 float32s ≈ 2 MiB ≈ 10.9 s at 48 kHz).
const micRingCap = 1 << 19

// micRing is a single-producer, single-consumer ring buffer of mono float32
// samples between Core Audio's IO thread (micProc) and the Go pump goroutine.
// writeMono itself allocates nothing and takes no locks, keeping micProc's own
// Go body free of channel-mutex and slice-allocation pressure; purego's
// callback trampoline still enters the Go runtime, which the ~43 ms IO buffer
// absorbs.
type micRing struct {
	buf      []float32
	mask     uint64
	write    atomic.Uint64
	read     atomic.Uint64
	closed   atomic.Bool
	overruns atomic.Int64
}

func newMicRing(capPow2 int) *micRing {
	return &micRing{
		buf:  make([]float32, capPow2),
		mask: uint64(capPow2 - 1),
	}
}

// writeMono downmixes bufs (selecting 1-based channel, or averaging all when
// channel == 0) directly into the ring buffer without allocating. It returns
// the number of frames in the input (0 if empty) and whether the block was
// dropped due to a full ring.
func (r *micRing) writeMono(bufs []ioBuf, channel int) (frames int, dropped bool) {
	frames = -1
	total := 0
	for _, b := range bufs {
		if b.ch <= 0 {
			return 0, false
		}
		if n := len(b.s) / b.ch; frames < 0 || n < frames {
			frames = n
		}
		total += b.ch
	}
	if frames <= 0 {
		return 0, false
	}
	w := r.write.Load()
	rd := r.read.Load()
	if (w-rd)+uint64(frames) > uint64(len(r.buf)) {
		r.overruns.Add(1)
		return frames, true
	}
	mask := r.mask
	buf := r.buf
	if channel > 0 {
		ch := channel
		for _, b := range bufs {
			if ch > b.ch {
				ch -= b.ch
				continue
			}
			off := ch - 1
			for i := range frames {
				buf[(w+uint64(i))&mask] = b.s[i*b.ch+off]
			}
			r.write.Store(w + uint64(frames))
			return frames, false
		}
		for i := range frames {
			buf[(w+uint64(i))&mask] = 0
		}
		r.write.Store(w + uint64(frames))
		return frames, false
	}
	totalF := float32(total)
	if len(bufs) == 1 {
		b := bufs[0]
		if b.ch == 1 {
			for i := range frames {
				buf[(w+uint64(i))&mask] = b.s[i]
			}
		} else {
			for i := range frames {
				var acc float32
				base := i * b.ch
				for c := range b.ch {
					acc += b.s[base+c]
				}
				buf[(w+uint64(i))&mask] = acc / totalF
			}
		}
		r.write.Store(w + uint64(frames))
		return frames, false
	}
	for bi, b := range bufs {
		for i := range frames {
			var acc float32
			base := i * b.ch
			for c := range b.ch {
				acc += b.s[base+c]
			}
			pos := (w + uint64(i)) & mask
			if bi == 0 {
				buf[pos] = acc
			} else {
				buf[pos] += acc
			}
		}
	}
	for i := range frames {
		buf[(w+uint64(i))&mask] /= totalF
	}
	r.write.Store(w + uint64(frames))
	return frames, false
}

// drain copies all currently available samples out of the ring and advances
// the read cursor. Returns nil when empty.
func (r *micRing) drain() []float32 {
	rd := r.read.Load()
	w := r.write.Load()
	n := w - rd
	if n == 0 {
		return nil
	}
	out := make([]float32, n)
	start := rd & r.mask
	first := min(n, uint64(len(r.buf))-start)
	copy(out[:first], r.buf[start:start+first])
	if first < n {
		copy(out[first:], r.buf[:n-first])
	}
	r.read.Store(w)
	return out
}

func (r *micRing) close() { r.closed.Store(true) }

// micPump resamples a device's mono blocks to Rate and delivers them on
// out, which it closes once raw is closed and drained. No block within
// first, or none for stall after one, halts the device with an error naming
// it; halt closes raw.
type micPump struct {
	name         string
	raw          <-chan []float32
	out          chan<- []int16
	rs           *resampler
	first, stall time.Duration
	halt         func(error)
	deviceWatch  bool
}

func (p *micPump) run() {
	defer close(p.out)
	timer := time.NewTimer(p.first)
	defer timer.Stop()
	stalled := timer.C
	if p.deviceWatch {
		stalled = nil
	}
	for {
		select {
		case b, ok := <-p.raw:
			if !ok {
				return
			}
			if s := p.rs.push(b); len(s) > 0 {
				p.out <- s
			}
			if stalled != nil {
				timer.Reset(p.stall)
			}
		case <-stalled:
			stalled = nil // halt once; what raw still holds drains
			p.halt(fmt.Errorf("%s stopped delivering audio", p.name))
		}
	}
}

// watchInput checks the device clock independently of a blocked output pump.
func watchInput(done <-chan struct{}, every, first, stall time.Duration, age func() (time.Duration, bool), check func() error, halt func(error)) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			elapsed, heard := age()
			limit := first
			if heard {
				limit = stall
			}
			if elapsed >= limit {
				halt(errors.New("device stopped delivering audio"))
				return
			}
			if err := check(); err != nil {
				halt(err)
				return
			}
		}
	}
}
