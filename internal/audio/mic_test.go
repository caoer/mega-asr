package audio

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// The inputs the tests choose among. None is the system default until a
// case makes it so with sysDefault.
var (
	podium   = inputDev{uid: "podium-condenser", name: "Podium Condenser", channels: 1, transport: "usb "}
	internal = inputDev{uid: "builtin-mic", name: "Built-in Microphone", channels: 1, transport: "bltn"}
	stage    = inputDev{uid: "stage-interface", name: "Stage Interface", channels: 4, transport: "usb "}
	handheld = inputDev{uid: "handheld-bt", name: "Handheld BT", channels: 1, transport: "blue"}
	boom     = inputDev{uid: "boom-mic", name: "Boom Mic", channels: 1, transport: "usb "}
)

func sysDefault(d inputDev) inputDev {
	d.def = true
	return d
}

// Each row is one outcome of pickInput: the default input, the pinned one
// when present, a fallback in its order of preference with the note that
// names the absent input (by pin, else by UID), or an error.
func TestPickInput(t *testing.T) {
	const none = ""
	for i, c := range []struct {
		uid, pin  string
		lidClosed bool
		devs      []inputDev
		want      string // UID, or the error
		note      string
	}{
		{podium.uid, none, false, []inputDev{handheld}, "podium-condenser not connected — no wired mic", none},
		{podium.uid, podium.name, true, []inputDev{internal, sysDefault(boom), stage}, boom.uid, "Podium Condenser not connected — using Boom Mic"},
		{none, none, false, []inputDev{boom, sysDefault(stage), handheld}, stage.uid, none},
		{podium.uid, podium.name, false, []inputDev{stage, podium}, podium.uid, none},
		{podium.uid, podium.name, false, []inputDev{stage, boom}, stage.uid, "Podium Condenser not connected — using Stage Interface"},
		{"default", none, true, []inputDev{boom, internal}, "no input device", none},
		{podium.uid, none, false, []inputDev{handheld, internal, sysDefault(stage)}, internal.uid, "podium-condenser not connected — using Built-in Microphone"},
	} {
		d, note, err := pickInput(c.uid, c.pin, c.devs, c.lidClosed)
		got := d.uid
		if err != nil {
			got = err.Error()
		}
		if got != c.want || note != c.note {
			t.Errorf("row %d: %q note %q, want %q note %q", i, got, note, c.want, c.note)
		}
	}
}

// pickBackup over one fixed set of wired inputs, varying what is asked for,
// which input is the main one and the lid; then the built-in as the last
// resort.
func TestPickBackup(t *testing.T) {
	devs := []inputDev{boom, internal, stage}
	for i, c := range []struct {
		uid, main string
		lidClosed bool
		want      string // UID, or the error
	}{
		{BackupAuto, stage.uid, false, boom.uid},
		{internal.uid, stage.uid, true, "backup Built-in Microphone is not a wired input"},
		{BackupAuto, boom.uid, true, stage.uid},
		{podium.uid, stage.uid, false, "backup podium-condenser not connected"},
		{boom.uid, boom.uid, false, "backup Boom Mic is the main input"},
		{internal.uid, boom.uid, false, internal.uid},
	} {
		d, err := pickBackup(c.uid, c.main, devs, c.lidClosed)
		got := d.uid
		if err != nil {
			got = err.Error()
		}
		if got != c.want {
			t.Errorf("row %d: %q, want %q", i, got, c.want)
		}
	}
	rest := []inputDev{stage, internal}
	if d, err := pickBackup(BackupAuto, stage.uid, rest, false); err != nil || d.uid != internal.uid {
		t.Errorf("only the built-in is left: %q, %v", d.uid, err)
	}
	if _, err := pickBackup(BackupAuto, stage.uid, rest, true); err == nil || err.Error() != "no wired input beside the main one for a backup" {
		t.Errorf("only a closed lid's built-in is left: %v", err)
	}
}

