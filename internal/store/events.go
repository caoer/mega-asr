package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// eventsExt is the suffix of a take's record: <base>.events.jsonl.
const eventsExt = ".events.jsonl"

// atLayout is the ms-precision RFC 3339 time with offset that `at` and `tap_at`
// carry.
const atLayout = "2006-01-02T15:04:05.000Z07:00"

// Event is one line of a take's record <base>.events.jsonl: append-only, one
// JSON object per line, {"v":1,"at":…,"ev":…} and the ev's own fields. The
// ev names and JSON field names are contract I1, read by mega-asr-loop:
//
//	start         trigger tap/ctl/replay/keyboard/keyboard-bg, automatic (phone: true on start-on-open, false on tap), tap_at, target, engine, model, build, prev
//	mic_live, no_signal
//	              after_s
//	backup_on     after_s, source (optional: the backup input's device name)
//	lost          n, dur_s: Core Audio skipped n cycles of the input, dur_s in all
//	doubao_filter after_s (absent at 0), source: from there Doubao heard the
//	              take through this noise filter (SteadyNoiseFilter.name), or,
//	              at off, as recorded again (phone). The filter ran on the
//	              samples up to off alone and was flushed there. The WAV is
//	              always as recorded; recognised from it, unfiltered, are a
//	              text line whose engine is not doubao, every retranscribe, and
//	              a doubao text line after a recover without kind saved, unless
//	              it has stream_err or failed_chunks: then it is what the
//	              stream gave live, with failed_chunks at times followed by
//	              words the device recognised from the WAV
//	input_changed source: the microphone the take goes on with (phone)
//	backup_off    after_s, why: the take has no backup track, or lost it
//	stop          kind tap/enter/cancel/auto/stream_end/write_error/shutdown, why,
//	              via menu/ctl (absent: a key or the take's own end), dur_s,
//	              tap_at (confirm tap time), tail_ms (ms from confirm tap to capture close)
//	capture_error why: final capture failure discovered while Stop drained
//	gap           after_s, dur_s: a stretch of the take recorded on neither microphone
//	send_on       Enter during transcription
//	text          engine, raw_chars, chars, failed_chunks, latency_ms, stream_err,
//	              sha256, audio main/backup
//	hold          why cancelled/deliver_failed/asr_failed/refine_failed/interrupted/
//	              delivery_cut/empty/incomplete
//	names         n (spans judged), names (from, to, person, p: each span
//	              written as a listed name), latency_ms, err: the dictation
//	              names gate fired; .txt keeps the text before it
//	refine        mode, provider, model, effort, latency_ms, edits (from, to, why:
//	              each change made), dropped (edits left out), usage (the
//	              call's tokens); why http/refusal/parse/guard/key/error/cancelled
//	              and err when the call gave no answer to use (hold
//	              refine_failed follows, or hold cancelled), or why offline
//	              when the network did not carry it (the take's text goes
//	              out as recognised): the model step
//	              ran; .txt keeps the text before it. context: the call's
//	              <context> as sent. screen: the screen source (Screen).
//	              A run again from the takes page adds via page, n (the
//	              line's place among the take's refine lines) and text (the
//	              model's text, when the call gave one to use). The phone's
//	              line (ios/) carries raw, the text the step was given, and
//	              text, the text it made, on every answer, and its .txt keeps
//	              the text after the step (Prerefine reads the text before it)
//	deliver       n, via auto/hotkey/page/cli, caller, target, ok, err, chars,
//	              submit none/ok/err, source delivered/raw/model/<engine>/retranscription <n>;
//	              text only when it differs from .txt; at is when the text
//	              went out
//	received      n (the deliver line read back), received whole/short/unknown,
//	              why: the target read back after that delivery, recorded only
//	recover       a start found the take without a final state; kind saved
//	              when the phone reused the take's saved .txt instead of
//	              decoding it again (Prerefine keeps the text before it)
//	choice        kind pick, via keyboard/copy, source prerefine (the text before
//	              the model step, Prerefine) or delivered, text, chars: the user
//	              picked one of a refined take's two texts (phone); not a delivery
//	label         kind raw/refined/custom (the label's picked), source
//	              click/typed/cleared, text (its ref), note: the take was
//	              labelled; the row itself is in labels.jsonl (phone)
//	retranscribe  n, engine, model, raw, text, latency_ms, err, audio main/backup, optional source ("live")
//	seen          the take was opened on the page
//	dismiss       the user dismissed the undelivered take: it no longer counts
//	              as undelivered
//	undismiss     the user took a dismiss back
//
// V is the event format's version, not schema 2's row v. A field left at its
// zero value is not written, and a field absent from a line reads as its zero
// value; `ok` on a deliver line, `chars` on text, deliver and choice lines and
// `raw_chars` on a text line are always written.
type Event struct {
	V  int       `json:"v"`
	At time.Time `json:"at"`
	Ev string    `json:"ev"`

	Trigger   string    `json:"trigger,omitempty"`
	Automatic *bool     `json:"automatic,omitempty"`
	TapAt     time.Time `json:"tap_at"`
	Target    *Target   `json:"target,omitempty"`
	Engine    string    `json:"engine,omitempty"`
	Model     string    `json:"model,omitempty"`
	Build     string    `json:"build,omitempty"`
	Prev      *Prev     `json:"prev,omitempty"`

	AfterS float64 `json:"after_s,omitempty"`

	Kind   string  `json:"kind,omitempty"`
	Why    string  `json:"why,omitempty"`
	DurS   float64 `json:"dur_s,omitempty"`
	TailMS int     `json:"tail_ms,omitempty"`

	RawChars     int    `json:"raw_chars,omitempty"`
	Chars        int    `json:"chars,omitempty"`
	FailedChunks int    `json:"failed_chunks,omitempty"`
	LatencyMS    int64  `json:"latency_ms,omitempty"`
	StreamErr    string `json:"stream_err,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
	Audio        string `json:"audio,omitempty"`

	N        int     `json:"n,omitempty"`
	Via      string  `json:"via,omitempty"`
	Caller   *Caller `json:"caller,omitempty"`
	OK       bool    `json:"ok,omitempty"`
	Err      string  `json:"err,omitempty"`
	Received string  `json:"received,omitempty"`
	Submit   string  `json:"submit,omitempty"`
	Source   string  `json:"source,omitempty"`
	Text     string  `json:"text,omitempty"`
	Raw      string  `json:"raw,omitempty"`
	// Note is a label line's short note.
	Note string `json:"note,omitempty"`

	Names []NameEdit `json:"names,omitempty"`

	Mode     string       `json:"mode,omitempty"`
	Provider string       `json:"provider,omitempty"`
	Effort   string       `json:"effort,omitempty"`
	Edits    []RefineEdit `json:"edits,omitempty"`
	Dropped  int          `json:"dropped,omitempty"`
	Usage    *RefineUsage `json:"usage,omitempty"`
	// Copy is what the target got of the step's result
	// (refine.agent_copy): "both", the corrected text and the marked second
	// part; "raw", toward an agent's target, the recognised text, the edits
	// recorded only. Empty: the
	// text the step gave. The stage hands the controller the configured value
	// here; the controller records what went out.
	Copy string `json:"copy,omitempty"`
	// Sent, on a deliver line, is what was delivered in place of the take's
	// text: an agent's both copy. Text stays the take's text.
	Sent string `json:"sent,omitempty"`
	// Context is the text the model step's call carried inside <context>,
	// as sent; absent when it carried none.
	Context string `json:"context,omitempty"`
	// Screen is the step's screen source on this take; absent while the
	// source is off.
	Screen *Screen `json:"screen,omitempty"`
	// Sources is what each of the step's switched-on text sources read
	// (refine.context app, field, pane, clipboard); absent while all are
	// off. What they sent is in Context.
	Sources []ContextSource `json:"sources,omitempty"`
}

// ContextSource is one text source of the model step on a refine line:
// how much of the take's <context> it gave and how long its read took, or
// why it gave nothing.
type ContextSource struct {
	Source string `json:"source"`          // app, field, pane or clipboard
	Chars  int    `json:"chars,omitempty"` // characters of its paragraph in the context
	ReadUS int64  `json:"read_us"`         // its read, in microseconds
	// Withheld is why it sent nothing: none, empty, stale, own, secure,
	// excluded or error.
	Withheld string `json:"withheld,omitempty"`
	Err      string `json:"err,omitempty"`
}

// Screen is the model step's screen source on a refine line: what the
// window in front gave the call, or why it gave nothing. The window's text
// is in the line's context; its picture is the file Image.
type Screen struct {
	Mode   string `json:"mode"`             // ocr or image
	App    string `json:"app,omitempty"`    // the application in front, by bundle id
	W      int    `json:"w,omitempty"`      // the capture, in pixels
	H      int    `json:"h,omitempty"`      //
	Chars  int    `json:"chars,omitempty"`  // ocr: characters of the window's text sent
	Image  string `json:"image,omitempty"`  // image: the picture sent, a file beside the record: <name>.screen.jpg
	Bytes  int    `json:"bytes,omitempty"`  // the picture's size
	SHA256 string `json:"sha256,omitempty"` // of the picture's bytes
	ImageW int    `json:"image_w,omitempty"`
	ImageH int    `json:"image_h,omitempty"`
	// What each part took: the capture, reading its text, making the JPEG.
	CaptureMS   int64 `json:"capture_ms,omitempty"`
	RecognizeMS int64 `json:"recognize_ms,omitempty"`
	EncodeMS    int64 `json:"encode_ms,omitempty"`
	// Withheld is why nothing of the screen was sent: permission, secure,
	// excluded, empty, late or error.
	Withheld string `json:"withheld,omitempty"`
	Err      string `json:"err,omitempty"`
}

// RefineEdit is a change the model step made: every From in the text became
// To, for the model's reason Why.
type RefineEdit struct {
	From string `json:"from"`
	To   string `json:"to"`
	Why  string `json:"why,omitempty"`
}

// RefineUsage is what the model step's call cost, in tokens.
type RefineUsage struct {
	Input      int `json:"input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens,omitempty"`
	CacheRead  int `json:"cache_read_input_tokens,omitempty"`
	Output     int `json:"output_tokens"`
}

// NameEdit is a span the names gate wrote as a listed person's name, with
// the probability Jev gave it.
type NameEdit struct {
	From   string  `json:"from"`
	To     string  `json:"to"`
	Person string  `json:"person"`
	P      float64 `json:"p"`
}

// Target is where a take was spoken for or delivered to: kind herdr or app,
// a herdr pane and its workspace, or an app by name, pid and bundle id, with
// its front window's title.
type Target struct {
	Kind      string `json:"kind,omitempty"`
	Pane      string `json:"pane,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	App       string `json:"app,omitempty"`
	PID       int    `json:"pid,omitempty"`
	BundleID  string `json:"bundle_id,omitempty"`
	Title     string `json:"title,omitempty"`
	Agent     string `json:"agent,omitempty"` // the agent herdr sees in the pane
	Chat      *Chat  `json:"chat,omitempty"`  // the chat in front when the target was a chat app
}

