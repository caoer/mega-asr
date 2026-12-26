//go:build darwin

package main

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/caoer/mega-asr/internal/l10n"
	"github.com/caoer/mega-asr/internal/mac"
	"github.com/caoer/mega-asr/internal/session"
)

// overlay is what overlayUI draws on: *mac.Overlay.
type overlay interface {
	Show(label string, w mac.Wave)
	Stopwatch(started time.Time, estimate func() time.Duration)
	Hide()
}

type msgKind int

const (
	msgNone msgKind = iota
	msgFlash
	msgNotice
	msgAlert
)

// overlayUI draws the controller's view on the overlay. A message lies over
// whatever the view shows — the waveform of a take that is still recording
// keeps moving under it: a flash for 1.5 s, a failure alert for 6 s, and an
// informational notice (Notice) for 6 s while idle. A flash replaces a flash
// or notice; nothing cuts an alert short, so a failure stays readable. A
// notice never covers a recording take and yields immediately when a new
// recording starts, a flash arrives, or an alert arrives; one that comes while
// its take is still on the label or an alert is up waits, the newest only, and
// a recording that starts drops it: after that take it would read as said of
// it. A flash that comes during an alert
// waits for it, the newest such flash only; an alert that comes during one
// waits its turn, unless the same text is on the label or waiting already.
// The no-signal notice is the view's own label, not a message: it neither
// waits for nor cuts short a message, shows whenever no message is on the
// label, and lasts as long as the silence.
type overlayUI struct {
	ov            overlay
	after         func(time.Duration, func()) *time.Timer // time.AfterFunc
	mu            sync.Mutex
	v             session.View
	msg           string             // the message on the label; "": the view's own
	kind          msgKind            // kind of msg
	timer         *time.Timer        // ends msg
	queue         []string           // alerts waiting for msg
	flash         string             // the flash waiting for the alerts
	pendingNotice string             // newest notice waiting until idle and no alert is up
	view          func(session.View) // hears every view too; nil hears nothing
}

const (
	flashFor = 1500 * time.Millisecond
	alertFor = 6 * time.Second
)

func (u *overlayUI) Show(v session.View) {
	u.mu.Lock()
	u.v = v
	if (v.Quality != nil || !v.Started.IsZero()) && u.kind == msgNotice {
		u.clearMsgLocked()
	}
	if v.Quality != nil { // it would read as said of the take that records now
		u.pendingNotice = ""
	}
	if v.Quality == nil && v.Started.IsZero() && u.kind == msgNone && u.pendingNotice != "" {
		next := u.pendingNotice
		u.pendingNotice = ""
		u.showLocked(next, msgNotice)
	} else {
		u.renderLocked()
	}
	u.mu.Unlock()
	if u.view != nil {
		u.view(v)
	}
}

func (u *overlayUI) Flash(msg string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.kind == msgAlert {
		u.flash = msg
		return
	}
	u.showLocked(msg, msgFlash)
}

func (u *overlayUI) Notice(msg string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.v.Quality != nil {
		return
	}
	if u.kind == msgAlert || !u.v.Started.IsZero() {
		u.pendingNotice = msg
		return
	}
	u.pendingNotice = ""
	u.showLocked(msg, msgNotice)
}

func (u *overlayUI) Alert(msg string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.kind != msgAlert {
		u.showLocked(msg, msgAlert)
		return
	}
	if msg != u.msg && !slices.Contains(u.queue, msg) {
		u.queue = append(u.queue, msg)
	}
}

func (u *overlayUI) clearMsgLocked() {
	if u.timer != nil {
		u.timer.Stop()
		u.timer = nil
	}
	u.msg, u.kind = "", msgNone
}

