//go:build darwin

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/caoer/mega-asr/internal/audio"
	"github.com/caoer/mega-asr/internal/mac"
	"github.com/caoer/mega-asr/internal/session"
)

func TestOverlayNamesLockedTakeTarget(t *testing.T) {
	u, ov, _ := newTestUI()
	wave := func() []audio.Quality { return nil }
	u.Show(session.View{Quality: wave})
	macLabel := ov.label
	u.Show(session.View{Quality: wave, Target: "Fixture group / Fixture topic"})
	if !strings.Contains(ov.label, "→ Fixture group / Fixture topic") || !strings.Contains(ov.label, "录音键 粘贴") {
		t.Fatalf("locked take label %q", ov.label)
	}
	u.Show(session.View{Quality: wave})
	if ov.label != macLabel {
		t.Fatalf("Mac take label %q, want %q", ov.label, macLabel)
	}
}

func TestOverlayShowsPendingTelegramDelivery(t *testing.T) {
	u, ov, _ := newTestUI()
	u.Show(session.View{Started: time.Now(), Send: true, Delivering: true, Target: "Fixture group / Fixture topic"})
	if !strings.Contains(ov.label, "发送中…") || strings.Contains(ov.label, "已发送") {
		t.Fatal(ov.label)
	}
	u.Flash("已发送 · Fixture group / Fixture topic")
	if ov.label != "已发送 · Fixture group / Fixture topic" {
		t.Fatal(ov.label)
	}
}

// While a take waits on the model step the overlay says so, in place of the
// transcribing label, and that Esc cancels when the take is Esc's; it shows
// the text as recognised and counts the time from the take's stop. A take a
// phone streams waits with no key offered.
func TestOverlaySaysRefining(t *testing.T) {
	u, ov, _ := newTestUI()
	u.Show(session.View{Started: time.Now()})
	if strings.Contains(ov.label, "转译中…") {
		t.Fatal(ov.label)
	}
	stopped := time.Now().Add(-7 * time.Second)
	u.Show(session.View{Started: stopped, Refining: true, EscCancels: true, Live: func() string { return "用海库" }})
	if !strings.HasPrefix(ov.label, "转译中…") || strings.Contains(ov.label, "识别中") || !strings.Contains(ov.label, "Esc 取消") {
		t.Fatal(ov.label)
	}
	if ov.live == nil || ov.live() != "用海库" || !ov.started.Equal(stopped) {
		t.Fatalf("live text %v, stopwatch from %v, want the recognised text and %v", ov.live != nil, ov.started, stopped)
	}
	u.Show(session.View{Started: time.Now(), Refining: true, EscCancels: true, Send: true})
	if !strings.HasPrefix(ov.label, "转译中… → ") || !strings.Contains(ov.label, "Esc 取消") {
		t.Fatal(ov.label)
	}
	u.Show(session.View{Started: time.Now(), Refining: true, Send: true})
	if !strings.HasPrefix(ov.label, "转译中…") || strings.Contains(ov.label, "Esc") || strings.Contains(ov.label, "Enter") {
		t.Fatal(ov.label)
	}
}

// fakeOverlay keeps what the overlay shows: the label, "" once hidden,
// whether a waveform is drawn under it, the device line and warning flag,
// the live text and where the stopwatch counts from.
type fakeOverlay struct {
	label   string
	wave    bool
	dev     string
	devWarn bool
	warming bool
	live    func() string
	started time.Time
}

func (o *fakeOverlay) Show(label string, w mac.Wave) {
	o.label, o.wave, o.dev, o.devWarn, o.warming, o.live = label, w.Quality != nil, w.Device, w.DeviceWarn, w.Warming, w.Live
}
func (o *fakeOverlay) Stopwatch(started time.Time, _ func() time.Duration) { o.started = started }
func (o *fakeOverlay) Hide() {
	o.label, o.wave, o.dev, o.devWarn, o.warming = "", false, "", false, false
}

// fakeClock hands overlayUI timers that fire only when the test says.
type fakeClock struct {
	d []time.Duration
	f []func()
}

func (c *fakeClock) after(d time.Duration, f func()) *time.Timer {
	c.d, c.f = append(c.d, d), append(c.f, f)
	t := time.NewTimer(time.Hour)
	t.Stop()
	return t
}