// Chat is the chat a take was said into, as chat recognition read the
// app's window: whom it is with (in WeChat the remark or nickname), or the
// group's name.
type Chat struct {
	App   string `json:"app"` // the chat app's key: "wechat", "telegram", …
	Name  string `json:"name"`
	Group bool   `json:"group,omitempty"`
}

// IsAgent reports whether the target is an agent's: a herdr pane herdr sees
// an agent in, or the Telegram chat of the locked keypad.
func (t *Target) IsAgent() bool {
	return t != nil && (t.Kind == "telegram" || t.Kind == "herdr" && t.Agent != "")
}

// Prev is the take before this one and the seconds between them.
type Prev struct {
	ID   string  `json:"id"`
	GapS float64 `json:"gap_s"`
}

// Caller is the process of a command that delivered a take.
type Caller struct {
	PID     int    `json:"pid,omitempty"`
	Process string `json:"process,omitempty"`
}

// MarshalJSON writes v, at and ev first, times as RFC 3339 with milliseconds
// and offset, and omits tap_at when it is zero.
func (e Event) MarshalJSON() ([]byte, error) {
	type fields Event
	w := struct {
		V        int      `json:"v"`
		At       string   `json:"at"`
		Ev       string   `json:"ev"`
		TapAt    string   `json:"tap_at,omitempty"`
		AfterS   *float64 `json:"after_s,omitempty"`
		OK       *bool    `json:"ok,omitempty"`
		RawChars *int     `json:"raw_chars,omitempty"`
		Chars    *int     `json:"chars,omitempty"`
		*fields
	}{V: e.V, At: e.At.Format(atLayout), Ev: e.Ev, fields: (*fields)(&e)}
	if !e.TapAt.IsZero() {
		w.TapAt = e.TapAt.Format(atLayout)
	}
	if e.Ev == "gap" || e.AfterS != 0 {
		w.AfterS = &e.AfterS
	}
	if e.Ev == "deliver" {
		w.OK = &e.OK
	}
	if e.Ev == "text" {
		w.RawChars = &e.RawChars
	}
	if e.Ev == "text" || e.Ev == "deliver" || e.Ev == "choice" {
		w.Chars = &e.Chars
	}
	return json.Marshal(w)
}