// showLocked puts msg on the label for its time; then the next waiting alert,
// else the waiting flash, else a deferred notice when idle, else the view's own label.
func (u *overlayUI) showLocked(msg string, kind msgKind) {
	if u.timer != nil {
		u.timer.Stop()
	}
	d := flashFor
	if kind == msgAlert || kind == msgNotice {
		d = alertFor
	}
	var t *time.Timer
	t = u.after(d, func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.timer != t {
			return
		}
		u.msg, u.kind, u.timer = "", msgNone, nil
		switch {
		case len(u.queue) > 0:
			next := u.queue[0]
			u.queue = u.queue[1:]
			u.showLocked(next, msgAlert)
		case u.flash != "":
			next := u.flash
			u.flash = ""
			u.showLocked(next, msgFlash)
		case u.pendingNotice != "" && u.v.Quality == nil && u.v.Started.IsZero():
			next := u.pendingNotice
			u.pendingNotice = ""
			u.showLocked(next, msgNotice)
		default:
			u.renderLocked()
		}
	})
	u.msg, u.kind, u.timer = msg, kind, t
	u.renderLocked()
}

func (u *overlayUI) renderLocked() {
	v := u.v
	var label string
	switch {
	case u.msg != "":
		label = u.msg
	case v.Quality != nil && v.NoSignal && v.BackupDevice != "":
		label = session.MsgNoSignalBackup(v.Device, v.BackupDevice)
	case v.Quality != nil && v.NoSignal:
		label = session.MsgNoSignal()
	case v.Quality != nil && v.Warming:
		label = l10n.T("◌ 麦克风预热中 — 波形出现再说 · Esc 取消", "◌ Mic warming up — speak once the wave shows · Esc cancels")
	case v.Quality != nil:
		label = l10n.T("● 录音中 — Shift 粘贴 · Enter 发送 · Esc 取消", "● Recording — Shift pastes · Enter sends · Esc cancels")
	case v.Started.IsZero():
		u.ov.Hide()
		return
	case v.Delivering && v.Send && v.Target != "":
		label = l10n.T("发送中…", "Sending…")
	case v.Refining && !v.EscCancels: // a take a phone streams: neither key is its
		label = l10n.T("转译中…", "Refining…")
	case v.Refining && v.Send:
		label = l10n.T("转译中… → 粘贴 + Enter · Esc 取消", "Refining… → paste + Enter · Esc cancels")
	case v.Refining:
		label = l10n.T("转译中…（Enter 发送 · Esc 取消）", "Refining… (Enter sends · Esc cancels)")
	case v.Send:
		label = l10n.T("识别中… → 粘贴 + Enter", "Transcribing… → paste + Enter")
	default:
		label = l10n.T("识别中…（Enter 发送）", "Transcribing… (Enter sends)")
	}
	if u.msg == "" && v.Target != "" {
		label = strings.ReplaceAll(label, l10n.T("Shift 粘贴", "Shift pastes"), l10n.T("录音键 粘贴", "the record key pastes"))
		label += " · → " + v.Target
	}
	dev, devWarn := overlayDevice(v)
	u.ov.Show(label, mac.Wave{Quality: v.Quality, Device: dev, DeviceWarn: devWarn, Warming: v.Warming && !v.NoSignal, Live: v.Live})
	u.ov.Stopwatch(v.Started, v.Estimate)
}

// overlayDevice formats the recording or transcribing microphone line on top
// of the overlay and reports whether it should be highlighted in amber
// (fallback from a disconnected pinned mic, no-signal, or backup track).
func overlayDevice(v session.View) (string, bool) {
	switch {
	case v.NoSignal && v.BackupDevice != "":
		return l10n.F("备用：%s（主麦无信号）", "Backup: %s (main silent)", v.BackupDevice), true
	case v.NoSignal && v.Device != "":
		return l10n.F("麦克风：%s（无信号）", "Mic: %s (no signal)", v.Device), true
	case v.FromBackup && v.Device != "":
		return l10n.F("备用：%s", "Backup: %s", v.Device), true
	case v.DeviceNote != "" && v.Device != "":
		if pin, _, ok := strings.Cut(v.DeviceNote, " not connected — using "); ok && pin != "" {
			return l10n.F("麦克风：%s（%s 未连接）", "Mic: %s (%s not connected)", v.Device, pin), true
		}
		return l10n.F("麦克风：%s（%s）", "Mic: %s (%s)", v.Device, v.DeviceNote), true
	case v.Device != "":
		return l10n.T("麦克风：", "Mic: ") + v.Device, false
	default:
		return "", false
	}
}