// expire fires the newest timer, as the time of the message it ends runs out,
// and reports how long that message was meant to last.
func (c *fakeClock) expire(t *testing.T) time.Duration {
	t.Helper()
	if len(c.f) == 0 {
		t.Fatal("no timer running")
	}
	d, f := c.d[len(c.d)-1], c.f[len(c.f)-1]
	f()
	return d
}

func newTestUI() (*overlayUI, *fakeOverlay, *fakeClock) {
	ov, clk := &fakeOverlay{}, &fakeClock{}
	return &overlayUI{ov: ov, after: clk.after}, ov, clk
}

// A record line that cannot be written alerts, and the take's outcome flashes
// in the same call: the alert keeps the label for its 6 s, then the outcome
// has its 1.5 s.
func TestOverlayAlertOutlastsTheOutcome(t *testing.T) {
	u, ov, clk := newTestUI()
	u.Alert(session.MsgRecordFailed())
	u.Flash(session.MsgEmpty())
	if ov.label != session.MsgRecordFailed() {
		t.Fatalf("label %q, want the alert %q", ov.label, session.MsgRecordFailed())
	}
	if d := clk.expire(t); d != 6*time.Second || ov.label != session.MsgEmpty() {
		t.Fatalf("alert lasted %v, then label %q; want 6s, then %q", d, ov.label, session.MsgEmpty())
	}
	if d := clk.expire(t); d != 1500*time.Millisecond || ov.label != "" {
		t.Fatalf("flash lasted %v, then label %q; want 1.5s, then hidden", d, ov.label)
	}
}

// A take's failure stays up while the next take records under it: its
// waveform moves, its device note and a cancel's flash wait; the newest of
// them is shown once the alert is over.
func TestOverlayFlashWaitsForAlert(t *testing.T) {
	u, ov, clk := newTestUI()
	u.Alert(session.MsgUndelivered())
	u.Show(session.View{Started: time.Unix(1577836800, 0), Quality: func() []audio.Quality { return nil }})
	u.Flash("Podium Condenser not connected — using Built-in Microphone")
	u.Flash("已取消 0:04")
	if ov.label != session.MsgUndelivered() || !ov.wave {
		t.Fatalf("label %q, waveform %v; want the alert over the moving waveform", ov.label, ov.wave)
	}
	u.Show(session.View{})
	if clk.expire(t); ov.label != "已取消 0:04" {
		t.Fatalf("after the alert: label %q, want the cancel's flash", ov.label)
	}
}

// A second failure waits its turn and is shown once, however often it comes.
func TestOverlayAlertsTakeTurns(t *testing.T) {
	u, ov, clk := newTestUI()
	u.Alert(session.MsgRecordFailed())
	u.Alert(session.MsgASRFailed())
	u.Alert(session.MsgRecordFailed())
	u.Alert(session.MsgASRFailed())
	for _, want := range []string{session.MsgRecordFailed(), session.MsgASRFailed(), ""} {
		if ov.label != want {
			t.Fatalf("label %q, want %q", ov.label, want)
		}
		if want != "" {
			clk.expire(t)
		}
	}
}

// The no-signal notice is the recording view's label: an alert lies over it
// for its 6 s and a flash for its 1.5 s, and it is back once they end, for as
// long as the input is silent; a live block brings back the recording label.
func TestOverlayNoSignalLastsWhileSilent(t *testing.T) {
	u, ov, clk := newTestUI()
	wave := func() []audio.Quality { return nil }
	u.Show(session.View{Quality: wave})
	u.Alert(session.MsgUndelivered())
	u.Show(session.View{Quality: wave, NoSignal: true})
	if ov.label != session.MsgUndelivered() {
		t.Fatalf("label %q, want the alert over the notice", ov.label)
	}
	if clk.expire(t); ov.label != session.MsgNoSignal() || !ov.wave {
		t.Fatalf("after the alert: label %q, waveform %v; want the notice over the waveform", ov.label, ov.wave)
	}
	u.Flash("已取消 0:04")
	if clk.expire(t); ov.label != session.MsgNoSignal() {
		t.Fatalf("after a flash: label %q, want the notice", ov.label)
	}
	u.Show(session.View{Quality: wave})
	if ov.label == session.MsgNoSignal() || ov.label == "" {
		t.Fatalf("signal back: label %q, want the recording label", ov.label)
	}
}

