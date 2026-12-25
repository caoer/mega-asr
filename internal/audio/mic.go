package audio

import (
	"errors"
	"fmt"
	"time"
)

// ErrMicUnsupported is what Mic.Start returns off macOS.
var ErrMicUnsupported = errors.New("local mic capture needs macOS")

// Mic records one of this Mac's input devices through an IOProc on the
// device itself — no aggregate and no process tap, so macOS asks for the
// Microphone grant only. A pinned device that is not connected falls back
// to a wired input (see pickInput) and Note says so. A device that stops
// calling back for MicStall ends the stream with an error naming it; time it
// leaves out is zeros in the stream, named by Lost (see MicGap).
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

// BluetoothLag is how far a Bluetooth input's sound arrives behind a wired
// input's (140 ms, by the recordings of two headsets beside a
// backup track): the same word lies that much later on its track.
const BluetoothLag = 140 * time.Millisecond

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

// MicGap is how long a hole in a device's stream is before Lost names it.
// Core Audio skips a client's cycles when the Mac is too busy to serve them,
// one or a few of about 10 ms at a time, and a device can pause for longer.
// Every hole is kept in the stream as zeros, so a word stays at the time it
// was said.
const MicGap = 100 * time.Millisecond

// Span is a stretch [From, To) of a stream's samples.
type Span struct{ From, To int }

// Lost is what a device left out of a stream, which holds zeros there: the
// holes over MicGap one by one, and the shorter ones' number and time.
type Lost struct {
	Spans []Span
	Skips int
	Short time.Duration
}

// micBlock is one callback's mono samples, when it came, counted from the
// device's start, and the device's own count of the samples before it, below
// 0 when it gives none.
type micBlock struct {
	at     time.Duration
	sample float64
	s      []float32
}

// micPump resamples a device's mono blocks to Rate and delivers them on
// out, which it closes once raw is closed and drained. Where the device's
// sample count jumps, or no block came for more than MicGap, zeros go out in
// the missing samples' place and lost is told. ended, when set, is when the
// device was closed: the time since its last block is lost too, from MicGap
// on. No block within first, or none for stall after one, halts the device
// with an error naming it; halt closes raw.
type micPump struct {
	name         string
	rate         float64
	raw          <-chan micBlock
	out          chan<- []int16
	rs           *resampler
	first, stall time.Duration
	halt         func(error)
	lost         func(from, to int)
	ended        func() time.Duration
	deviceWatch  bool

	last  *micBlock
	sent  int     // samples delivered on out
	ahead float64 // samples put in by the clock that the sample count may still jump over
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
				if p.ended != nil && p.last != nil {
					if d := p.ended() - p.last.at; d > MicGap {
						p.hole(d.Seconds() * p.rate)
					}
				}
				return
			}
			p.catchUp(b)
			p.send(b.s)
			p.last = &b
			if stalled != nil {
				timer.Reset(p.stall)
			}
		case <-stalled:
			stalled = nil // halt once; what raw still holds drains
			p.halt(fmt.Errorf("%s stopped delivering audio", p.name))
		}
	}
}

// catchUp puts in what the device left out between the last block and b: the
// jump in its sample count, and time over MicGap that the count does not
// show. A callback that ran late shows first as time, then as a jump; ahead
// keeps the second from counting again.
func (p *micPump) catchUp(b micBlock) {
	if p.last == nil {
		return
	}
	if b.at-p.last.at > time.Second {
		p.ahead = 0
	}
	n := 0.0
	if b.sample >= 0 && p.last.sample >= 0 {
		if n = b.sample - p.last.sample - float64(len(p.last.s)); n < 0 || n > MicStall.Seconds()*p.rate {
			n = 0 // the device counts anew
		}
		d := min(n, p.ahead)
		n, p.ahead = n-d, p.ahead-d
	}
	quiet := (b.at-p.last.at).Seconds()*p.rate - float64(len(b.s)) - n
	if quiet > MicGap.Seconds()*p.rate {
		n += quiet
		p.ahead += quiet
	}
	p.hole(n)
}

// hole delivers n missing device samples as zeros.
func (p *micPump) hole(n float64) {
	if n < 1 {
		return
	}
	from := p.sent
	p.send(make([]float32, int(n)))
	if p.lost != nil {
		p.lost(from, p.sent)
	}
}

func (p *micPump) send(b []float32) {
	if s := p.rs.push(b); len(s) > 0 {
		p.sent += len(s)
		p.out <- s
	}
}

// add notes a hole [from, to).
func (l *Lost) add(from, to int) {
	d := time.Duration(to-from) * time.Second / Rate
	if d < MicGap {
		l.Skips++
		l.Short += d
		return
	}
	l.Spans = append(l.Spans, Span{from, to})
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