// Only a main Bluetooth input with a warm window is held; a backup never
// touches the hold, whatever it is.
func TestWarmFor(t *testing.T) {
	if got := warmFor(true, time.Minute, handheld); got != warmLeave {
		t.Errorf("Bluetooth backup: %v, want warmLeave", got)
	}
	if got := warmFor(false, 90*time.Second, podium); got != warmDrop {
		t.Errorf("wired main: %v, want warmDrop", got)
	}
	if got := warmFor(false, 45*time.Second, handheld); got != warmHold {
		t.Errorf("Bluetooth main: %v, want warmHold", got)
	}
	if got := warmFor(false, 0, handheld); got != warmDrop {
		t.Errorf("Bluetooth main, no warm window: %v, want warmDrop", got)
	}
}

func TestWired(t *testing.T) {
	for tr, want := range map[string]bool{
		"bltn": true, "usb ": true, "thun": true, "hdmi": true, "pci ": true, "ccwd": true,
		"blue": false, "blea": false, "virt": false, "grup": false, "fgrp": false, "airp": false, "ccwl": false,
	} {
		if got := (inputDev{transport: tr}).wired(); got != want {
			t.Errorf("%q wired %v, want %v", tr, got, want)
		}
	}
}

func TestMonoOf(t *testing.T) {
	// Two buffers: a stereo stream (channels 1, 2) and a mono one (channel 3).
	bufs := []ioBuf{
		{ch: 2, s: []float32{0.1, 0.3, 0.2, 0.4}},
		{ch: 1, s: []float32{0.6, 0.9}},
	}
	for _, c := range []struct {
		channel int
		want    []float32
	}{
		{0, []float32{(0.1 + 0.3 + 0.6) / 3, (0.2 + 0.4 + 0.9) / 3}},
		{1, []float32{0.1, 0.2}},
		{2, []float32{0.3, 0.4}},
		{3, []float32{0.6, 0.9}},
	} {
		got := monoOf(bufs, c.channel)
		if len(got) != len(c.want) {
			t.Fatalf("channel %d: %v, want %v", c.channel, got, c.want)
		}
		for i := range got {
			if d := got[i] - c.want[i]; d > 1e-6 || d < -1e-6 {
				t.Fatalf("channel %d: %v, want %v", c.channel, got, c.want)
			}
		}
	}
	// A short buffer bounds the block.
	if got := monoOf([]ioBuf{{ch: 1, s: []float32{1, 1, 1}}, {ch: 1, s: []float32{1}}}, 0); len(got) != 1 {
		t.Fatalf("frames %d, want 1", len(got))
	}
}

// A channel is 0 (the mix) or one of the device's own, counted from 1.
func TestCheckChannel(t *testing.T) {
	if err := checkChannel(stage, 4); err != nil {
		t.Errorf("the last of four: %v", err)
	}
	if err := checkChannel(podium, 0); err != nil {
		t.Errorf("the mix: %v", err)
	}
	for d, want := range map[int]string{
		5:  "Stage Interface has channels 1..4, not 5",
		-3: "Stage Interface has channels 1..4, not -3",
	} {
		if err := checkChannel(stage, d); err == nil || err.Error() != want {
			t.Errorf("channel %d: %v, want %q", d, err, want)
		}
	}
	if err := checkChannel(podium, 2); err == nil || err.Error() != "Podium Condenser has channels 1..1, not 2" {
		t.Errorf("a mono input's second channel: %v", err)
	}
}

// pumpRun drives a micPump over raw and returns what it delivered and the
// error it halted with.
func pumpRun(t *testing.T, feed func(raw chan<- []float32), first, stall time.Duration) ([]int16, error) {
	t.Helper()
	raw := make(chan []float32, 16)
	out := make(chan []int16, 64)
	var halted error
	halts := 0
	p := micPump{name: boom.name, raw: raw, out: out, rs: newResampler(Rate), first: first, stall: stall,
		halt: func(err error) {
			halts++
			halted = err
			close(raw)
		}}
	go p.run()
	go feed(raw)
	var got []int16
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s, ok := <-out:
			if !ok {
				if halts > 1 {
					t.Fatalf("halted %d times", halts)
				}
				return got, halted
			}
			got = append(got, s...)
		case <-deadline:
			t.Fatal("the pump never closed its output")
		}
	}
}