func TestOverlayShowsRecordingFallbackAndBackupDevice(t *testing.T) {
	u, ov, clk := newTestUI()
	wave := func() []audio.Quality { return nil }

	// Normal recording: crisp non-warning device line.
	u.Show(session.View{Quality: wave, Device: "Podium Condenser"})
	if ov.dev != "麦克风：Podium Condenser" || ov.devWarn {
		t.Fatalf("normal: dev=%q warn=%v", ov.dev, ov.devWarn)
	}

	// Pinned mic absent: amber device line names both active and missing mic.
	u.Show(session.View{Quality: wave, Device: "Built-in Microphone", DeviceNote: "Podium Condenser not connected — using Built-in Microphone"})
	if ov.dev != "麦克风：Built-in Microphone（Podium Condenser 未连接）" || !ov.devWarn {
		t.Fatalf("fallback: dev=%q warn=%v", ov.dev, ov.devWarn)
	}

	// No signal without backup: amber device line + existing MsgNoSignal label.
	u.Show(session.View{Quality: wave, Device: "Podium Condenser", NoSignal: true})
	if ov.dev != "麦克风：Podium Condenser（无信号）" || !ov.devWarn || ov.label != session.MsgNoSignal() {
		t.Fatalf("no-signal alone: dev=%q warn=%v label=%q", ov.dev, ov.devWarn, ov.label)
	}

	// No signal with backup active: amber backup line + backup recording label.
	u.Show(session.View{Quality: wave, Device: "Podium Condenser", BackupDevice: "Boom Mic", NoSignal: true})
	if ov.dev != "备用：Boom Mic（主麦无信号）" || !ov.devWarn || ov.label != session.MsgNoSignalBackup("Podium Condenser", "Boom Mic") {
		t.Fatalf("no-signal backup: dev=%q warn=%v label=%q", ov.dev, ov.devWarn, ov.label)
	}

	// Transcribing after switching to backup: amber backup device stays visible.
	u.Show(session.View{Started: time.Now(), Device: "Boom Mic", FromBackup: true})
	if ov.dev != "备用：Boom Mic" || !ov.devWarn || ov.wave {
		t.Fatalf("transcribing backup: dev=%q warn=%v wave=%v", ov.dev, ov.devWarn, ov.wave)
	}

	// Post-delivery backup notice stays for 6 s while idle.
	u.Show(session.View{})
	u.Notice(session.MsgBackupUsed("Podium Condenser", "Boom Mic"))
	if ov.label != session.MsgBackupUsed("Podium Condenser", "Boom Mic") || ov.dev != "" {
		t.Fatalf("backup notice: label=%q dev=%q", ov.label, ov.dev)
	}
	if d := clk.expire(t); d != 6*time.Second || ov.label != "" {
		t.Fatalf("backup notice lasted %v, then label=%q", d, ov.label)
	}
}