// syncs are the evs Append flushes to the disk itself before it returns: the
// ones a take's state rests on.
var syncs = map[string]bool{"stop": true, "text": true, "hold": true, "deliver": true, "dismiss": true, "undismiss": true}

// Append adds e as one line to the record of the take at base (its path
// without extension), creating the record if needed. It sets V to 1 and a
// zero At to now. The line is one write with O_APPEND; when the record does
// not end in a newline (a line torn by a crash) a newline goes first, so the
// new event never joins the torn one. stop, text, hold, deliver, dismiss and
// undismiss are on the disk itself (F_FULLFSYNC on macOS) when Append returns.
func Append(base string, e Event) error {
	if e.Ev == "" {
		return errors.New("store: event without ev")
	}
	e.V = 1
	if e.At.IsZero() {
		e.At = time.Now()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(base+eventsExt, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	if n := st.Size(); n > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], n-1); err != nil {
			f.Close()
			return err
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		f.Close()
		return err
	}
	if syncs[e.Ev] {
		if err := f.Sync(); err != nil {
			f.Close()
			return err
		}
	}
	return f.Close()
}

// Read returns the events of the take at base in the order they were
// appended. A line that does not parse as an event, such as one torn by a
// crash, is skipped. A take without a record returns an error wrapping
// fs.ErrNotExist.
func Read(base string) ([]Event, error) {
	b, err := os.ReadFile(base + eventsExt)
	if err != nil {
		return nil, err
	}
	var evs []Event
	for _, line := range bytes.Split(b, []byte{'\n'}) {
		var e Event
		if len(bytes.TrimSpace(line)) == 0 || json.Unmarshal(line, &e) != nil || e.Ev == "" {
			continue
		}
		evs = append(evs, e)
	}
	return evs, nil
}