func TestMicPumpStall(t *testing.T) {
	want := "Boom Mic stopped delivering audio"
	// No first block within its allowance.
	if _, err := pumpRun(t, func(chan<- []float32) {}, 30*time.Millisecond, time.Hour); err == nil || err.Error() != want {
		t.Fatalf("no first block: err %v, want %q", err, want)
	}
	// Blocks, then nothing for the stall window.
	got, err := pumpRun(t, func(raw chan<- []float32) {
		for range 5 {
			raw <- make([]float32, 320)
		}
	}, time.Hour, 50*time.Millisecond)
	if err == nil || err.Error() != want {
		t.Fatalf("stall: err %v, want %q", err, want)
	}
	if len(got) == 0 {
		t.Fatal("the blocks before the stall were not delivered")
	}
}

func TestMicPumpDrainsOnClose(t *testing.T) {
	block := make([]float32, 320)
	for i := range block {
		block[i] = 0.5
	}
	raw := make(chan []float32, 16)
	out := make(chan []int16, 64)
	p := micPump{name: "x", raw: raw, out: out, rs: newResampler(Rate), first: time.Hour, stall: time.Hour,
		halt: func(error) { t.Error("halted on a clean close") }}
	for range 10 {
		raw <- block
	}
	close(raw)
	p.run()
	var got []int16
	for s := range out {
		got = append(got, s...)
	}
	// All but the resampler's half-kernel of lookahead arrives, at the level fed.
	if len(got) < 3000 || !slices.Contains(got, toInt16(0.5)) {
		t.Fatalf("delivered %d samples", len(got))
	}
}

func TestDeviceWatchIgnoresBlockedConsumer(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	halted := make(chan error, 1)
	go watchInput(done, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, func() (time.Duration, bool) { return time.Second, true }, func() error { return nil }, func(err error) { halted <- err })
	select {
	case err := <-halted:
		if err == nil {
			t.Fatal("missing device stall")
		}
	case <-time.After(time.Second):
		t.Fatal("blocked consumer hid device stall")
	}
}

func TestDeviceWatchStopsOnRateChange(t *testing.T) {
	done := make(chan struct{})
	defer close(done)
	halted := make(chan error, 1)
	go watchInput(done, time.Millisecond, time.Second, time.Second, func() (time.Duration, bool) { return 0, true }, func() error { return fmt.Errorf("sample rate changed") }, func(err error) { halted <- err })
	select {
	case err := <-halted:
		if err == nil {
			t.Fatal("missing format error")
		}
	case <-time.After(time.Second):
		t.Fatal("format change not checked")
	}
}

func TestEffectiveTailBluetoothFloor(t *testing.T) {
	wired := inputDev{transport: "bltn"}
	btClassic := inputDev{transport: "blue"}
	btLE := inputDev{transport: "blea"}
	if got := effectiveTail(300*time.Millisecond, wired); got != 300*time.Millisecond {
		t.Fatalf("wired tail = %v, want 300ms", got)
	}
	if got := effectiveTail(300*time.Millisecond, btClassic); got != BluetoothTail {
		t.Fatalf("bt classic tail = %v, want %v", got, BluetoothTail)
	}
	if got := effectiveTail(300*time.Millisecond, btLE); got != BluetoothTail {
		t.Fatalf("bt LE tail = %v, want %v", got, BluetoothTail)
	}
	if got := effectiveTail(0, btClassic); got != 0 {
		t.Fatalf("zero tail = %v, want 0", got)
	}
	if got := effectiveTail(time.Second, btClassic); got != time.Second {
		t.Fatalf("explicit longer tail = %v, want 1s", got)
	}
}