// A backup notice never covers a recording take's label, yields immediately to
// a new recording, a flash (such as a failed mic open), or a failure alert.
// One that comes while a take is on its way or an alert is up shows once idle;
// one from before a recording never shows after it.
func TestOverlayNoticeYieldsToRecordingAndAlert(t *testing.T) {
	u, ov, clk := newTestUI()
	wave := func() []audio.Quality { return nil }
	backupMsg := session.MsgBackupUsed("Podium Condenser", "Boom Mic")
	backupMsg2 := session.MsgBackupUsed("Headset", "Studio")

	// Starting a new recording clears a showing backup notice immediately.
	u.Notice(backupMsg)
	if ov.label != backupMsg {
		t.Fatalf("notice not shown: %q", ov.label)
	}
	u.Show(session.View{Quality: wave, Device: "Podium Condenser"})
	if ov.label == backupMsg || !strings.Contains(ov.label, "录音中") {
		t.Fatalf("new recording covered by notice: label=%q", ov.label)
	}

	// A notice that comes while another take records is about the one before:
	// it is not shown, then or later.
	u.Notice(backupMsg)
	u.Notice(backupMsg2)
	if ov.label == backupMsg || ov.label == backupMsg2 || !strings.Contains(ov.label, "录音中") {
		t.Fatalf("live recording overwritten by notice: label=%q", ov.label)
	}
	u.Show(session.View{Started: time.Now(), Refining: true, EscCancels: true, Send: true, Device: "Podium Condenser"})
	if ov.label == backupMsg2 || !strings.Contains(ov.label, "转译中") {
		t.Fatalf("deferred notice covered refining label: %q", ov.label)
	}
	u.Show(session.View{})
	if ov.label != "" {
		t.Fatalf("a notice from before the recording shows after it: %q", ov.label)
	}
	// A notice waiting for a take on its way is dropped when a recording starts.
	u.Show(session.View{Started: time.Now()})
	u.Notice(backupMsg)
	u.Show(session.View{Quality: wave})
	u.Show(session.View{})
	if ov.label != "" {
		t.Fatalf("a waiting notice outlived the next recording: %q", ov.label)
	}
	u.Show(session.View{Started: time.Now(), Refining: true, EscCancels: true, Send: true, Device: "Podium Condenser"})
	// A notice arriving while its take is refining waits for it.
	u.Notice(backupMsg)
	if ov.label == backupMsg || !strings.Contains(ov.label, "转译中") {
		t.Fatalf("notice covered refining take: %q", ov.label)
	}
	u.Show(session.View{})
	if ov.label != backupMsg {
		t.Fatalf("deferred newest notice did not show when idle: label=%q", ov.label)
	}
	if d := clk.expire(t); d != 6*time.Second || ov.label != "" {
		t.Fatalf("deferred notice lasted %v, then label=%q", d, ov.label)
	}

	// A Flash (such as a start-refused mic error) replaces a showing Notice at once.
	u.Notice(backupMsg)
	if ov.label != backupMsg {
		t.Fatalf("idle notice not shown: %q", ov.label)
	}
	u.Flash("Wireless Microphone RX not connected — no wired mic")
	if ov.label != "Wireless Microphone RX not connected — no wired mic" {
		t.Fatalf("flash delayed behind notice: label=%q", ov.label)
	}
	if d := clk.expire(t); d != 1500*time.Millisecond || ov.label != "" {
		t.Fatalf("flash lasted %v, then label=%q", d, ov.label)
	}

	// A failure alert preempts a showing backup notice immediately (zero delay),
	// and a notice arriving during an alert shows once the alert finishes.
	u.Notice(backupMsg)
	u.Alert(session.MsgUndelivered())
	if ov.label != session.MsgUndelivered() {
		t.Fatalf("failure alert delayed behind notice: label=%q", ov.label)
	}
	u.Notice(backupMsg2)
	if ov.label != session.MsgUndelivered() {
		t.Fatalf("notice interrupted alert: label=%q", ov.label)
	}
	if d := clk.expire(t); d != 6*time.Second || ov.label != backupMsg2 {
		t.Fatalf("after alert (%v): label=%q, want deferred notice %q", d, ov.label, backupMsg2)
	}
	if d := clk.expire(t); d != 6*time.Second || ov.label != "" {
		t.Fatalf("post-alert notice lasted %v, then label=%q", d, ov.label)
	}
}

// Once a silent Bluetooth mic hits NoSignal past BluetoothWarmup, Warming is
// cleared on the overlay so "Mic starting… don't speak yet" does not contradict
// the backup-recording label.
func TestOverlayNoSignalSuppressesWarming(t *testing.T) {
	u, ov, _ := newTestUI()
	wave := func() []audio.Quality { return nil }

	u.Show(session.View{Quality: wave, Device: "AirPods Pro", Warming: true})
	if !ov.warming {
		t.Fatal("warming expected true before NoSignal")
	}
	u.Show(session.View{Quality: wave, Device: "AirPods Pro", BackupDevice: "Boom Mic", Warming: true, NoSignal: true})
	if ov.warming {
		t.Fatal("warming stayed true after NoSignal fired")
	}
	if ov.label != session.MsgNoSignalBackup("AirPods Pro", "Boom Mic") {
		t.Fatalf("label = %q", ov.label)
	}
}