// Status is a take's state, derived from its record by State.
//
// State is one of:
//
//	""             no record, or none of its lines sets a state: a take
//	               from before the record existed
//	"recording"    started, not stopped
//	"transcribing" stopped, no final state yet (transcribing or waiting its turn)
//	"sent"         delivered and Enter pressed
//	"pasted"       delivered without Enter
//	"cancelled"    the user cancelled it
//	"empty"        no speech
//	"undelivered"  with Why: deliver_failed, asr_failed, refine_failed (the
//	               model step gave no answer to use; nothing went out),
//	               interrupted, delivery_cut (an exit cut it while its paste
//	               went out, so the text most likely landed), or incomplete
//	               (its own delivery went out with failed chunks)
//
// Seen is true when a seen line follows the line that set the final state.
// Dismissed is true when the take is undelivered and the later of its
// dismiss and undismiss lines is a dismiss: the user saw it and it does not
// matter. It keeps its state and why.
type Status struct {
	State     string
	Why       string
	Seen      bool
	Dismissed bool
}

// Final reports whether the take has reached a final state.
func (s Status) Final() bool {
	switch s.State {
	case "sent", "pasted", "cancelled", "empty", "undelivered":
		return true
	}
	return false
}

// Counted reports whether the take counts as undelivered for the menu bar:
// undelivered, not seen since and not dismissed. A cancel the user made
// never counts, nor a take whose paste was under way when an exit cut it.
func (s Status) Counted() bool {
	return s.State == "undelivered" && s.Why != "delivery_cut" && !s.Seen && !s.Dismissed
}