func TestSampleJumpTracker(t *testing.T) {
	tr := sampleJumpTracker{rate: 48000}
	// Normal consecutive 512-frame callbacks: no skips.
	tr.observe(1000, 512)
	tr.observe(1512, 512)
	tr.observe(2024, 512)
	if n, d := tr.lost(); n != 0 || d != 0 {
		t.Fatalf("monotonic callbacks: got (%d, %v), want (0, 0)", n, d)
	}

	// Skip 1 cycle (512 frames) then 2 cycles (1024 frames) -> 1536 frames @ 48 kHz = 32 ms.
	tr.observe(3048, 512) // expected 2536 -> jump 512
	tr.observe(4584, 512) // expected 3560 -> jump 1024
	if n, d := tr.lost(); n != 2 || d != 32*time.Millisecond {
		t.Fatalf("after two jumps: got (%d, %v), want (2, 32ms)", n, d)
	}

	// Clock reset (negative jump) and huge jump (> MicStall+1s) are ignored.
	tr.observe(100, 512)
	tr.observe(100+512+48000*10, 512)
	if n, d := tr.lost(); n != 2 || d != 32*time.Millisecond {
		t.Fatalf("after reset/huge jump: got (%d, %v), want (2, 32ms)", n, d)
	}

	// Invalid timestamp mid-stream resets continuity instead of causing a false jump.
	tr.observe(-1, 512)
	tr.observe(999999, 512)
	if n, d := tr.lost(); n != 2 || d != 32*time.Millisecond {
		t.Fatalf("after invalid timestamp: got (%d, %v), want (2, 32ms)", n, d)
	}
}

func TestMicBufferFrames(t *testing.T) {
	for _, c := range []struct {
		name               string
		rate               float64
		cur, minF, maxF    uint32
		want               uint32
	}{
		{"48k standard", 48000, 512, 15, 4096, 2048},
		{"44.1k standard", 44100, 512, 15, 4096, 2048},
		{"96k high rate", 96000, 512, 15, 4096, 4096},
		{"16k bluetooth", 16000, 256, 16, 1024, 1024},
		{"16k bluetooth capped at 512", 16000, 256, 16, 512, 512},
		{"never shrink below cur", 48000, 4096, 15, 4096, 4096},
		{"clamped to device max", 48000, 512, 15, 1024, 1024},
		{"no range reported", 48000, 512, 0, 0, 2048},
	} {
		if got := micBufferFrames(c.rate, c.cur, c.minF, c.maxF); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestMicRingMonoWrapAndZeroAllocs(t *testing.T) {
	// Matches monoOf bit-for-bit across all channel selections and multi-buffer layouts.
	bufs := []ioBuf{
		{ch: 2, s: []float32{0.1, 0.3, 0.2, 0.4}},
		{ch: 1, s: []float32{0.6, 0.9}},
	}
	for ch := 0; ch <= 3; ch++ {
		r := newMicRing(8)
		if n := r.writeMono(bufs, ch); n != 2 {
			t.Fatalf("ch %d: frames=%d, want 2", ch, n)
		}
		got := r.drain()
		want := monoOf(bufs, ch)
		if !slices.Equal(got, want) {
			t.Fatalf("ch %d: ring=%v, monoOf=%v", ch, got, want)
		}
	}

	// Wrap-around and overrun accounting.
	r := newMicRing(8)
	b6 := []ioBuf{{ch: 1, s: []float32{1, 2, 3, 4, 5, 6}}}
	r.writeMono(b6, 0)
	if got := r.drain(); !slices.Equal(got, []float32{1, 2, 3, 4, 5, 6}) {
		t.Fatalf("first drain: %v", got)
	}
	// Write 5 samples across the wrap boundary (indices 6,7,0,1,2).
	b5 := []ioBuf{{ch: 1, s: []float32{7, 8, 9, 10, 11}}}
	r.writeMono(b5, 0)
	// Overflow attempt (5+4 > 8) records overrun and preserves unread samples.
	r.writeMono([]ioBuf{{ch: 1, s: []float32{99, 99, 99, 99}}}, 0)
	if r.overruns.Load() != 1 {
		t.Fatalf("overruns=%d, want 1", r.overruns.Load())
	}
	if got := r.drain(); !slices.Equal(got, []float32{7, 8, 9, 10, 11}) {
		t.Fatalf("wrapped drain: %v", got)
	}

	// Zero heap allocations in writeMono on the audio thread.
	big := newMicRing(1 << 14)
	stereo := []ioBuf{{ch: 2, s: make([]float32, 4096)}}
	allocs := testing.AllocsPerRun(100, func() {
		big.writeMono(stereo, 0)
		big.read.Store(big.write.Load())
	})
	if allocs != 0 {
		t.Fatalf("writeMono allocated %.1f allocs/run, want 0", allocs)
	}
}