// State derives a take's state from its events, a pure function of the
// lines. start makes it recording and stop transcribing; the last hold or
// deliver line sets the final state, so a resend moves a held take to sent
// or pasted. A take that has reached a target stays where that left it: a
// failed resend of it changes nothing.
//
//   - hold why: cancelled → cancelled, empty → empty, any other → undelivered
//     with that why; interrupted on a take stopped by cancel stays cancelled.
//   - deliver ok: false → undelivered, deliver_failed, unless an earlier
//     deliver line is ok.
//   - deliver ok: true → sent when submit is ok, else pasted; but the take's
//     own delivery (via auto) of a text with failed chunks → undelivered,
//     incomplete.
//
// A take under 0.3 s ends with hold empty like any take without speech.
// The later of a dismiss and an undismiss line decides Dismissed, whatever
// lines came between.
func State(evs []Event) Status {
	var s Status
	cancelled, partial, reached, dismissed := false, false, false, false
	set := func(state, why string) { s = Status{State: state, Why: why} }
	for _, e := range evs {
		switch e.Ev {
		case "start":
			if s.State == "" {
				s.State = "recording"
			}
		case "stop":
			cancelled = cancelled || e.Kind == "cancel"
			if s.State == "" || s.State == "recording" {
				s.State = "transcribing"
			}
		case "text":
			partial = e.FailedChunks > 0
			if s.State == "" || s.State == "recording" {
				s.State = "transcribing"
			}
		case "hold":
			switch {
			case e.Why == "cancelled", e.Why == "interrupted" && cancelled:
				set("cancelled", "")
			case e.Why == "empty":
				set("empty", "")
			default:
				set("undelivered", e.Why)
			}
		case "deliver":
			switch {
			case !e.OK && reached:
			case !e.OK:
				set("undelivered", "deliver_failed")
			case partial && (e.Via == "" || e.Via == "auto"):
				set("undelivered", "incomplete")
			case e.Submit == "ok":
				set("sent", "")
			default:
				set("pasted", "")
			}
			reached = reached || e.OK
		case "seen":
			s.Seen = true
		case "dismiss", "undismiss":
			dismissed = e.Ev == "dismiss"
		}
	}
	s.Dismissed = dismissed && s.State == "undelivered"
	return s
}

// AudioOf is the WAV of the track a take's text leans on, and the track's
// name. A text line's audio backup says the main input went dead in some
// spans and the text was decoded from the main track with the backup
// input's audio in those spans; the backup input's own WAV is
// backup/<name>.wav beside the take, which holds none of what only the main
// input heard. AudioOf answers that WAV and backup when the record's last
// text line says audio backup and the file exists; else the main WAV,
// <base>.wav, and main. A decode rebuilds the spliced audio from both
// tracks (session's Retranscribe).
func AudioOf(base string, evs []Event) (wav, track string) {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Ev != "text" {
			continue
		}
		if evs[i].Audio == "backup" {
			p := filepath.Join(filepath.Dir(base), BackupDir, filepath.Base(base)+".wav")
			if _, err := os.Stat(p); err == nil {
				return p, "backup"
			}
		}
		break
	}
	return base + ".wav", "main"
}

// Record is a take's base and its events.
type Record struct {
	Base   string
	Events []Event
}

// Start is when the take started: its start line's at, else its first
// line's.
func (r Record) Start() time.Time {
	for _, e := range r.Events {
		if e.Ev == "start" {
			return e.At
		}
	}
	if len(r.Events) > 0 {
		return r.Events[0].At
	}
	return time.Time{}
}

// Recent returns the records of the takes that started at or after since,
// newest start first, at most n of them (all when n <= 0). A record without
// a parseable line is skipped. Only records whose name is within a day of
// since are opened, so the cost follows the window, not the store.
func (s Store) Recent(n int, since time.Time) ([]Record, error) {
	paths, err := filepath.Glob(filepath.Join(s.Dir, "*"+eventsExt))
	if err != nil {
		return nil, err
	}
	var recs []Record
	for _, p := range paths {
		base := strings.TrimSuffix(p, eventsExt)
		if named, ok := NameTime(filepath.Base(base)); ok && named.Before(since.Add(-NameSkew)) {
			continue
		}
		evs, err := Read(base)
		if err != nil || len(evs) == 0 {
			continue
		}
		r := Record{Base: base, Events: evs}
		if r.Start().Before(since) {
			continue
		}
		recs = append(recs, r)
	}
	sort.SliceStable(recs, func(i, j int) bool { return recs[i].Start().After(recs[j].Start()) })
	if n > 0 && len(recs) > n {
		recs = recs[:n]
	}
	return recs, nil
}

// NameSkew bounds how far a take's name, read as the local time now, can lie
// from when the take began: a name is the wall clock of the time zone the
// Mac was in, and zones span UTC-12 to UTC+14.
const NameSkew = 26 * time.Hour

// Latest returns the records of the last n takes by start, newest first. A
// name is its take's local start, so names are read newest first and the
// reading stops once a name lies more than NameSkew before the n-th start
// found: this reads about n records, not the store, and still finds the
// takes recorded after the Mac's time zone moved west. A record without a
// parseable line is skipped.
func (s Store) Latest(n int) ([]Record, error) {
	if n == 0 {
		return nil, nil
	}
	paths, err := filepath.Glob(filepath.Join(s.Dir, "*"+eventsExt))
	if err != nil {
		return nil, err
	}
	sort.Slice(paths, func(i, j int) bool {
		si, ni := nameOrder(paths[i])
		sj, nj := nameOrder(paths[j])
		if si != sj {
			return si > sj
		}
		return ni > nj
	})
	var recs []Record
	for _, p := range paths {
		base := strings.TrimSuffix(p, eventsExt)
		if n > 0 && len(recs) >= n {
			if named, ok := NameTime(filepath.Base(base)); ok && named.Add(NameSkew).Before(recs[n-1].Start()) {
				break
			}
		}
		if evs, err := Read(base); err == nil && len(evs) > 0 {
			recs = append(recs, Record{Base: base, Events: evs})
			sort.SliceStable(recs, func(i, j int) bool { return recs[i].Start().After(recs[j].Start()) })
		}
	}
	if n > 0 && len(recs) > n {
		recs = recs[:n]
	}
	return recs, nil
}

// nameOrder splits a record's path into its name's stamp and its place among
// the takes of that second (Next's -2, -3…; none is 1), so names sort by
// when they were given.
func nameOrder(path string) (string, int) {
	name := strings.TrimSuffix(filepath.Base(path), eventsExt)
	if len(name) < 15 {
		return name, 1
	}
	if rest := name[15:]; strings.HasPrefix(rest, "-") {
		if n, err := strconv.Atoi(rest[1:]); err == nil {
			return name[:15], n
		}
	}
	return name, 1
}

// NameTime reads the local time a take's name gives: YYYYmmdd-HHMMSS, with
// an optional -N.
func NameTime(name string) (time.Time, bool) {
	if len(name) < 15 {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("20060102-150405", name[:15], time.Local)
	return t, err == nil
}

// SinceRedecode is the take's lines after its last recover line that decoded
// it again: a recover with kind saved reused the text already saved and keeps
// what came before it.
func SinceRedecode(evs []Event) []Event {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Ev == "recover" && evs[i].Kind != "saved" {
			return evs[i+1:]
		}
	}
	return evs
}

// Prerefine is the text the model step was given on its last answer since the
// take's last re-decoding recover line (SinceRedecode), when that answer
// changed it: a phone refine line carries raw (the text given) and text (the
// text made). Empty otherwise.
func Prerefine(evs []Event) string {
	evs = SinceRedecode(evs)
	for i := len(evs) - 1; i >= 0; i-- {
		switch evs[i].Ev {
		case "refine":
			e := evs[i]
			before, after := strings.TrimSpace(e.Raw), strings.TrimSpace(e.Text)
			if e.Why != "" || before == "" || after == "" || before == after {
				return ""
			}
			return before
		}
	}
	return ""
}
