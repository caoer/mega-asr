// Package session is megavoice's controller. A tap starts a take and a second
// tap stops it to paste; Enter stops it to paste and send, or, while its text
// is still on the way, turns a paste into a send. The delivery target is
// locked when the take starts.
//
// Audio comes first at a start: Deliverer.Capture reads the focus on its own
// goroutine from the tap while the source opens, so a slow answer from herdr
// delays neither the first block nor the controller's lock. The target is
// awaited only where it is read, off the lock; the start line waits for it,
// and no other line of the take is written before the start line.
//
// While a take records, every block goes to its WAV as it arrives and the
// stream is cut into chunks at pauses. A take no longer than WholeMax is
// decoded at stop as one window, its silent head and tail trimmed: the model
// sees the whole context, and no text is stitched across a cut. A longer take
// streams: once it passes WholeMax, one ASR worker transcribes its chunks in
// order, in the background, so a stop waits only for the last chunk. Each
// chunk is decoded as one window too: the chunker has already cut it at
// pauses, and a second cut by the engine's VAD loses speech between its
// segments. A new
// take can start while earlier ones transcribe; each take keeps its own
// target and text, and takes deliver in the order they were recorded.
//
// A streaming primary engine (Stream) instead gets every block as it is
// recorded and answers once the take ends; the chunk ASR then transcribes
// only a take whose stream failed. A Tee gets a copy of each take for a
// comparison and never holds up its delivery.
//
// Every take writes its record, <base>.events.jsonl (store.Append): a line at
// each transition, and one final state on disk before the overlay reports it
// — sent, pasted, cancelled, empty, or undelivered with its reason. Every
// path that delivers (a take's own turn, a command, the hotkey, the page)
// holds the one delivery lock from the focus change through the Enter, since
// they share the pasteboard and the focus.
package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caoer/mega-asr/internal/asr"
	"github.com/caoer/mega-asr/internal/audio"
	"github.com/caoer/mega-asr/internal/l10n"
	"github.com/caoer/mega-asr/internal/post"
	"github.com/caoer/mega-asr/internal/refine"
	"github.com/caoer/mega-asr/internal/store"
)

// State is the controller's phase, as far as the key tap cares.
type State int

const (
	Idle         State = iota
	Recording          // a take records (earlier ones may still transcribe)
	Transcribing       // no take records; a stopped take awaits its text
	Delivering         // no take records; a take's text is being delivered
)

func (s State) String() string {
	return [...]string{"idle", "recording", "transcribing", "delivering"}[s]
}

// Target is where a transcript goes, captured at start.
type Target interface{ String() string }

// Deliverer captures the target at start and later delivers text to it. A
// Deliver error means the text was left on the clipboard instead. Submit
// presses Enter in the target after a successful Deliver.
type Deliverer interface {
	Capture() Target
	Deliver(t Target, text string) error
	Submit(t Target) error
}

// ClipDeliverer is a Deliverer that can leave on the clipboard other than
// what it delivers: an agent's both copy goes to the agent while the
// clipboard holds the take's text, what a paste or a resend gives.
type ClipDeliverer interface {
	DeliverClip(t Target, text, clip string) error
}

// StreamDeliverer is a phone keyboard's Deliverer: it receives the take's
// text together with how many chunks failed (a hole) and how many 16 kHz
// samples the Mac heard for this take (the phone's proof that the text covers
// everything it sent).
type StreamDeliverer interface {
	DeliverStream(t Target, text string, failed, samples int) error
}

// ErrMaybeSent marks a Deliver error after which the text may have reached
// the target anyway: a send command that ran out of time.
var ErrMaybeSent = l10n.Err("可能已发送", "may have been sent")

var ErrUnconfirmedPaste = fmt.Errorf("%w: paste not confirmed", ErrMaybeSent)
var ErrClipboardBusy = errors.New("previous paste still owns the clipboard")

// CursorCapturer is a Deliverer whose Capture may name a target other than
// where the user is typing (the desk keypad's locked Telegram target);
// CaptureCursor captures where the user is typing.
type CursorCapturer interface {
	CaptureCursor() Target
}

// EndTarget chooses a captured destination from the recording's stop mode.
// A later Enter may submit a cursor paste, without changing its destination.
type EndTarget interface {
	ForEnd(send bool) Target
}

// ReadBacker is a Deliverer that can read a target back after a delivery:
// whole, short or unknown, and why; "" when the target has nothing to read.
type ReadBacker interface {
	Received(t Target, text string) (verdict, why string)
}

// View is what the overlay shows; the zero View hides it.
type View struct {
	// Quality is the recording take's waveform; nil when nothing records.
	Quality func() []audio.Quality
	// Warming says the recording take's Bluetooth input has delivered only
	// digital silence so far: the headset is still switching into call mode
	// and what is said now is lost.
	Warming bool
	// NoSignal says the recording take's input has delivered digital silence
	// for audio.DeadAfter (audio.BluetoothWarmup while warming) up to now; it
	// holds until a live block arrives.
	NoSignal bool
	// Device names the recording take's input ("Handheld BT"), or the
	// transcribing take's input while nothing records; "" when the source
	// does not say.
	Device string
	// DeviceNote is non-empty when the input is a fallback because the
	// pinned device was not connected.
	DeviceNote string
	// BackupDevice names the live backup input recording beside the main
	// track ("Boom Mic"); "" when no backup is active.
	BackupDevice string
	// FromBackup is true once a take switched to decoding its whole audio
	// from its backup track because the main input was never heard.
	FromBackup bool
	// Live is what the recording take's stream has recognised so far, any
	// of it subject to change; nil when its engine does not say (asr.Live).
	// It is for showing only: the take delivers its final text alone.
	Live func() string
	// Started is when the newest take still on its way was stopped; zero
	// when there is none.
	Started time.Time
	// Send says that take presses Enter after its paste.
	Send       bool
	Delivering bool
	// Refining says a take's text is recognised and waits on the model step,
	// however long that takes: Started is then that take's stop and Live
	// gives its text as recognised, unless a take records. Nothing of the
	// take is delivered before the answer.
	Refining bool
	// EscCancels says Esc cancels that take's wait (Controller.Waiting): it
	// is the Mac's own and no take of the Mac's records. A take a phone
	// streams waits with it false.
	EscCancels bool
	// Target names a locked destination; empty for an ordinary Mac take.
	Target string
	// Estimate is the time left until that take's text is ready; 0 when it
	// cannot be estimated yet.
	Estimate func() time.Duration
}

// RefineInput is a take as the model step gets it: its text after the post
// chain, and where it will be delivered, as its record names that (nil when
// the target does not say).
type RefineInput struct {
	Text   string
	Target *store.Target
	// Screen is what Controller.Screen got as the take started; nil when
	// the screen source is off.
	Screen *refine.Screen
	// Parts is what the text sources (Controller.Sources) read from the
	// take's target at its stop; nil when they are off.
	Parts []refine.Part
}

// RefineStep is the model step for one take: its one model call.
type RefineStep struct {
	// Run makes the call and gives the text to deliver and the refine line
	// to record. It returns when the model has answered, the call has
	// failed, or ctx is cancelled; nothing else ends it. A line with a Why
	// says there is no answer to use: the take is held, not delivered.
	Run func(ctx context.Context, in RefineInput) (string, *store.Event)
	// Aside reports whether a take for target is delivered as recognised
	// whatever the model answers. Such a take does not wait: it is delivered
	// at once, and the call finishes beside it, for the record. nil: never.
	Aside func(target *store.Target) bool
}

// UI shows the controller's state; the overlay implements it. Flash shows a
// message for a moment over whatever the last View shows; Alert shows a
// failure the same way, for longer.
type UI interface {
	Show(v View)
	Flash(msg string)
	Alert(msg string)
}

// Notifier is an optional UI method for a non-blocking informational notice
// (such as a delivered take rescued by the backup microphone): it stays
// readable while idle, yields immediately to any Alert or new recording, and
// is never shown over an active recording.
type Notifier interface {
	Notice(msg string)
}

// Chunker cuts a stream into chunks; audio.Chunker is the real one.
type Chunker interface {
	Push(s []int16) []audio.Cut
}

// Controller owns the takes.
type Controller struct {
	NewSource  func() audio.Source
	NewChunker func() Chunker // nil: audio.Chunker with its defaults
	ASR        asr.Transcriber
	// Stream, when set, is the primary engine: each take streams to it as it
	// records, and its text is the take's. ASR then transcribes a take whose
	// stream failed, from the take's WAV, and recovered takes.
	Stream asr.Streamer
	// Tee, when set, is called as a take starts; the TakeTee it returns (nil:
	// none) gets a copy of the take.
	Tee  func(base string) TakeTee
	Post post.Chain
	// Names, when set, runs on a dictated take's text after Post and gives
	// the text to deliver, and the names line to record when it fired (nil:
	// none). The take's .txt keeps the text before it. It is not called for
	// a take the model step runs on: a take meets a model once.
	Names func(ctx context.Context, text string) (string, *store.Event)
	// Refine, when set, is asked for each dictated take once its text is
	// ready: nil when the model step is off for this take, else its step.
	// While the call runs the take waits, with no time limit, and the view
	// says so (View.Refining); Cancel ends the wait and the take ends
	// cancelled; SkipFrom ends it and the take goes out as recognised. A
	// call with no answer to use holds the take. The take's .txt keeps the
	// text before the step.
	Refine func() *RefineStep
	// Warm, when set, is called on its own goroutine as each take starts:
	// it opens what the take's end will use, the model step's connection.
	Warm func()
	// Screen, when set, is asked as each take dictated at the Mac starts:
	// nil when the model step's screen source is off, else the capture of
	// the window in front, already running while the take records, as the
	// call that waits for it. What it got goes to the take's model step
	// (RefineInput.Screen). A take spoken on the phone (StartStream) is not
	// made at the Mac's screen and never asks.
	Screen func() func(context.Context) *refine.Screen
	// Sources, when set, is asked as each take dictated at the Mac starts:
	// nil when the model step's text sources are off, else the call that
	// reads them from the take's locked target at its stop, before the step
	// runs. What they read goes to the step (RefineInput.Parts). A take
	// spoken on the phone never asks.
	Sources     func() func(context.Context, Target) []refine.Part
	Deliver     Deliverer
	UI          UI
	Store       store.Store
	ChunkDir    string        // chunk WAVs, removed once a take's text is saved
	MaxDuration time.Duration // auto-stop per take; 0 = none
	WholeMax    time.Duration // a take this long or shorter is decoded whole at stop; 0 streams every take
	OnState     func(State)   // tells the key tap which keys to take; called under the controller's lock
	// OnView hears the state and its matching view together, under the lock.
	OnView func(State, View)
	// OnDone, when set, is called with a take's base once its final line
	// (hold or deliver) is on disk, outside the controller's lock.
	OnDone func(base string)
	Now    func() time.Time // clock for file names
	// NewBackup, when set, gives a take's backup track for its main source,
	// which has started; nil when that source has none. The backup records
	// beside the main track into Store's backup/<name>.wav, which no listing
	// of the store's takes reads, and stops with it. At stop it is removed
	// unless the main track delivered nothing for a while: over the whole
	// take, digital silence that turned the no-signal notice on, a Bluetooth
	// input's warm-up, or the time after its last block when its stream
	// ended on its own. Where the backup holds a voice over such a span, the
	// take is decoded with the backup's audio in that span's place; what the
	// main track recorded elsewhere is decoded as it is.
	NewBackup func(main audio.Source) audio.Source
	// KeepBackup, when set and true as a take starts, keeps the take's
	// backup track whatever the main track did, with the input it opened
	// as backup/<name>.input.json: the two inputs can then be compared over
	// every take. The take is decoded and delivered as without it.
	KeepBackup func() bool
	// OnChunks, when set, gets a finished take's chunks in order, before
	// the take is delivered: a meeting keeps each chunk's time and text.
	OnChunks func(take string, chunks []Chunk)
	// Ctx is the ASR calls' context; nil is context.Background. Once it is
	// done, each chunk still queued fails with its error at once.
	Ctx context.Context
	// Engine and Model name the primary engine, ChunkEngine the chunk ASR
	// ("" is Engine), Build this build: the start and text lines carry them.
	Engine, Model, ChunkEngine, Build string
	// Sound, when set, plays one system sound; it is called once for each
	// take that becomes undelivered, and never for a cancel.
	Sound func()
	// HotkeyKey is the tap key's name in the resend hotkey's hint on a
	// flash; empty names the default tap key, 右Option.
	HotkeyKey string

	mu       sync.Mutex
	state    State
	owner    string        // the owner OnState last saw with state (Published)
	keys     State         // the key phase OnState last saw (KeyPhase)
	waits    bool          // what OnState last saw of Waiting
	refining string        // what OnState last saw of Refining, joined
	rec      *take         // the recording take
	finished []*take       // stopped, not yet delivered, oldest first; cancelled ones too
	last     chan struct{} // closed when the newest take is done delivering
	seq      int           // takes started
	shown    viewKey
	wg       sync.WaitGroup // takes and recoveries in flight
	inflight atomic.Int64   // recoveries, resends, re-transcriptions and delivery-lock holders in flight
	// recovering: takes Recover transcribes whose text line is not on disk
	// yet, by base, with when each started
	recovering map[string]time.Time
	pub        atomic.Pointer[published]
	prev       string    // the newest take's base
	prevStop   time.Time // when it stopped
	// cancelled: the newest of the Mac's own takes to end was cancelled; a
	// Return with no Mac take recording is then the app's. A take a phone
	// streams neither sets nor clears it.
	cancelled  bool
	heldDrafts []heldDraft // incomplete takes pasted without Enter; guards queued Enters to the same input

	resending      map[string]bool // takes a resend is delivering, by base
	retranscribing map[string]bool // takes a re-transcription is decoding, by base
	// rerefining: takes the model step runs on again, by base, each with
	// the cancel of its call; not in flight for Busy, Close cancels them
	rerefining map[string]context.CancelFunc
	hotkeying  atomic.Bool // a hotkey paste is under way
	rmu        sync.Mutex  // a re-transcription's count of the record's lines and its append

	// closing, once set, refuses every take start, resend and
	// re-transcription, and is the words a refused start flashes (Close)
	closing atomic.Pointer[string]
	omu     sync.Mutex
	open    map[*take]bool // takes started and not yet done, for Interrupt

	lockOnce sync.Once
	dlock    chan struct{} // the delivery lock: one token

	qmu        sync.Mutex
	live, bg   []*chunk // ASR queue; background chunks wait while a take is on its way
	wake       chan struct{}
	workerOnce sync.Once
	// yield cancels the background chunk the worker decodes, nil when it
	// decodes none; yielded: a take started meanwhile and cancelled it.
	// Guarded by qmu.
	yield   context.CancelFunc
	yielded bool

	est estimator
}

// TakeTee receives a take beside the primary engine — a comparison. Its
// methods are called on the take's path and must return at once.
type TakeTee interface {
	Write(s []int16) // each block as it is recorded
	// End: the take's audio is complete, stopped at stopped (a tap, Enter,
	// Esc, auto-stop, or the stream's end); wav is its closed WAV, "" when
	// the take was too short and is removed — Done then never comes.
	End(stopped time.Time, wav string, samples int)
	Done(r TakeResult) // the primary's text is known
}

// TakeResult is the primary engine's answer for a take.
type TakeResult struct {
	Raw, Text string        // the primary's text, before and after the post chain
	Failed    int           // chunks without text: Raw is partial or empty
	Latency   time.Duration // from stop to text
	StreamErr error         // the streaming primary failed; Raw is the chunk ASR's
}

// take is one recording from start to delivery.
type take struct {
	target  *pending  // what had focus at the tap
	sink    Deliverer // nil uses the controller's Mac delivery target
	tapAt   time.Time
	src     audio.Source
	stream  asr.Stream // the streaming primary's; nil with a chunk primary
	tee     TakeTee
	levels  *audio.Levels
	file    *store.Take
	chunker Chunker
	seq     int                                  // start order; the ASR takes older takes' chunks first
	base    string                               // the take's path without extension
	dir     string                               // its chunk WAVs
	chunks  []*chunk                             // appended by the take's own goroutine only
	pending atomic.Int64                         // samples queued and not yet transcribed
	turn    chan struct{}                        // closed when the take before is done delivering
	next    chan struct{}                        // closed when this take is done delivering
	screen  func(context.Context) *refine.Screen // Controller.Screen's, nil when the source is off
	// sources is Controller.Sources', nil when the text sources are off.
	sources func(context.Context, Target) []refine.Part
	// parts gets what sources read as the take stopped (readSources); nil
	// when sources is or the take was cancelled while recording.
	parts  chan []refine.Part
	auto   *time.Timer
	backup *backup // nil without NewBackup
	// ctx is a re-transcription's: once it is done, the take's chunks fail
	// with its error. nil for any other take.
	ctx context.Context
	// unpressed: no press at the Mac started it — a phone, its keyboard or a
	// watch did (StartFrom). It is cancelled, WhyNoSpeech, when its first
	// audio.SpeechWindow holds no voice (audio.Opening). A take a phone
	// streams (StartStream) is the phone's to judge.
	unpressed bool
	// first is when the main track's first block arrived, zero until then;
	// the backup is lined up by it. Written and read by record's goroutine.
	first time.Time
	bt    bool // main input is Bluetooth (immutable)
	// fromBackup: the backup's audio is queued in place of the main track's
	// dead spans; set on the take's own goroutine before finish.
	fromBackup        bool
	backupWhole       bool          // main was never heard: the whole take came from backup
	backupHadNoSignal bool          // main raised no_signal during the take
	backupUsed        time.Duration // duration of backup audio spliced into the take
	backupComplete    bool          // every dead span is covered by a healthy backup
	backupCutShort    bool          // backup errored/ended early before a dead span ended
	backupMissing     time.Duration // audio uncovered past where a failing backup ended early
	backupErr         error         // backup source/WAV error or premature stop
	backupWhy         string        // single-line reason for backupErr
	captureErr        error         // final capture result, including a failure discovered during Stop
	wavReadErr        error         // WAV could not be read after a dead stretch was found
	gaps              []interval    // stretches of the take recorded on neither microphone
	// writeErr: the WAV's failed write, after which no block reached it; set
	// on the take's own goroutine before finish.
	writeErr error
	// interrupted: Interrupt closed its WAV and wrote its last lines; the
	// recording goroutine ends without a line of its own
	interrupted atomic.Bool
	// stopLine is the stop line it writes once its start line is on disk,
	// published as it is stopped. Interrupt, which never waits for
	// Controller.mu, reads it.
	stopLine atomic.Pointer[store.Event]
	// paste orders the take's paste against Interrupt: finish moves it from 0
	// to pasteBegun just before Deliver, and back to 0 when Deliver fails;
	// Interrupt moves it from 0 to pasteBarred. Whichever moves it first
	// decides: a barred take is never pasted, and Interrupt marks a take
	// whose paste has begun delivery_cut.
	paste atomic.Int32

	jmu     sync.Mutex    // orders the record's first lines
	startEv store.Event   // the start line, less its target
	started bool          // the start line is written; guarded by jmu
	early   []store.Event // lines noted before the start line; guarded by jmu
	logged  chan struct{} // closed once the start line and early are on disk

	// guarded by Controller.mu
	kind         string    // what stopped it: a stop line's kind
	via          string    // where the stop came from: a stop line's via ("" a key)
	recAt        time.Time // when it started recording
	warming      bool      // a Bluetooth input with no live sample yet (View.Warming)
	noSignal     bool      // View.NoSignal
	device       string    // View.Device
	deviceNote   string    // View.DeviceNote
	backupDevice string    // View.BackupDevice
	targetLabel  string    // View.Target, once capture is ready
	send         bool      // press Enter after delivery
	enterAt      time.Time // when Enter was pressed for this take
	sealed       bool      // delivery has decided on send
	delivering   bool
	refining     bool   // the take waits on the model step's call (View.Refining)
	heard        string // the text that call works on
	unrefine     func() // cancels that call; nil when the take does not wait on one
	skipped      bool   // SkipFrom: the call is dropped and the take goes out as recognised
	cancelled    bool   // Esc: transcribed and kept as cancelled, never delivered
	stopAt       time.Time
	why          string // non-empty when the stream ended on its own
}

// A take's paste state (take.paste).
const (
	pasteBegun  = 1 // Deliver is called: the text may land
	pasteBarred = 2 // Interrupt marked the take: it is never pasted
)

// Chunk is one piece of a finished take as the ASR returned it.
type Chunk struct {
	Offset time.Duration // where it starts in the take
	Length time.Duration
	// Start, End: the chunk is the take's samples [Start, End).
	Start, End int
	// From, To: the kinds of its first and last edge (audio.EdgeStart …
	// audio.EdgeWhole).
	From, To string
	Raw      string // the ASR's text
	Text     string // Raw after the post chain
	Err      error  // the ASR failed on it; Raw and Text are empty
}

// chunk is a piece of a take on its way through the ASR.
type chunk struct {
	t        *take
	n        int
	wav      string
	offset   int // samples from the take's start
	samples  int
	from, to string // edge kinds, as Chunk's
	whole    bool   // the whole take, decoded as one window
	text     string
	err      error
	done     chan struct{}
}

// State reports the current phase.
func (c *Controller) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// Toggle starts a take when none records, else stops the recording one to
// paste. Earlier takes still transcribing carry on. It is the key tap's;
// ToggleFrom names another trigger.
func (c *Controller) Toggle() { c.ToggleFrom("tap") }

// ToggleFrom is Toggle for a take started by trigger (tap, ctl or replay),
// which its start line records.
func (c *Controller) ToggleFrom(trigger string) { c.ToggleAt(trigger, time.Now()) }

// ToggleAt is ToggleFrom with the time of the key event that asked for it,
// which a take's start line records as tap_at.
func (c *Controller) ToggleAt(trigger string, at time.Time) {
	c.ToggleAtWithCapture(trigger, at, nil)
}

// ToggleAtWithCapture is ToggleAt with a destination decision made by the
// input source. Capture still runs asynchronously alongside audio startup.
func (c *Controller) ToggleAtWithCapture(trigger string, at time.Time, capture func() Target) {
	c.toggleAt(trigger, at, capture, nil)
}

// ToggleKeypadAt acts on a tap only while the recording identity seen at
// key-down still matches. Empty means the gesture began with no recording.
func (c *Controller) ToggleKeypadAt(at time.Time, capture func() Target, recording string) {
	c.toggleAt("keypad", at, capture, &recording)
}

func (c *Controller) toggleAt(trigger string, at time.Time, capture func() Target, recording *string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if recording != nil {
		current := ""
		if c.rec != nil {
			current = filepath.Base(c.rec.base)
		}
		if current != *recording {
			return
		}
	}
	if c.rec == nil {
		_ = c.startWithLocked(trigger, at, nil, nil, capture, false) // the overlay shows why it did not start
		return
	}
	via := ""
	if trigger == "ctl" {
		via = "ctl"
	}
	if !mayEnd(c.rec, via, false) {
		c.UI.Flash(MsgStreamTake())
		return
	}
	c.stopFromLocked(via)
}

// MsgStreamTake is the flash when a Mac key or the Mac's own control would
// end a take an iPhone keyboard streams: that take is ended on the keyboard.
func MsgStreamTake() string {
	return l10n.T("iPhone 键盘正在录音，请在键盘上结束", "The iPhone keyboard is recording: end it on the keyboard")
}

// Owners of a take, as Published reports them.
const (
	OwnerMac    = "mac"    // started on the Mac: its key, menu, control socket, a phone or watch command
	OwnerStream = "stream" // a phone streams it (StartStream) and receives its text
)

// ViaExit is the via of the menu's quit and restart, which end what records
// before the process exits (StopFrom, CancelFrom).
const ViaExit = "exit"

// mayEnd reports whether a stop or send (cancel false) or a cancel from via
// may end t. Any caller may end a take of the Mac's own. A take a phone
// streams is ended by the keyboard connection alone (remote checks it is the
// owning one), and stopped — never cancelled — by the exit drain, so its
// text still reaches the phone; the Mac's keys, its menu and control socket
// and the phone or watch commands leave it recording.
func mayEnd(t *take, via string, cancel bool) bool {
	return t.sink == nil || via == "keyboard" || via == ViaExit && !cancel
}

// ownerOf is t's owner, fixed for its life.
func ownerOf(t *take) string {
	if t.sink != nil {
		return OwnerStream
	}
	return OwnerMac
}

// StopFrom stops the recording take to paste, as a tap does, and never
// starts one. via names where the stop came from on its stop line ("menu",
// "ctl"); id, when set, is the take the caller was shown: another take is
// left recording. It reports false when it stopped nothing. The take
// delivers to the target it locked at its start.
func (c *Controller) StopFrom(via, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.endableLocked(via, id, false) {
		return false
	}
	c.stopFromLocked(via)
	return true
}

// ErrClosing wraps StartFrom's refusal once Close has refused every start.
var ErrClosing = errors.New("megavoice is exiting")

// StartFrom starts a take for trigger ("iphone", "watch"), which its start
// line records, and never stops one: while a take records it refuses with
// ErrRecording. It returns the new take's id, or why no take started (the
// overlay shows it too). The take locks what has focus now as its target.
func (c *Controller) StartFrom(trigger string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rec != nil {
		return "", ErrRecording
	}
	if err := c.startWithLocked(trigger, time.Now(), nil, nil, nil, true); err != nil {
		return "", err
	}
	return filepath.Base(c.rec.base), nil
}

// StartStream records a supplied source and delivers only to its sink. It
// neither opens the Mac's input nor captures its focus or backup microphone.
func (c *Controller) StartStream(src audio.Source, sink Deliverer, trigger string) (string, error) {
	if src == nil || sink == nil {
		return "", errors.New("stream source and sink are required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rec != nil {
		return "", ErrRecording
	}
	if err := c.startWithLocked(trigger, time.Now(), src, sink, nil, false); err != nil {
		return "", err
	}
	return filepath.Base(c.rec.base), nil
}

// SendFrom stops the recording take to paste and press Enter, as a Return
// while it records does, and never starts one. via and id are StopFrom's. It
// reports false when it stopped nothing.
func (c *Controller) SendFrom(via, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.endableLocked(via, id, false) {
		return false
	}
	c.rec.send = true
	c.rec.enterAt = time.Now()
	c.rec.via = via
	c.stopLocked("enter", "")
	return true
}

// recordingLocked reports whether a take records, and is id when id is set.
func (c *Controller) recordingLocked(id string) bool {
	return c.rec != nil && (id == "" || filepath.Base(c.rec.base) == id)
}

// endableLocked reports whether a stop or send (cancel false) or a cancel
// from via may end the recording take: one records, it is id when id is
// set, and via may end it (mayEnd).
func (c *Controller) endableLocked(via, id string, cancel bool) bool {
	return c.recordingLocked(id) && mayEnd(c.rec, via, cancel)
}

func (c *Controller) stopFromLocked(via string) {
	c.rec.via = via
	c.stopLocked("tap", "")
}

// published is what the controller shows to callers that must never wait
// for its mutex — the main thread, where the menu and the key tap run, and
// an exit that must happen whatever the controller is doing. updateLocked
// writes it.
type published struct {
	takes bool      // a take records or is on its way
	id    string    // the recording take; "" when none records
	recAt time.Time // when it started
	phase State
	owner string // the owner of the take that defines phase; "" when idle
	keys  State  // the phase of the Mac's own takes (KeyPhase)
	waits bool   // Waiting
	// refining: the takes waiting on the model step's call that a skip may
	// still end (Refining), oldest first
	refining     []string
	device       string // the recording take's main input name
	backupDevice string // the recording take's live backup input name
	noSignal     bool   // the recording take's main input is digitally silent
}

func (c *Controller) published() published {
	if p := c.pub.Load(); p != nil {
		return *p
	}
	return published{}
}

// Published reports the phase, the recording take's id and how long it has
// recorded ("" and 0 when none records), and the owner of the take that
// defines the phase: the recording take's; with none recording, OwnerMac
// while a take of the Mac's own is on its way, else OwnerStream; "" when
// idle. One snapshot, never waiting for the controller's mutex; OnState runs
// after it is stored.
func (c *Controller) Published() (phase State, id string, elapsed time.Duration, owner string) {
	p := c.published()
	if p.id != "" {
		elapsed = time.Since(p.recAt)
	}
	return p.phase, p.id, elapsed, p.owner
}

// KeyPhase is the phase of the Mac's own takes alone — every take but one a
// phone streams: what the key tap takes Return and Esc for, since a take a
// phone streams is not the Mac keys' to end. A phone's take recording while
// an earlier Mac take transcribes reads Transcribing, so Return still turns
// that take into a send. It never waits for the controller's mutex.
func (c *Controller) KeyPhase() State { return c.published().keys }

// Waiting reports whether Esc is a take's: no take of the Mac's records and
// one of the Mac's own waits on the model step, which Cancel then cancels. Like
// KeyPhase it never waits for the controller's mutex, and OnState runs after
// it is stored.
func (c *Controller) Waiting() bool { return c.published().waits }

// Refining is the takes waiting on the model step's call that SkipFrom may
// still end, oldest first: a cancelled or skipped take is not one. Like
// Published it never waits for the controller's mutex, and OnState runs
// after it changes.
func (c *Controller) Refining() []string { return c.published().refining }

// Recording reports the recording take's id and how long it has recorded,
// or ok false. It never waits for the controller's mutex.
func (c *Controller) Recording() (id string, d time.Duration, ok bool) {
	p := c.published()
	if p.id == "" {
		return "", 0, false
	}
	return p.id, time.Since(p.recAt), true
}

// RecordingDevice reports the recording take's main input name, live backup
// input name, and whether the main input currently has no signal. It never
// waits for the controller's mutex.
func (c *Controller) RecordingDevice() (device, backup string, noSignal bool) {
	p := c.published()
	return p.device, p.backupDevice, p.noSignal
}

// Enter handles a Return the key tap took from the app: while a take records
// it stops that take to paste and send; otherwise it turns the newest take
// still on its way from a paste into a send. It reports false when no take
// can use it (no take on its way, delivery past the point of sending, or a
// cancel with no take stopped since), so the caller passes it on: a Return
// after a cancel is the app's, and never turns an earlier take into a send.
func (c *Controller) Enter() bool {
	ok, _ := c.EnterWhy()
	return ok
}

// EnterWhy is Enter, saying why no take used the Return: "after a cancel",
// "no take on its way", "past delivery", or "stream" when only takes a phone
// streams could use it (mayEnd), which it leaves as they are. The take it
// stops or sends is the Mac's own: the recording one, else the newest still
// on its way, past any take a phone streams.
func (c *Controller) EnterWhy() (used bool, why string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancelled && (c.rec == nil || c.rec.sink != nil) { // no Mac take records
		return false, "after a cancel"
	}
	why = "no take on its way"
	if c.rec != nil {
		if mayEnd(c.rec, "", false) {
			c.rec.send = true
			c.rec.enterAt = time.Now()
			c.stopLocked("enter", "")
			return true, ""
		}
		why = OwnerStream
	}
	for i := len(c.finished) - 1; i >= 0; i-- {
		t := c.finished[i]
		switch {
		case t.cancelled:
			continue
		case !mayEnd(t, "", false):
			why = OwnerStream
			continue
		case t.sealed:
			if why != OwnerStream {
				why = "past delivery"
			}
			continue
		}
		if !t.send {
			t.send = true
			t.enterAt = time.Now()
			log.Printf("session: Enter while %s — %s will send", c.state, filepath.Base(t.base))
			c.note(t, store.Event{Ev: "send_on"})
			c.updateLocked()
		}
		return true, ""
	}
	return false, why
}

// Cancel ends the recording take without delivering it; its audio and text
// are still kept, and it ends cancelled once its stream has drained. It is
// in flight (Busy) until its text is saved, but not in State: no key is
// taken for it. Earlier takes carry on. With no take of the Mac's recording
// it cancels the newest take of the Mac's waiting on the model step, the
// one the overlay shows: the call is dropped and the take ends cancelled,
// its audio and text kept. It is the key's, and leaves a take a phone
// streams as it is; CancelFrom names another source.
func (c *Controller) Cancel() { c.CancelFrom("", "") }

// CancelFrom is Cancel from via ("menu", "ctl"), which its stop line
// records; id, when set, is the take the caller was shown, as StopFrom's:
// the recording take, or one waiting on the model step. It reports false
// when it cancelled nothing, as StopFrom's.
func (c *Controller) CancelFrom(via, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.endableLocked(via, id, true) {
		return c.cancelWaitingLocked(via, id)
	}
	c.cancelLocked(via, "")
	return true
}

// WhyNoSpeech is the why of the stop line of a take cancelled because it
// started without a press and held no voice in its first audio.SpeechWindow.
const WhyNoSpeech = "no_speech"

// MsgNoSpeech is the overlay's flash as such a take is cancelled.
func MsgNoSpeech() string {
	return l10n.F("%.0f 秒没听到说话，已取消录音", "No speech in %.0f s: recording cancelled", audio.SpeechWindow.Seconds())
}

// cancelLocked cancels the recording take: its stop line is a cancel from
// via, with why when the take ended on its own (WhyNoSpeech).
func (c *Controller) cancelLocked(via, why string) {
	r := c.rec
	c.rec = nil
	if r.sink == nil {
		c.cancelled = true
	}
	r.cancelled = true
	r.kind, r.via, r.why = "cancel", via, why
	r.stopLine.Store(&store.Event{Ev: "stop", Kind: "cancel", Why: why, Via: via})
	r.stopAt = time.Now()
	c.prevStop = r.stopAt
	if r.auto != nil {
		r.auto.Stop()
	}
	c.finished = append(c.finished, r)
	go r.src.Stop()
	r.backup.stop()
	if why != "" {
		log.Printf("session: cancelled %s: %s", filepath.Base(r.base), why)
	} else {
		log.Printf("session: cancelled %s%s", filepath.Base(r.base), fromVia(via))
	}
	c.updateLocked()
}

// waitingLocked is the newest take waiting on the model step that a cancel
// from via may end: id's when id is set, else any, unless a take records
// that the same cancel ends instead (a take a phone streams leaves the
// Mac's Esc to a waiting take); nil when there is none.
func (c *Controller) waitingLocked(via, id string) *take {
	if id == "" && c.rec != nil && mayEnd(c.rec, via, true) {
		return nil
	}
	for i := len(c.finished) - 1; i >= 0; i-- {
		t := c.finished[i]
		if t.refining && !t.cancelled && !t.skipped && mayEnd(t, via, true) && (id == "" || filepath.Base(t.base) == id) {
			return t
		}
	}
	return nil
}

// cancelWaitingLocked cancels the take waiting on the model step
// (waitingLocked): its call is dropped, and finish ends it cancelled. A
// Return that follows the cancel of the Mac's newest take is the app's, as
// after the cancel of a recording.
func (c *Controller) cancelWaitingLocked(via, id string) bool {
	t := c.waitingLocked(via, id)
	if t == nil {
		return false
	}
	t.cancelled = true
	t.unrefine()
	later := c.finished[slices.Index(c.finished, t)+1:]
	if t.sink == nil && (c.rec == nil || c.rec.sink != nil) && !slices.ContainsFunc(later, func(o *take) bool { return o.sink == nil }) {
		c.cancelled = true
	}
	log.Printf("session: cancelled %s%s while it waited on the model", filepath.Base(t.base), fromVia(via))
	c.updateLocked()
	return true
}

// SkipFrom ends the model step's wait of take id from via, keeping the
// take: its call is dropped and the take goes to its target as recognised,
// as if the step were off; its refine line says why "skipped". It reports
// false when it ended nothing: id is not waiting on the call — it answered
// already, or the take was cancelled or skipped — and then nothing changes.
// A take a phone streams is skipped only from the keyboard, as it is
// cancelled.
func (c *Controller) SkipFrom(via, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == "" {
		return false
	}
	var t *take
	for _, o := range c.finished {
		if filepath.Base(o.base) == id && o.refining && !o.cancelled && !o.skipped && mayEnd(o, via, true) {
			t = o
		}
	}
	if t == nil {
		return false
	}
	t.skipped = true
	t.unrefine()
	log.Printf("session: skipped the model step of %s%s", id, fromVia(via))
	c.updateLocked()
	return true
}

// MsgRefineSkipped is the flash of a take that went out as recognised
// because its model step was skipped.
func MsgRefineSkipped() string {
	return l10n.T("已跳过转译 · 按识别原文发出", "Model step skipped · sent as recognised")
}

// fromVia is a log line's note of where a stop came from.
func fromVia(via string) string {
	if via == "" {
		return ""
	}
	return " from the " + via
}

// Drain waits until nothing is in flight (Busy is false: every take's final
// line is on disk) or max has passed, and returns what is still in flight
// then, each take as "<id> <state>". It never waits for the controller's
// mutex: idle is answered only with the mutex taken, since a take starting
// holds it before it is published; held at the end, the answer says so in
// place of the takes.
func (c *Controller) Drain(max time.Duration) []string {
	deadline := time.Now().Add(max)
	for {
		if !c.Busy() && c.mu.TryLock() {
			idle := !c.Busy()
			c.mu.Unlock()
			if idle {
				return nil
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !c.mu.TryLock() {
		return []string{"the controller is held: what is in flight is not known"}
	}
	defer c.mu.Unlock()
	var left []string
	if c.rec != nil {
		left = append(left, filepath.Base(c.rec.base)+" recording")
	}
	for _, t := range c.finished {
		st := "transcribing"
		switch {
		case t.cancelled:
			st = "cancelled, transcribing"
		case t.delivering:
			st = "delivering"
		case t.refining:
			st = "waiting on the model"
		}
		left = append(left, filepath.Base(t.base)+" "+st)
	}
	if n := c.inflight.Load(); n > 0 && len(left) == 0 {
		left = append(left, fmt.Sprintf("%d recovery, resend or delivery", n))
	}
	return left
}

// Busy reports whether anything is in flight: a take recording, stopped,
// transcribing (a cancelled one included), waiting for its turn or
// delivering; a recovery; a resend, from its call until its line is written;
// a re-transcription; any holder of the delivery lock. A restart waits for
// it to be false. It never waits for the controller's mutex.
func (c *Controller) Busy() bool {
	return c.published().takes || c.inflight.Load() > 0
}

// ErrDeliveryBusy is LockDelivery's error when another delivery held the
// lock for the whole wait.
var ErrDeliveryBusy = errors.New("another delivery is under way")

// LockDelivery takes the delivery lock, which every path that delivers holds
// from the focus change through the Enter: a take's own turn, a command, the
// hotkey, the page. It waits at most wait (0: until the lock is free) and
// then fails with ErrDeliveryBusy. unlock releases it; calling it twice is
// safe. While it is held the controller is Busy.
func (c *Controller) LockDelivery(wait time.Duration) (unlock func(), err error) {
	c.lockOnce.Do(func() { c.dlock = make(chan struct{}, 1) })
	var timeout <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timeout = t.C
	}
	select {
	case c.dlock <- struct{}{}:
	case <-timeout:
		return func() {}, ErrDeliveryBusy
	}
	end := c.begin()
	var once sync.Once
	return func() {
		once.Do(func() {
			end()
			<-c.dlock
		})
	}, nil
}

// begin counts one piece of work in flight for Busy until the func it
// returns is called.
func (c *Controller) begin() func() {
	c.inflight.Add(1)
	return func() { c.inflight.Add(-1) }
}

// Record appends e to the record of the take at base. A line that cannot be
// written is logged and alerted; the take carries on, its state kept in
// memory. It returns the append's error.
func (c *Controller) Record(base string, e store.Event) error {
	becomes := c.becomesUndelivered(base, e)
	err := c.mark(base, e)
	if becomes {
		c.Sound()
	}
	return err
}

// mark is Record without the sound: Interrupt's process is exiting, and
// Recover sounds once for every take it marks.
func (c *Controller) mark(base string, e store.Event) error {
	err := store.Append(base, e)
	if err != nil {
		log.Printf("session: %s record: %s: %v", filepath.Base(base), e.Ev, err)
		c.UI.Alert(MsgRecordFailed())
	}
	return err
}

// StoreTarget is t as a record's target: what a Target's Record method
// gives; nil for a target without one.
func StoreTarget(t Target) *store.Target {
	rt, ok := t.(interface{ Record() store.Target })
	if !ok {
		return nil
	}
	v := rt.Record()
	return &v
}

// The overlay's words for a take's outcomes.
func MsgRecordFailed() string {
	return l10n.T("行为记录写不进去", "Can't write the take's record")
}
func MsgEmpty() string     { return l10n.T("无语音", "No speech") }
func MsgCancelled() string { return l10n.T("已取消", "Cancelled") }
func MsgASRFailed() string {
	return l10n.T("识别失败 · 已存入历史", "Transcription failed · saved in Recordings")
}
func MsgIncomplete() string {
	return l10n.T("识别不完整 · 已存入历史", "Transcription incomplete · saved in Recordings")
}

// MsgUndelivered: the hotkey's hint follows it.
func MsgUndelivered() string {
	return l10n.T("未送达 · 文字在剪贴板", "Not delivered · text on the clipboard")
}

// MsgResendFailed: a resend of a take that has reached a target failed;
// the take keeps its state, so the hotkey does not take it.
func MsgResendFailed() string {
	return l10n.T("送达失败 · 文字在剪贴板", "Delivery failed · text on the clipboard")
}
func MsgNotSent() string { return l10n.T("已粘贴，未发送 · ", "Pasted, not sent · ") }
func MsgMaybeSent() string {
	return l10n.T("可能已发送 · 文字在剪贴板", "May have been sent · text on the clipboard")
}
func MsgSaveFailed() string {
	return l10n.T("录音写不进硬盘", "Can't save the recording to disk")
}
func MsgStreamCut() string { return l10n.T("录音中断", "Recording cut off") }

// cancelledMsg is the flash of a cancelled take d long.
func (c *Controller) cancelledMsg(d time.Duration) string {
	return fmt.Sprintf("%s %s · %s", MsgCancelled(), Clock(d), c.hint())
}

// deliverFailedMsg is the alert of a take left undelivered.
func (c *Controller) deliverFailedMsg() string { return MsgUndelivered() + " · " + c.hint() }

// Clock writes d as m:ss.
func Clock(d time.Duration) string {
	s := int(d.Round(time.Second) / time.Second)
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// pending is a target being captured on its own goroutine.
type pending struct {
	done chan struct{}
	t    Target
}

// capture starts Deliver.Capture on its own goroutine, so the focus it reads
// is the one at the tap however long it takes to answer.
func (c *Controller) captureWith(sink Deliverer) *pending {
	return capture(sink.Capture)
}

func capture(f func() Target) *pending {
	p := &pending{done: make(chan struct{})}
	go func() {
		p.t = f()
		close(p.done)
	}()
	return p
}

// get waits for the captured target. Never call it under c.mu.
func (p *pending) get() Target {
	<-p.done
	return p.t
}

// releaseLater releases a target the take will not use once it is captured.
func (c *Controller) releaseLater(p *pending) {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		release(p.get())
	}()
}

// startLocked locks the target — what has focus as the tap lands — while it
// starts the stream and opens the take's WAV; the start line is written once
// the target is known (logStart). tapAt is the key event's time. It returns
// why no take started, which the overlay has shown.
// startWithLocked starts a take. unpressed marks a take no press at the Mac
// started (take.unpressed).
func (c *Controller) startWithLocked(trigger string, tapAt time.Time, src audio.Source, sink Deliverer, captureTarget func() Target, unpressed bool) error {
	if msg := c.closing.Load(); msg != nil {
		log.Printf("session: start refused: %s", *msg)
		c.UI.Flash(*msg)
		return fmt.Errorf("%w: %s", ErrClosing, *msg)
	}
	var target *pending
	if sink == nil {
		if captureTarget != nil {
			target = capture(captureTarget)
		} else {
			target = c.captureWith(c.Deliver)
		}
		src = c.NewSource()
	} else {
		target = c.captureWith(sink)
	}
	ch, err := src.Start(context.Background())
	if err != nil {
		c.releaseLater(target)
		log.Printf("session: start: %v", err)
		c.UI.Flash(err.Error())
		return err
	}
	recAt := time.Now()
	file, err := c.Store.Begin(c.now())
	if err != nil {
		c.releaseLater(target)
		go func() {
			src.Stop()
			for range ch {
			}
		}()
		log.Printf("session: start: %v", err)
		c.UI.Alert(MsgSaveFailed())
		return fmt.Errorf("%s: %w", MsgSaveFailed(), err)
	}
	bt, device, deviceNote := false, "", ""
	if d, ok := src.(audio.Described); ok {
		in := d.Input()
		bt, device, deviceNote = in.Bluetooth(), in.DeviceName(), in.Note
		if err := c.Store.SaveInput(file.Base(), in); err != nil {
			log.Printf("session: %s.input.json: %v", file.Base(), err)
		}
	}
	r := &take{
		target:     target,
		sink:       sink,
		tapAt:      tapAt,
		logged:     make(chan struct{}),
		src:        src,
		levels:     audio.NewLevels(200, audio.FloorBlocks),
		file:       file,
		chunker:    c.newChunker(),
		base:       file.Base(),
		dir:        filepath.Join(c.chunkDir(), filepath.Base(file.Base())),
		turn:       c.last,
		next:       make(chan struct{}),
		bt:         bt,
		warming:    bt,
		device:     device,
		deviceNote: deviceNote,
		recAt:      recAt,
		unpressed:  unpressed,
	}
	if c.Stream != nil {
		r.stream = c.Stream.Open()
	}
	if c.Tee != nil {
		r.tee = c.Tee(r.base)
	}
	if c.Warm != nil {
		go c.Warm()
	}
	if c.Screen != nil && c.OnChunks == nil && sink == nil {
		r.screen = c.Screen()
	}
	if c.Sources != nil && c.OnChunks == nil && sink == nil {
		r.sources = c.Sources()
	}
	c.seq++
	r.seq = c.seq
	if r.turn == nil {
		r.turn = make(chan struct{})
		close(r.turn)
	}
	c.last = r.next
	c.rec = r
	if c.NewBackup != nil && sink == nil {
		r.backup = c.startBackup(r, src)
	}
	start := store.Event{At: time.Now(), Ev: "start", Trigger: trigger, TapAt: tapAt, Engine: c.Engine, Model: c.Model, Build: c.Build}
	if c.prev != "" {
		start.Prev = &store.Prev{ID: filepath.Base(c.prev), GapS: seconds(time.Since(c.prevStop))}
	}
	c.prev = r.base
	r.startEv = start
	c.omu.Lock()
	if c.open == nil {
		c.open = map[*take]bool{}
	}
	c.open[r] = true
	c.omu.Unlock()
	if c.MaxDuration > 0 {
		r.auto = time.AfterFunc(c.MaxDuration, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.rec == r {
				log.Printf("session: auto-stop after %v", c.MaxDuration)
				c.stopLocked("auto", "")
			}
		})
	}
	c.wg.Add(1)
	go c.run(r, ch)
	from := ""
	if d, ok := src.(interface{ Device() string }); ok && d.Device() != "" {
		from = " from " + d.Device()
	}
	log.Printf("session: recording %s%s", filepath.Base(r.base), from)
	go c.logStart(r)
	c.updateLocked()
	if n, ok := src.(interface{ Note() string }); ok && n.Note() != "" {
		log.Printf("session: %s", n.Note())
		c.UI.Flash(n.Note())
	}
	return nil
}

// logStart waits for the take's target, then writes its start line and the
// lines noted before it, unless Interrupt has written them.
func (c *Controller) logStart(r *take) {
	t := r.target.get()
	r.jmu.Lock()
	if !r.started {
		c.writeStartLocked(r, StoreTarget(t))
	}
	r.jmu.Unlock()
	if label, ok := t.(interface{ TargetLabel() string }); ok {
		c.mu.Lock()
		if r.kind == "" || r.kind == "enter" {
			r.targetLabel = label.TargetLabel()
		}
		c.updateLocked()
		c.mu.Unlock()
	}
	close(r.logged)
	log.Printf("session: %s: target locked: %s, %d ms after the tap", filepath.Base(r.base), t, time.Since(r.tapAt).Milliseconds())
}

// writeStartLocked writes r's start line with target and the lines noted
// before it; r.jmu is held.
func (c *Controller) writeStartLocked(r *take, target *store.Target) {
	start := r.startEv
	start.Target = target
	c.Record(r.base, start)
	for _, e := range r.early {
		c.Record(r.base, e)
	}
	r.early, r.started = nil, true
}

// note appends e to r's record, or, before the start line is written, keeps
// it to follow that line. It never waits for the target.
func (c *Controller) note(r *take, e store.Event) {
	r.jmu.Lock()
	defer r.jmu.Unlock()
	if !r.started {
		if e.At.IsZero() {
			e.At = time.Now()
		}
		r.early = append(r.early, e)
		return
	}
	c.Record(r.base, e)
}

// MsgNoSignal is the overlay's notice while the recording take's input
// delivers digital silence (View.NoSignal): after audio.DeadAfter of it —
// audio.BluetoothWarmup at the start of a take on a Bluetooth input, which
// opens with silence — and for as long as it lasts. A denied Microphone
// grant delivers zeros, not an error, so this is the only sign of it. The
// take carries on; the backup track, when there is one, keeps the speech.
func MsgNoSignal() string {
	return l10n.T("无信号 — 麦克风只送来静音 · 录音继续", "No signal: the mic sends only silence · still recording")
}

// MsgNoSignalBackup is the overlay's notice while the main input delivers
// digital silence and a backup microphone is actively recording beside it.
func MsgNoSignalBackup(main, backup string) string {
	if main != "" {
		return l10n.F("%s 无信号 · 备用麦克风录音中", "%s no signal · backup recording", main)
	}
	return l10n.F("无信号 · 备用麦克风录音中（%s）", "No signal · backup recording (%s)", backup)
}

// MsgBackupUsed is the overlay's post-delivery notice when a whole take's
// text came from the backup microphone because the main input was never heard.
func MsgBackupUsed(main, backup string) string {
	switch {
	case main != "" && backup != "":
		return l10n.F("已改用 %s（%s 无信号）", "Used backup %s (%s had no signal)", backup, main)
	case backup != "":
		return l10n.F("已改用备用麦 %s（主麦无信号）", "Used backup %s (main mic had no signal)", backup)
	default:
		return l10n.T("已改用备用麦克风（主麦无信号）", "Used backup mic (main mic had no signal)")
	}
}

// MsgBackupWarmup is the overlay's brief post-delivery flash when the backup
// microphone only filled a Bluetooth input's initial warm-up while the main
// microphone recorded the rest of the take.
func MsgBackupWarmup(main, backup string, d time.Duration) string {
	sec := d.Seconds()
	switch {
	case main != "" && backup != "":
		return l10n.F("开头 %.1f 秒由 %s 补齐（%s 预热）", "First %.1fs from %s (%s warming up)", sec, backup, main)
	case backup != "":
		return l10n.F("开头 %.1f 秒由 %s 补齐（主麦预热）", "First %.1fs from %s (main mic warming up)", sec, backup)
	default:
		return l10n.F("开头 %.1f 秒由备用麦补齐（主麦预热）", "First %.1fs from backup mic (main mic warming up)", sec)
	}
}

// MsgBackupPartial is the overlay's post-delivery notice when the backup
// microphone filled a mid-take dropout while the main microphone recorded the
// rest of the take.
func MsgBackupPartial(main, backup string, d time.Duration) string {
	sec := d.Seconds()
	switch {
	case main != "" && backup != "":
		return l10n.F("%.1f 秒片段由 %s 补齐（%s 中途无信号）", "%.1fs filled by %s (%s dropped out)", sec, backup, main)
	case backup != "":
		return l10n.F("%.1f 秒片段由 %s 补齐（主麦中途无信号）", "%.1fs filled by %s (main mic dropped out)", sec, backup)
	default:
		return l10n.F("%.1f 秒片段由备用麦补齐（主麦中途无信号）", "%.1fs filled by backup mic (main mic dropped out)", sec)
	}
}

// MsgStreamEndBackup is the overlay's alert when the main microphone
// disconnected and ended the take on its own, with the backup microphone
// supplying either the whole take or its tail.
func MsgStreamEndBackup(main, backup string, whole bool) string {
	if whole {
		switch {
		case main != "" && backup != "":
			return l10n.F("%s 断开，录音已自动停止 · 已改用 %s", "%s disconnected, recording stopped · used backup %s", main, backup)
		case backup != "":
			return l10n.F("主麦断开，录音已自动停止 · 已改用 %s", "Main mic disconnected, recording stopped · used backup %s", backup)
		default:
			return l10n.T("主麦断开，录音已自动停止 · 已改用备用麦", "Main mic disconnected, recording stopped · used backup mic")
		}
	}
	switch {
	case main != "" && backup != "":
		return l10n.F("%s 断开，录音已自动停止 · 末尾由 %s 补齐", "%s disconnected, recording stopped · tail from %s", main, backup)
	case backup != "":
		return l10n.F("主麦断开，录音已自动停止 · 末尾由 %s 补齐", "Main mic disconnected, recording stopped · tail from %s", backup)
	default:
		return l10n.T("主麦断开，录音已自动停止 · 末尾由备用麦补齐", "Main mic disconnected, recording stopped · tail from backup mic")
	}
}

// MsgBackupGap is the overlay's post-delivery alert when a backup filled part
// of a take's dead spans and then failed or disconnected before a dead span
// ended, leaving audio missing.
func MsgBackupGap(main, backup string, missing time.Duration) string {
	sec := missing.Seconds()
	switch {
	case missing > 0 && backup != "":
		return l10n.F("缺失约 %.1f 秒 · 备用麦 %s 中断", "About %.1fs missing · backup %s lost", sec, backup)
	case missing > 0:
		return l10n.F("缺失约 %.1f 秒 · 备用麦克风中断", "About %.1fs missing · backup mic lost", sec)
	case backup != "":
		return l10n.F("部分录音缺失 · 备用麦 %s 中断", "Part of recording missing · backup %s lost", backup)
	default:
		return l10n.T("部分录音缺失 · 备用麦克风中断", "Part of recording missing · backup mic lost")
	}
}

// msgGap says how much of a take is on no microphone, and where: the text
// lacks what he said there.
func msgGap(gaps []interval) string {
	if len(gaps) == 0 {
		return ""
	}
	var total time.Duration
	for _, g := range gaps {
		total += max(g.to-g.from, 0)
	}
	sec := total.Seconds()
	from := gaps[0].from
	at := fmt.Sprintf("%d:%02d", int(from.Minutes()), int(from.Seconds())%60)
	switch {
	case len(gaps) > 1:
		return l10n.F("录音缺 %.1f 秒（%d 处，%s 起）", "%.1fs not recorded (%d places, from %s)", sec, len(gaps), at)
	case from == 0:
		return l10n.F("录音开头缺 %.1f 秒", "First %.1fs not recorded", sec)
	default:
		return l10n.F("录音缺 %.1f 秒（%s 处）", "%.1fs not recorded (at %s)", sec, at)
	}
}

// msgNotSent is what became of a take whose text lacks something: it is in the
// input, and its Enter, when he pressed one, was not.
func msgNotSent() string { return l10n.T(" · 已粘贴未发送", " · pasted, not sent") }

type heldDraft struct {
	target  Target
	alertAt time.Time
}

func sameInput(a, b Target) bool {
	if a == nil || b == nil {
		return false
	}
	sa, sb := StoreTarget(a), StoreTarget(b)
	if sa != nil && sb != nil {
		if sa.Kind != sb.Kind {
			return false
		}
		switch sa.Kind {
		case "herdr":
			return sa.Pane != "" && sa.Pane == sb.Pane && sa.Workspace == sb.Workspace
		case "telegram":
			if sa.Chat != nil && sb.Chat != nil {
				return sa.Chat.Name == sb.Chat.Name
			}
			return sa.Title == sb.Title && sa.App == sb.App
		case "app":
			if sa.PID != sb.PID || sa.BundleID != sb.BundleID || sa.Title != sb.Title {
				return false
			}
			if (sa.Chat == nil) != (sb.Chat == nil) {
				return false
			}
			return sa.Chat == nil || (sa.Chat.App == sb.Chat.App && sa.Chat.Name == sb.Chat.Name)
		}
	}
	return a.String() != "" && a.String() == b.String()
}

func (c *Controller) noteHeldDraftLocked(target Target, alertAt time.Time) {
	cutoff := alertAt.Add(-10 * time.Minute)
	c.heldDrafts = slices.DeleteFunc(c.heldDrafts, func(h heldDraft) bool {
		return h.alertAt.Before(cutoff) || sameInput(h.target, target)
	})
	c.heldDrafts = append(c.heldDrafts, heldDraft{target: target, alertAt: alertAt})
}

func (c *Controller) hasEarlierHeldDraftLocked(target Target, enterAt time.Time) bool {
	if enterAt.IsZero() {
		return false
	}
	for _, h := range c.heldDrafts {
		if sameInput(h.target, target) && !enterAt.After(h.alertAt) {
			return true
		}
	}
	return false
}

func (c *Controller) clearHeldDraftLocked(target Target) {
	c.heldDrafts = slices.DeleteFunc(c.heldDrafts, func(h heldDraft) bool {
		return sameInput(h.target, target)
	})
}

func withNote(msg, note string) string {
	if note == "" {
		return msg
	}
	return msg + " · " + note
}

// newerLocked reports whether a take of the Mac's own started after r: what the
// overlay says of r from then on would read as said of that take.
func (c *Controller) newerLocked(r *take) bool {
	newer := func(t *take) bool { return t != nil && t.sink == nil && t.seq > r.seq }
	return newer(c.rec) || slices.ContainsFunc(c.finished, newer)
}

// notice delivers a non-blocking informational notice when the UI supports
// Notifier, falling back to Flash otherwise.
func (c *Controller) notice(msg string) {
	if n, ok := c.UI.(Notifier); ok {
		n.Notice(msg)
		return
	}
	c.UI.Flash(msg)
}

// stopLocked moves the recording take to the finished queue. kind is what
// stopped it, as its stop line says (tap, enter, auto, stream_end,
// write_error); why is non-empty when the stream ended on its own.
func (c *Controller) stopLocked(kind, why string) {
	r := c.rec
	c.rec = nil
	if r.sink == nil {
		c.cancelled = false
	}
	r.kind, r.why = kind, why
	if kind != "enter" {
		r.targetLabel = ""
	}
	r.stopLine.Store(&store.Event{Ev: "stop", Kind: kind, Why: why, Via: r.via})
	r.stopAt = time.Now()
	c.prevStop = r.stopAt
	if r.sources != nil {
		r.parts = c.readSources(r, kind == "enter")
	}
	if r.auto != nil {
		r.auto.Stop()
	}
	c.finished = append(c.finished, r)
	go r.src.Stop()
	r.backup.stop()
	mode := "paste"
	if r.send {
		mode = "paste + Enter"
	}
	log.Printf("session: stop %s (%s)%s", filepath.Base(r.base), mode, fromVia(r.via))
	c.updateLocked()
}

// readSources reads r's text sources as it stops, on their own goroutine
// so c.mu is not held across the reads, from the target its stop chose
// (EndTarget; enter is a stop by Enter): what is typed, copied or made
// secret after the stop, while the take is still transcribed, is not the
// take's. The model step waits on what it gives.
func (c *Controller) readSources(r *take, enter bool) chan []refine.Part {
	got := make(chan []refine.Part, 1)
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		t := r.target.get()
		if et, ok := t.(EndTarget); ok {
			t = et.ForEnd(enter)
		}
		got <- r.sources(c.ctx(), t)
	}()
	return got
}

// run is a take's life after its start: record until the stream ends, write
// the stop line once the start line is on disk, then wait for its text and
// deliver it in turn. The target is released once the take's delivery is
// over.
func (c *Controller) run(r *take, ch <-chan []int16) {
	defer c.wg.Done()
	defer func() { release(r.target.get()) }()
	total := c.record(r, ch)
	if r.interrupted.Load() {
		return
	}
	c.mu.Lock()
	kind, why, via := r.kind, r.why, r.via
	c.mu.Unlock()
	<-r.logged
	c.Record(r.base, store.Event{Ev: "stop", Kind: kind, Why: why, Via: via, DurS: seconds(samplesDuration(total))})
	c.finish(r, total)
}

// seconds is d in seconds, to the millisecond.
func seconds(d time.Duration) float64 { return float64(d.Milliseconds()) / 1000 }

// record writes each block to the take's WAV, feeds the level meter and the
// chunker, and queues each chunk as it is cut; the rest is queued as the
// tail once the stream has ended; a stream that ends on its own stops the
// take then, before the backup is waited for. While the take is within
// WholeMax its cuts are held, and a take that ends there is queued whole.
// It returns the take's length in samples. RAM holds the chunk being
// recorded, or the take while it is within WholeMax. With a streaming
// primary each block goes to its stream instead, and nothing is queued.
func (c *Controller) record(r *take, ch <-chan []int16) int {
	var buf []int16      // audio not yet queued, from sample offset start
	var held []audio.Cut // cuts not yet queued
	var start, total int
	from := audio.EdgeStart // the next chunk's first edge
	var werr error
	var mon audio.Monitor
	var dead []span           // where the main track delivered nothing, for the backup
	noSignal := false         // View.NoSignal
	hadNoSignal := false      // whether no_signal fired at any point in this take
	openSilentDone := false   // true once a live block ends any opening silence
	openSilentSamples := 0    // leading samples under audio.DeadLevel from block 0
	var hearing audio.Hearing // whether the main track was heard
	var opening audio.Opening // an unpressed take's first SpeechWindow
	judged := !r.unpressed
	c.mu.Lock()
	warming := r.warming
	c.mu.Unlock()
	for s := range ch {
		if r.first.IsZero() && len(s) > 0 {
			r.first = sourceFirstBlock(r.src, time.Now())
		}
		r.levels.Add(s)
		if warming && slices.ContainsFunc(s, func(v int16) bool { return v != 0 }) {
			warming = false
			log.Printf("session: %s: mic live after %.2f s", filepath.Base(r.base), float64(total)/audio.Rate)
			c.note(r, store.Event{Ev: "mic_live", AfterS: seconds(samplesDuration(total))})
			if !noSignal && total > 0 { // the warm-up delivered nothing either
				dead = append(dead, span{from: 0, to: total})
			}
			c.mu.Lock()
			r.warming = false
			c.updateLocked()
			c.mu.Unlock()
		}
		deadAfter := audio.DeadAfter
		if r.bt {
			deadAfter = audio.BluetoothWarmup
		}
		for pos := 0; pos < len(s); {
			n := min(audio.Block-(total+pos)%audio.Block, len(s)-pos)
			chunk := s[pos : pos+n]
			prevJudged := (total + pos) / audio.Block
			mon.Add(chunk)
			hearing.Add(chunk)
			silent := mon.Silent()
			judgedBlocks := (total + pos + n) / audio.Block
			if !openSilentDone && judgedBlocks > prevJudged {
				silentBlocks := int(silent / audio.BlockDuration)
				if silentBlocks == judgedBlocks {
					openSilentSamples = judgedBlocks * audio.Block
				} else {
					openSilentDone = true
				}
			}
			if on := silent >= deadAfter; on != noSignal {
				noSignal = on
				if on {
					hadNoSignal = true
					dead = openSpan(dead, (judgedBlocks-int(silent/audio.BlockDuration))*audio.Block)
					log.Printf("session: %s: %s", filepath.Base(r.base), MsgNoSignal())
					c.note(r, store.Event{Ev: "no_signal", AfterS: seconds(samplesDuration(total + pos + n))})
				} else {
					dead[len(dead)-1].to = total + pos
					log.Printf("session: %s: signal back at %.2f s", filepath.Base(r.base), float64(total+pos)/audio.Rate)
				}
				c.mu.Lock()
				r.noSignal = on
				c.updateLocked()
				c.mu.Unlock()
			}
			pos += n
		}
		if !judged {
			opening.Add(s)
			// A main track that went dead is no judge: the backup may hold the voice.
			if judged = opening.Done() || noSignal || len(dead) > 0; judged && !noSignal && len(dead) == 0 && !opening.Voiced() {
				c.mu.Lock()
				if c.rec == r {
					c.cancelLocked("", WhyNoSpeech)
				}
				c.mu.Unlock()
			}
		}
		if werr == nil {
			if werr = r.file.Write(s); werr == nil && total == 0 {
				log.Printf("session: %s: first block on disk %d ms after the tap", filepath.Base(r.base), time.Since(r.tapAt).Milliseconds())
			}
			if werr != nil && r.interrupted.Load() {
				break
			}
			if werr != nil {
				log.Printf("session: write %s.wav: %v", r.base, werr)
				r.writeErr = werr
				c.mu.Lock()
				if c.rec == r {
					c.stopLocked("write_error", MsgSaveFailed())
				}
				c.mu.Unlock()
			}
		}
		if r.tee != nil {
			r.tee.Write(s)
		}
		total += len(s)
		if r.stream != nil {
			r.stream.Write(s)
			continue
		}
		buf = append(buf, s...)
		held = append(held, r.chunker.Push(s)...)
		if Whole(total, c.WholeMax) {
			continue
		}
		for _, cut := range held {
			k := min(max(cut.End-start, 0), len(buf))
			c.queue(r, buf[:k], start, false, from, cut.Kind)
			from = cut.Kind
			buf = append([]int16(nil), buf[k:]...)
			start += k
		}
		held = nil
	}
	if r.interrupted.Load() { // Interrupt closed the WAVs and writes the last lines; Recover judges the take
		r.backup.stop()
		return total
	}
	if err := r.file.Close(); err != nil {
		log.Printf("session: close %s.wav: %v", r.base, err)
		r.writeErr = errors.Join(r.writeErr, err)
	}
	c.mu.Lock()
	cut := c.rec == r // the stream ended on its own
	r.captureErr = r.src.Err()
	if r.captureErr != nil && !cut {
		r.why = r.captureErr.Error()
	}
	if cut {
		why := MsgStreamCut()
		if r.sink != nil {
			why = "" // A phone's last record is a normal end.
		}
		if err := r.src.Err(); err != nil {
			why = err.Error()
		}
		log.Printf("session: %s", why)
		c.stopLocked("stream_end", why)
	}
	c.mu.Unlock()
	if r.captureErr != nil && !cut {
		c.note(r, store.Event{Ev: "capture_error", Why: r.captureErr.Error()})
	}
	if l, ok := r.src.(interface{ Lost() (int, time.Duration) }); ok {
		if n, d := l.Lost(); n > 0 {
			c.note(r, store.Event{Ev: "lost", N: n, DurS: seconds(d)})
			log.Printf("session: %s: mic lost %d skips, %.3f s", filepath.Base(r.base), n, d.Seconds())
		}
	}
	r.backup.stop()
	heard := hearing.Heard()
	dead = endSpans(dead, total, heard, cut || r.captureErr != nil)
	lateFirst := !r.first.IsZero() && r.first.Sub(r.recAt) >= lateFirstMin
	openSil := !r.bt && openSilentSamples > 0
	if (openSil && samplesDuration(openSilentSamples) >= lateFirstMin) || lateFirst {
		if len(dead) == 0 || dead[0].from > 0 {
			to := 0
			if openSil {
				to = openSilentSamples
			}
			dead = append([]span{{from: 0, to: to}}, dead...)
		}
	}
	c.mu.Lock()
	wall := max(r.stopAt.Sub(r.recAt), 0)
	c.mu.Unlock()
	mainEnd := samplesDuration(total)
	if !r.first.IsZero() {
		mainEnd += r.first.Sub(r.recAt)
	}
	needCheck := r.sink == nil && (len(dead) > 0 || openSil || lateFirst || wall-mainEnd >= otherGapMin)
	if c.takeBackup(r, total, dead, heard, hadNoSignal, needCheck) {
		return total
	}
	switch {
	case audio.TooShort(total), r.stream != nil:
	case Whole(total, c.WholeMax):
		lo, hi := audio.TrimBounds(buf)
		c.queue(r, buf[lo:hi], lo, false, audio.EdgeWhole, audio.EdgeWhole)
	case len(buf) > 0:
		c.queue(r, buf, start, false, from, audio.EdgeTail)
	}
	return total
}

// Whole reports whether a take of n samples is decoded as one window: it is
// no longer than max, and max is above 0.
func Whole(n int, max time.Duration) bool {
	return max > 0 && time.Duration(n)*time.Second <= max*audio.Rate
}

// finish waits for the take's chunks, saves its text and, in turn, delivers
// it. Each way out ends with the take's final line on disk, and only then
// the overlay says so: a take too short to keep, with nothing from its
// backup, ends empty; a cancelled take
// ends cancelled as soon as its stream has drained, before its text; a take
// cancelled while it waited on the model step ends cancelled as that call
// returns; the others decide once their turn has come and the delivery lock
// is held.
func (c *Controller) finish(r *take, total int) {
	defer c.done(r)
	c.mu.Lock()
	kind, why, cancelled, stopAt, captureErr := r.kind, r.why, r.cancelled, r.stopAt, r.captureErr
	c.mu.Unlock()
	if r.backupComplete {
		captureErr = nil // main-source diagnostics remain in the take's journal
		if kind != "stream_end" && kind != "write_error" {
			why = ""
		}
	}
	if r.sink == nil {
		for _, g := range r.gaps {
			c.Record(r.base, store.Event{Ev: "gap", AfterS: seconds(g.from), DurS: seconds(g.to - g.from)})
		}
	}
	// lacks is what the text cannot hold, for the overlay: a stretch no
	// microphone recorded, an input that failed, or an unreadable WAV after a
	// dead stretch.
	lacks, detail := "", ""
	switch {
	case len(r.gaps) > 0:
		lacks = msgGap(r.gaps)
		if captureErr != nil {
			detail = captureErr.Error()
		}
	case captureErr != nil:
		lacks, detail = l10n.T("录音不完整", "Recording incomplete"), captureErr.Error()
	case r.wavReadErr != nil:
		lacks, detail = l10n.T("录音不完整", "Recording incomplete"), r.wavReadErr.Error()
	}
	if r.tee != nil {
		wav := r.base + ".wav"
		if audio.TooShort(total) {
			wav = ""
		}
		r.tee.End(stopAt, wav, total)
	}
	if audio.TooShort(total) && !r.fromBackup && r.writeErr == nil && !(r.sink != nil && r.src.Err() != nil) {
		c.stitch(r)
		if r.stream != nil {
			r.stream.Abort()
		}
		if err := c.Store.Remove(r.base); err != nil {
			log.Printf("session: remove %s.wav: %v", r.base, err)
		}
		os.RemoveAll(r.dir)
		log.Printf("session: %d samples, too short", total)
		c.Record(r.base, store.Event{Ev: "hold", Why: "empty"})
		switch {
		case cancelled:
			c.UI.Flash(MsgCancelled())
		case total == 0 && why != "":
			c.UI.Flash(why)
		default:
			c.UI.Flash(MsgEmpty())
		}
		return
	}
	if cancelled {
		c.Record(r.base, store.Event{Ev: "hold", Why: "cancelled"})
		switch {
		case r.sink != nil:
			c.UI.Flash(l10n.T("iPhone 录音已取消 · 已存入历史", "iPhone recording cancelled · saved in Recordings"))
		case why == WhyNoSpeech:
			c.UI.Flash(MsgNoSpeech())
		default:
			c.UI.Flash(c.cancelledMsg(samplesDuration(total)))
		}
	}
	var streamErr error
	var raw string
	var failed int
	engine := c.Engine
	audioOf := "main"
	if r.fromBackup {
		audioOf = "backup"
		if r.stream != nil { // it heard the main track's silence
			r.stream.Abort()
			if c.ChunkEngine != "" {
				engine = c.ChunkEngine
			}
		}
		raw, failed = c.stitch(r)
	} else if r.stream != nil {
		raw, streamErr = r.stream.Finish(c.ctx())
		if streamErr != nil {
			log.Printf("session: %s: %v; transcribing it locally", filepath.Base(r.base), streamErr)
			c.queueTake(r, false, total)
		}
	}
	if !r.fromBackup && (r.stream == nil || streamErr != nil) {
		raw, failed = c.stitch(r)
		if r.stream != nil && c.ChunkEngine != "" {
			engine = c.ChunkEngine
		}
	}
	if r.writeErr != nil && r.sink != nil && !r.fromBackup && failed == 0 {
		failed = 1
	}
	if c.OnChunks != nil {
		c.OnChunks(r.base, c.pieces(r))
	}
	text := c.Post.Apply(raw)
	if failed == 0 {
		if err := c.Store.SaveText(r.base, raw, text); err != nil {
			log.Printf("session: keep text: %v", err)
		}
	}
	os.RemoveAll(r.dir)
	c.mu.Lock()
	after := time.Since(r.stopAt)
	c.mu.Unlock()
	te := store.Event{Ev: "text", Engine: engine, RawChars: chars(raw), Chars: chars(text), FailedChunks: failed,
		LatencyMS: after.Milliseconds(), SHA256: textSum(text), Audio: audioOf}
	if streamErr != nil {
		te.StreamErr = streamErr.Error()
	}
	c.Record(r.base, te)
	if r.tee != nil {
		r.tee.Done(TakeResult{Raw: raw, Text: text, Failed: failed, Latency: after, StreamErr: streamErr})
	}
	switch {
	case c.OnChunks != nil: // a meeting: its text is not for the log
		log.Printf("session: %s %.2f s, %d chunks → %d characters %.2f s after stop",
			filepath.Base(r.base), float64(total)/audio.Rate, len(r.chunks), len([]rune(text)), after.Seconds())
	default:
		log.Printf("session: %s %.2f s, %d chunks → text %.2f s after stop: %q",
			filepath.Base(r.base), float64(total)/audio.Rate, len(r.chunks), after.Seconds(), text)
		if text != raw {
			log.Printf("session: corrected from %q", raw)
		}
	}
	if failed > 0 {
		if r.writeErr != nil {
			log.Printf("session: %s: wav write failed (%v); text marked incomplete", filepath.Base(r.base), r.writeErr)
		} else {
			log.Printf("session: %d of %d chunks failed; megavoice retranscribe %s is the retry", failed, len(r.chunks), filepath.Base(r.base))
		}
	}
	saved := text
	c.mu.Lock()
	cancelled = r.cancelled
	c.mu.Unlock()
	// endTarget is where the take goes: the recording's stop chooses the
	// destination. Enter during processing can only add Enter after an
	// already chosen paste.
	endTarget := func() Target {
		target := r.target.get()
		if et, ok := target.(EndTarget); ok {
			target = et.ForEnd(r.kind == "enter" && failed == 0 && lacks == "")
		}
		return target
	}
	// A phone take whose stream broke is held below whatever its text: no
	// stage that makes a call runs on it.
	broken := r.sink != nil && r.src.Err() != nil
	var step *RefineStep
	if c.Refine != nil && c.OnChunks == nil && text != "" && !cancelled && !broken {
		step = c.Refine()
	}
	// A take meets a model once: the names gate asks about a take the model
	// step does not run on.
	if step == nil && c.Names != nil && c.OnChunks == nil && text != "" && !broken {
		var ev *store.Event
		if text, ev = c.Names(c.ctx(), text); ev != nil {
			c.Record(r.base, *ev)
			log.Printf("session: names %d ms, %d spans judged, %d written: %q", ev.LatencyMS, ev.N, len(ev.Names), text)
		}
	}
	var note string           // what the model step did, for the overlay once the text is out
	var unusable *store.Event // the refine line of a call with no answer to use
	sent := ""                // what an agent's target is sent in place of text: its both copy
	if step != nil {
		target := endTarget()
		in := RefineInput{Text: text, Target: StoreTarget(target)}
		if step.Aside != nil && step.Aside(in.Target) {
			c.refineAside(r, step, in)
		} else {
			refined, ev := c.refine(r, step, in)
			c.mu.Lock()
			cancelled = r.cancelled
			// A skip that crossed the answer changes nothing: the answer is used.
			skipped := r.skipped && (ev == nil || ev.Why != "")
			c.mu.Unlock()
			if skipped && ev != nil && ev.Why == refine.WhyCancelled {
				ev.Why = refine.WhySkipped
			}
			if ev != nil {
				refined, sent = agentCopy(in.Target, text, refined, ev)
				c.Record(r.base, *ev)
				log.Printf("session: refine %d ms, %d edits, why %q: %q", ev.LatencyMS, len(ev.Edits), ev.Why, refined)
			}
			switch {
			case cancelled:
				c.Record(r.base, heldText(store.Event{Ev: "hold", Why: "cancelled"}, text, failed))
				if r.sink != nil {
					c.UI.Flash(l10n.T("iPhone 录音已取消 · 已存入历史", "iPhone recording cancelled · saved in Recordings"))
				} else {
					c.UI.Flash(c.cancelledMsg(samplesDuration(total)))
				}
			case skipped:
				// The step was skipped: the take goes out as recognised.
				note = MsgRefineSkipped()
			case ev != nil && ev.Why == refine.WhyOffline:
				// The network did not carry the call: the take goes out as
				// recognised, and the overlay says so once it is out.
				note = MsgRefineOffline()
			case ev != nil && ev.Why != "":
				unusable = ev
			default:
				text = refined
				if ev != nil {
					note = refineNote(ev)
				}
			}
		}
	}
	<-r.turn
	unlock, _ := c.LockDelivery(0)
	defer unlock()
	c.mu.Lock()
	cancelled = r.cancelled
	c.mu.Unlock()
	switch {
	case cancelled:
		return
	case r.sink != nil && r.src.Err() != nil:
		c.Record(r.base, store.Event{Ev: "hold", Why: r.src.Err().Error()})
		c.UI.Alert(l10n.T("iPhone 录音中断 · 已存入历史", "iPhone recording cut off · saved in Recordings"))
		return
	case unusable != nil:
		// No answer to use: the take is held, its text as recognised kept
		// (heldText) for Recordings to send as it is.
		c.Record(r.base, heldText(store.Event{Ev: "hold", Why: HoldRefineFailed}, text, failed))
		c.UI.Alert(c.refineFailedMsg(unusable))
		return
	case text == "" && failed > 0:
		c.Record(r.base, store.Event{Ev: "hold", Why: "asr_failed"})
		c.UI.Alert(MsgASRFailed())
		return
	case text == "":
		c.Record(r.base, store.Event{Ev: "hold", Why: "empty"})
		c.UI.Flash(MsgEmpty())
		return
	}
	c.mu.Lock()
	r.delivering = true
	c.updateLocked()
	c.mu.Unlock()
	target := endTarget()
	out := text // the bytes delivered; text stays the take's text
	if sent != "" {
		out = sent
	}
	de := store.Event{Ev: "deliver", N: 1, Via: "auto", Target: StoreTarget(target), Chars: chars(out), Submit: "none", Source: "delivered", Sent: sent}
	if failed > 0 || text != saved { // no .txt, or not its text: the record keeps the take's text
		de.Text = text
	}
	if !r.paste.CompareAndSwap(0, pasteBegun) { // Interrupt marked it undelivered: that stays true
		return
	}
	deliverer := c.Deliver
	if r.sink != nil {
		deliverer = r.sink
	}
	deliver := func() error { return deliverer.Deliver(target, out) }
	if cd, ok := deliverer.(ClipDeliverer); ok && sent != "" {
		deliver = func() error { return cd.DeliverClip(target, out, text) }
	}
	if sd, ok := deliverer.(StreamDeliverer); ok {
		deliver = func() error { return sd.DeliverStream(target, out, failed, total) }
	}
	if err := deliver(); err != nil {
		r.paste.Store(0) // nothing landed
		c.seal(r)
		if r.sink != nil {
			log.Printf("session: deliver to %s: %v; text kept in history", target, err)
		} else {
			log.Printf("session: deliver to %s: %v; text left on the clipboard", target, err)
		}
		de.Err = err.Error()
		c.Record(r.base, de)
		hold := "deliver_failed"
		if errors.Is(err, ErrMaybeSent) {
			hold = "delivery_cut"
		}
		c.Record(r.base, store.Event{Ev: "hold", Why: hold})
		switch {
		case r.sink != nil:
			c.UI.Alert(l10n.T("iPhone 文字未送达 · 已存入历史", "iPhone text not delivered · saved in Recordings"))
		case errors.Is(err, ErrClipboardBusy):
			c.UI.Alert(msgClipboardBusy())
		case errors.Is(err, ErrUnconfirmedPaste):
			c.UI.Alert(msgUnconfirmedPaste())
		case errors.Is(err, ErrMaybeSent):
			c.UI.Alert(MsgMaybeSent())
		default:
			c.UI.Alert(c.deliverFailedMsg())
		}
		return
	}
	de.OK = true
	log.Printf("session: delivered to %s", target)
	var serr error
	send := c.seal(r)
	// A take that stopped by itself lacks what he said until his Enter.
	stopped := send && (kind == "stream_end" || kind == "write_error" || kind == "auto") && r.sink == nil
	draftHeld := false
	if send && failed == 0 && lacks == "" && !stopped && r.sink == nil {
		c.mu.Lock()
		enterAt := r.enterAt
		draftHeld = c.hasEarlierHeldDraftLocked(target, enterAt)
		c.mu.Unlock()
	}
	if send && failed == 0 && lacks == "" && !stopped && !draftHeld {
		de.Submit = "ok"
		if serr = deliverer.Submit(target); serr != nil {
			log.Printf("session: Enter to %s: %v", target, serr)
			de.Submit, de.Err = "err", serr.Error()
		} else {
			log.Printf("session: sent (Enter) in %s", target)
			if r.sink == nil {
				c.mu.Lock()
				c.clearHeldDraftLocked(target)
				c.mu.Unlock()
			}
		}
	}
	c.Record(r.base, de)
	heldIncomplete := lacks != "" || stopped || draftHeld
	if errors.Is(serr, ErrUnconfirmedPaste) {
		c.Record(r.base, store.Event{Ev: "hold", Why: "delivery_cut"})
	} else if heldIncomplete {
		c.Record(r.base, store.Event{Ev: "hold", Why: "incomplete"})
	}
	if r.sink == nil && (heldIncomplete || failed > 0) {
		c.mu.Lock()
		c.noteHeldDraftLocked(target, time.Now())
		c.mu.Unlock()
	}
	if r.sink == nil {
		c.readBack(r.base, de.N, target, out)
	}
	c.mu.Lock()
	newer := c.newerLocked(r)
	mainDev, bkDev, fromBackup, backupWhole, backupHadNoSignal, backupUsed := r.device, r.backupDevice, r.fromBackup, r.backupWhole, r.backupHadNoSignal, r.backupUsed
	c.mu.Unlock()
	switch {
	case errors.Is(serr, ErrUnconfirmedPaste):
		c.UI.Alert(msgUnconfirmedSend())
	case serr != nil:
		c.UI.Alert(MsgNotSent() + serr.Error())
	case lacks != "":
		c.UI.Alert(withNote(withNote(lacks+msgNotSent(), detail), note))
	case failed > 0 && kind == "write_error" && r.sink == nil:
		msg := why
		if msg == "" {
			msg = MsgSaveFailed()
		}
		if stopped {
			msg += msgNotSent()
		}
		c.UI.Alert(withNote(withNote(MsgIncomplete(), msg), note))
	case failed > 0:
		c.UI.Alert(MsgIncomplete())
	case stopped && kind == "stream_end" && fromBackup:
		c.UI.Alert(withNote(MsgStreamEndBackup(mainDev, bkDev, backupWhole)+msgNotSent(), note))
	case stopped && kind == "auto":
		c.UI.Alert(withNote(l10n.T("录音已自动停止", "Recording stopped automatically")+msgNotSent(), note))
	case stopped && kind == "write_error":
		msg := why
		if msg == "" {
			msg = MsgSaveFailed()
		}
		c.UI.Alert(withNote(msg+msgNotSent(), note))
	case stopped:
		msg := why
		if msg == "" {
			msg = MsgStreamCut()
		}
		c.UI.Alert(withNote(msg+msgNotSent(), note))
	case draftHeld:
		c.UI.Alert(withNote(l10n.T("上一条录音不完整", "Previous recording incomplete")+msgNotSent(), note))
	case kind == "write_error":
		msg := why
		if msg == "" {
			msg = MsgSaveFailed()
		}
		c.UI.Alert(msg)
	case fromBackup && r.backupCutShort:
		c.UI.Alert(withNote(MsgBackupGap(mainDev, bkDev, r.backupMissing), note))
	case fromBackup && kind == "stream_end" && r.sink == nil:
		c.UI.Alert(MsgStreamEndBackup(mainDev, bkDev, backupWhole))
		if note != "" {
			c.UI.Flash(note)
		}
	case fromBackup && newer: // nothing is missing; the take's record has it
		if note != "" {
			c.UI.Flash(note)
		}
	case fromBackup && backupWhole:
		c.notice(withNote(MsgBackupUsed(mainDev, bkDev), note))
	case fromBackup && backupHadNoSignal:
		c.notice(withNote(MsgBackupPartial(mainDev, bkDev, backupUsed), note))
	case fromBackup:
		c.UI.Flash(withNote(MsgBackupWarmup(mainDev, bkDev, backupUsed), note))
	case why != "":
		c.UI.Flash(why)
	case note != "":
		c.UI.Flash(note)
	}
}

// heldText is the hold line e of a take held with its text as recognised
// and never delivered: a take whose chunks all have text keeps it in its
// .txt; one with failed chunks keeps no .txt, so the line carries the text,
// as a deliver line does, and a resend reads it there (textOf).
func heldText(e store.Event, text string, failed int) store.Event {
	if failed > 0 {
		e.Text = text
	}
	return e
}

// HoldRefineFailed is the why of the hold line of a take the model step
// gave no usable answer for; the take's refine line says what went wrong.
const HoldRefineFailed = "refine_failed"

// refine has r wait on the model step's call for in, however long it takes:
// the view shows the wait and nothing is delivered before the answer. A
// cancel of the waiting take (cancelWaitingLocked) drops the call. The call
// gets what the text sources read at the stop.
func (c *Controller) refine(r *take, step *RefineStep, in RefineInput) (string, *store.Event) {
	ctx, cancel := context.WithCancel(c.ctx())
	defer cancel()
	c.mu.Lock()
	r.refining, r.heard, r.unrefine = true, in.Text, cancel
	c.updateLocked()
	c.mu.Unlock()
	if r.parts != nil {
		select {
		case in.Parts = <-r.parts:
		case <-ctx.Done():
		}
	}
	if r.screen != nil {
		in.Screen = r.screen(ctx)
	}
	text, ev := step.Run(ctx, in)
	if ev != nil {
		keepScreen(r.base, in.Screen, ev)
	}
	c.mu.Lock()
	r.refining, r.heard, r.unrefine = false, "", nil
	c.updateLocked()
	c.mu.Unlock()
	return text, ev
}

// refineAside makes the model step's call for a take that does not wait on
// it, on its own goroutine: r is delivered as recognised meanwhile, and
// when the call returns its refine line is appended to the take's record
// and the overlay flashes what it would have changed. The call is not in
// flight for Busy: nothing waits on it, so a restart or quit never waits for
// it, and an exit before it returns leaves the take delivered with no refine
// line. Wait still waits for it. What the text sources read at the stop is
// in hand before r is delivered.
func (c *Controller) refineAside(r *take, step *RefineStep, in RefineInput) {
	if r.parts != nil {
		in.Parts = <-r.parts
	}
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		if r.screen != nil {
			in.Screen = r.screen(c.ctx())
		}
		text, ev := step.Run(c.ctx(), in)
		if ev == nil {
			return
		}
		keepScreen(r.base, in.Screen, ev)
		agentCopy(in.Target, in.Text, text, ev)
		c.Record(r.base, *ev)
		log.Printf("session: refine beside %s: %d ms, %d edits, why %q", filepath.Base(r.base), ev.LatencyMS, len(ev.Edits), ev.Why)
		if note := refineNote(ev); note != "" && ev.Why == "" {
			c.UI.Flash(note)
		}
	}()
}

// MsgRefineOffline is the flash of a take that went out as recognised
// because the network did not carry the model step's call.
func MsgRefineOffline() string {
	return l10n.T("没连上模型 · 已按识别原文发出", "Model unreachable · sent as recognised")
}

// refineFailedMsg is the alert of a take held because the model step's call
// (its refine line ev) gave no answer to use: what went wrong, and that the
// take was not delivered.
func (c *Controller) refineFailedMsg(ev *store.Event) string {
	why := l10n.T("调用失败", "the call failed")
	switch ev.Why {
	case refine.WhyOffline:
		why = l10n.T("没连上模型", "the model could not be reached")
	case "key":
		why = l10n.T("读不到密钥", "the key cannot be read")
	case refine.WhyHTTP:
		why = l10n.T("服务出错", "the provider returned an error")
	case refine.WhyRefusal:
		why = l10n.T("模型拒绝了", "the model declined")
	case refine.WhyParse:
		why = l10n.T("回答读不懂", "the answer could not be read")
	case refine.WhyGuard:
		why = l10n.T("回答不能用", "the answer could not be used")
	}
	return l10n.F("转译未成（%s）· 未发出，已存入历史", "Model step failed (%s) · not delivered, saved in Recordings", why)
}

// agentCopy settles what a take the model step ran on gives target, as
// ev.Copy — refine.agent_copy as the stage hands it — asks, and rewrites
// ev.Copy to what went out. refined, the corrected text; both, to every
// target, the corrected text and, only when something changed, the text as
// heard under its mark (refine.Both), sent in its place; raw, toward an
// agent's target (store.Target.IsAgent), the text as heard, the edits on the
// refine line only, and to every other target the corrected text. A step
// that failed gives text. It returns the take's text — the delivered text a
// resend or the takes list reads, never the second part — and what is sent
// in its place ("" for text itself).
func agentCopy(target *store.Target, heard, text string, ev *store.Event) (string, string) {
	want := ev.Copy
	ev.Copy = ""
	if ev.Why != "" {
		return text, ""
	}
	switch want {
	case "raw":
		if !target.IsAgent() {
			return text, ""
		}
		ev.Copy = "raw"
		return heard, ""
	case "both":
		if sent := refine.Both(heard, text); sent != text {
			ev.Copy = "both"
			return text, sent
		}
	}
	return text, ""
}

// refineNote is what the overlay says once a take the model step ran on is
// out: the words it changed.
func refineNote(ev *store.Event) string {
	note := stepNote(ev)
	if sc := ev.Screen; sc != nil && sc.Withheld == refine.WithheldPermission {
		if note != "" {
			note += " · "
		}
		note += l10n.T("屏幕未发：没有屏幕录制权限", "Screen not sent: no Screen Recording permission")
	}
	return note
}

// keepScreen writes the picture a take's call was sent beside its record,
// as <base>.screen.jpg, and names the file on the refine line ev.
func keepScreen(base string, sc *refine.Screen, ev *store.Event) {
	if sc == nil || sc.Image == nil || ev.Screen == nil || ev.Screen.SHA256 == "" {
		return
	}
	name, err := store.SaveScreen(base, sc.Image.Data)
	if err != nil {
		log.Printf("session: keeping the screen picture: %v", err)
		return
	}
	ev.Screen.Image = name
}

// stepNote is the words the step changed, or for a text mode that the
// model wrote the text.
func stepNote(ev *store.Event) string {
	var parts []string
	if refine.OutputOf(ev.Mode) == refine.FullText {
		parts = append(parts, l10n.T("模型写 · ", "Model wrote · ")+refine.ModeName(ev.Mode))
	}
	for i, e := range ev.Edits {
		if i == 3 {
			parts = append(parts, fmt.Sprintf("+%d", len(ev.Edits)-i))
			break
		}
		from, to := refine.Shown(e.From, e.To)
		parts = append(parts, from+" → "+to)
	}
	if ev.Copy == "raw" && len(parts) > 0 { // the agent got the text as recognised
		return l10n.T("仅记录 · ", "Recorded only · ") + strings.Join(parts, " · ")
	}
	return strings.Join(parts, " · ")
}

// readBack has the Deliverer read the target back after the delivery the
// deliver line n records, when it can, on its own goroutine: the delivery
// lock and the take's turn are not held for it. Its verdict, whole, short or
// unknown and why, is appended as a received line after the deliver line. It
// is recorded only; nothing acts on it. Until the line is on disk the
// controller is Busy.
func (c *Controller) readBack(base string, n int, t Target, text string) {
	rb, ok := c.Deliver.(ReadBacker)
	if !ok {
		return
	}
	c.wg.Add(1)
	end := c.begin()
	go func() {
		defer c.wg.Done()
		defer end()
		if v, why := rb.Received(t, text); v != "" {
			c.Record(base, store.Event{Ev: "received", N: n, Received: v, Why: why})
		}
	}()
}

// chars counts s's characters, as the record does.
func chars(s string) int { return len([]rune(s)) }

// textSum is the hex SHA-256 of a take's text, as the text line carries it.
func textSum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// done passes the delivery turn to the next take once this take has had
// its own, and drops it from the finished queue.
func (c *Controller) done(r *take) {
	<-r.turn
	close(r.next)
	c.mu.Lock()
	c.finished = slices.DeleteFunc(c.finished, func(t *take) bool { return t == r })
	c.updateLocked()
	c.omu.Lock()
	delete(c.open, r)
	c.omu.Unlock()
	c.mu.Unlock()
	if c.OnDone != nil {
		c.OnDone(r.base)
	}
}

// seal ends the window in which Enter can turn a paste into a send and
// reports whether to send.
func (c *Controller) seal(r *take) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	r.sealed = true
	return r.send
}

// queue writes a chunk's WAV and hands it to the ASR worker; bg chunks
// (recovered takes) wait while live ones are queued. offset is where s
// starts in the take; from and to are its edges' kinds, and a chunk that
// ends at audio.EdgeWhole is a whole take, decoded as one window. A chunk of
// digital silence (audio.Dead) is not decoded — a model invents a sentence
// for it — and its text is empty. Any other chunk is decoded: a quiet or
// gated voice comes in runs shorter than audio.HeardAfter.
func (c *Controller) queue(t *take, s []int16, offset int, bg bool, from, to string) {
	ck := &chunk{t: t, n: len(t.chunks) + 1, offset: offset, samples: len(s), from: from, to: to, whole: to == audio.EdgeWhole, done: make(chan struct{})}
	ck.wav = filepath.Join(t.dir, fmt.Sprintf("%03d.wav", ck.n))
	t.chunks = append(t.chunks, ck)
	if audio.Dead(s) {
		log.Printf("session: %s chunk %d: %.2f s of digital silence, not decoded", filepath.Base(t.base), ck.n, samplesDuration(len(s)).Seconds())
		close(ck.done)
		return
	}
	err := os.MkdirAll(t.dir, 0o755)
	if err == nil {
		err = audio.SaveWAV(ck.wav, s)
	}
	if err != nil {
		log.Printf("session: chunk %s: %v", ck.wav, err)
		ck.err = err
		close(ck.done)
		return
	}
	t.pending.Add(int64(len(s)))
	c.workerOnce.Do(func() {
		c.qmu.Lock()
		c.wake = make(chan struct{}, 1)
		c.qmu.Unlock()
		go c.work()
	})
	c.qmu.Lock()
	if bg {
		c.bg = append(c.bg, ck)
	} else {
		c.live = append(c.live, ck)
	}
	c.qmu.Unlock()
	c.poke()
}

// poke wakes the ASR worker, when it runs, to look at the queue again.
func (c *Controller) poke() {
	c.qmu.Lock()
	w := c.wake
	c.qmu.Unlock()
	if w != nil {
		select {
		case w <- struct{}{}:
		default:
		}
	}
}

// yieldBackground cancels the background chunk the worker decodes, when it
// decodes one: a take has started, and its text does not wait behind a
// re-transcription or a recovery. The chunk goes back to the head of the
// background queue and is decoded again once no take is on its way.
func (c *Controller) yieldBackground() {
	c.qmu.Lock()
	defer c.qmu.Unlock()
	if c.yield != nil && !c.yielded {
		c.yielded = true
		c.yield()
	}
}

// drop fails t's chunks still queued with err; the one being decoded, if
// any, is cancelled through t's context.
func (c *Controller) drop(t *take, err error) {
	c.qmu.Lock()
	var out []*chunk
	c.bg = slices.DeleteFunc(c.bg, func(ck *chunk) bool {
		if ck.t == t {
			out = append(out, ck)
			return true
		}
		return false
	})
	c.qmu.Unlock()
	for _, ck := range out {
		c.settle(ck, "", err)
	}
}

// work is the one ASR worker: live chunks in take order — a take's tail is
// queued only once its stream has drained, possibly after the next take's
// first chunk — then background ones (recovered takes, re-transcriptions),
// only while no take is on its way. A take that starts while a background
// chunk decodes cancels that decode (yieldBackground); the chunk is decoded
// again later.
func (c *Controller) work() {
	for {
		c.qmu.Lock()
		var ck *chunk
		bg := false
		switch {
		case len(c.live) > 0:
			i := 0
			for j, x := range c.live {
				if x.t.seq < c.live[i].t.seq {
					i = j
				}
			}
			ck = c.live[i]
			c.live = slices.Delete(c.live, i, i+1)
		case len(c.bg) > 0 && !c.published().takes:
			ck, c.bg, bg = c.bg[0], c.bg[1:], true
		}
		if ck == nil {
			c.qmu.Unlock()
			<-c.wake
			continue
		}
		ctx, cancel := c.chunkCtx(ck)
		if bg {
			c.yield, c.yielded = cancel, false
		}
		c.qmu.Unlock()
		text, err := c.decode(ctx, ck)
		cancel()
		c.qmu.Lock()
		again := bg && c.yielded && err != nil && c.ctx().Err() == nil && (ck.t.ctx == nil || ck.t.ctx.Err() == nil)
		if bg {
			c.yield, c.yielded = nil, false
		}
		if again {
			c.bg = slices.Insert(c.bg, 0, ck)
		}
		c.qmu.Unlock()
		if again {
			log.Printf("session: %s chunk %d yields to a live take; it is decoded again after it", filepath.Base(ck.t.base), ck.n)
			continue
		}
		c.settle(ck, text, err)
	}
}

// chunkCtx is the context a chunk is decoded under: the controller's, and a
// re-transcription's own; cancel ends it.
func (c *Controller) chunkCtx(ck *chunk) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(c.ctx())
	if ck.t.ctx == nil {
		return ctx, cancel
	}
	stop := context.AfterFunc(ck.t.ctx, cancel)
	return ctx, func() { stop(); cancel() }
}

func (c *Controller) ctx() context.Context {
	if c.Ctx == nil {
		return context.Background()
	}
	return c.Ctx
}

// decode has the ASR transcribe one chunk under ctx, as one window.
func (c *Controller) decode(ctx context.Context, ck *chunk) (string, error) {
	if err := ctx.Err(); err != nil { // cancelled: no call, no log line per chunk
		return "", err
	}
	t0 := time.Now()
	text, err := c.ASR.Transcribe(ctx, ck.wav, true)
	wall := time.Since(t0)
	secs := time.Duration(ck.samples) * time.Second / audio.Rate
	switch {
	case err != nil && ctx.Err() != nil: // cancelled mid-call: said by the caller
	case err != nil:
		log.Printf("session: asr %s chunk %d: %v", filepath.Base(ck.t.base), ck.n, err)
	default:
		c.est.add(wall, secs)
		what := fmt.Sprintf("chunk %d", ck.n)
		if ck.whole {
			what = "whole take, trimmed"
		}
		log.Printf("session: %s %s: %.2f s in %.2f s", filepath.Base(ck.t.base), what, secs.Seconds(), wall.Seconds())
	}
	return text, err
}

// settle gives a chunk its text or error; stitch then reads it.
func (c *Controller) settle(ck *chunk, text string, err error) {
	ck.text, ck.err = text, err
	ck.t.pending.Add(-int64(ck.samples))
	close(ck.done)
}

// stitch waits for every chunk of t and joins their texts in order; failed
// counts the chunks that failed or were cut short at the loop guard.
func (c *Controller) stitch(t *take) (raw string, failed int) {
	var parts []string
	for _, ck := range t.chunks {
		<-ck.done
		if ck.err != nil {
			failed++
			if errors.Is(ck.err, asr.ErrCut) && ck.text != "" {
				parts = append(parts, ck.text)
			}
			continue
		}
		parts = append(parts, ck.text)
	}
	return Join(parts), failed
}

// pieces is t's chunks as a finished take reports them; stitch has waited
// for each.
func (c *Controller) pieces(t *take) []Chunk {
	out := make([]Chunk, len(t.chunks))
	for i, ck := range t.chunks {
		out[i] = Chunk{Offset: samplesDuration(ck.offset), Length: samplesDuration(ck.samples), Start: ck.offset, End: ck.offset + ck.samples,
			From: ck.from, To: ck.to, Raw: ck.text, Err: ck.err}
		if ck.err == nil || errors.Is(ck.err, asr.ErrCut) {
			out[i].Text = c.Post.Apply(ck.text)
		}
	}
	return out
}

func samplesDuration(n int) time.Duration { return time.Duration(n) * time.Second / audio.Rate }

// Wait blocks until every take and recovery in flight is finished.
func (c *Controller) Wait() { c.wg.Wait() }

// cut queues a kept take's samples as recording would have: whole and
// trimmed within WholeMax, else in chunks at the chunker's cuts.
func (c *Controller) cut(t *take, s []int16, bg bool) {
	c.cutKeep(t, s, bg, 0, 0)
}

// cutKeep is cut while ensuring whole-take trimming preserves [keepLo, keepHi)
// (samples taken from the backup track).
func (c *Controller) cutKeep(t *take, s []int16, bg bool, keepLo, keepHi int) {
	if Whole(len(s), c.WholeMax) {
		lo, hi := audio.TrimBounds(s)
		if keepLo < keepHi {
			keepLo = max(0, keepLo)
			keepHi = min(len(s), keepHi)
			if lo >= hi {
				lo, hi = keepLo, keepHi
			} else {
				lo = min(lo, keepLo)
				hi = max(hi, keepHi)
			}
		}
		c.queue(t, s[lo:hi], lo, bg, audio.EdgeWhole, audio.EdgeWhole)
		return
	}
	start, from := 0, audio.EdgeStart
	for _, cut := range t.chunker.Push(s) {
		end := min(max(cut.End, start), len(s))
		c.queue(t, s[start:end], start, bg, from, cut.Kind)
		start, from = end, cut.Kind
	}
	if start < len(s) {
		c.queue(t, s[start:], start, bg, from, audio.EdgeTail)
	}
}

// queueTake queues a finished take from its WAV; a WAV that cannot be read or
// holds a different sample count than expected records a failed chunk.
func (c *Controller) queueTake(t *take, bg bool, expected ...int) {
	s, err := audio.ReadWAV(t.base + ".wav")
	if err != nil {
		log.Printf("session: %s: %v", filepath.Base(t.base), err)
		ck := &chunk{t: t, n: len(t.chunks) + 1, err: err, done: make(chan struct{})}
		close(ck.done)
		t.chunks = append(t.chunks, ck)
		return
	}
	c.cut(t, s, bg)
	if len(expected) > 0 && expected[0] > 0 && len(s) != expected[0] {
		ck := &chunk{t: t, n: len(t.chunks) + 1,
			err:  fmt.Errorf("%s: WAV has %d samples, want %d", t.base+".wav", len(s), expected[0]),
			done: make(chan struct{})}
		close(ck.done)
		t.chunks = append(t.chunks, ck)
	}
}

// updateLocked derives the state and the view from the takes and reports
// what changed. A cancelled take is in neither: the key tap takes no key
// for it and the overlay shows no wait for it. OnState also hears a change
// of Waiting.
func (c *Controller) updateLocked() {
	live := slices.DeleteFunc(slices.Clone(c.finished), func(t *take) bool { return t.cancelled })
	mine := slices.DeleteFunc(slices.Clone(live), func(t *take) bool { return t.sink != nil })
	st, keys := phaseOf(c.rec, live), phaseOf(c.rec, mine)
	if c.rec != nil && c.rec.sink != nil {
		keys = phaseOf(nil, mine)
	}
	owner := ""
	switch {
	case c.rec != nil:
		owner = ownerOf(c.rec)
	case len(mine) > 0:
		owner = OwnerMac
	case len(live) > 0:
		owner = OwnerStream
	}
	esc := c.waitingLocked("", "") // the take Esc cancels
	waits := esc != nil
	var refining []string
	for _, t := range live {
		if t.refining && !t.skipped {
			refining = append(refining, filepath.Base(t.base))
		}
	}
	p := &published{takes: c.rec != nil || len(c.finished) > 0, phase: st, owner: owner, keys: keys, waits: waits, refining: refining}
	if c.rec != nil {
		p.id, p.recAt = filepath.Base(c.rec.base), c.rec.recAt
		p.device, p.backupDevice, p.noSignal = c.rec.device, c.rec.backupDevice, c.rec.noSignal
	}
	c.pub.Store(p)
	if p.takes {
		c.yieldBackground()
	} else {
		c.poke()
	}
	if joined := strings.Join(refining, " "); st != c.state || owner != c.owner || keys != c.keys || waits != c.waits || joined != c.refining {
		c.state, c.owner, c.keys, c.waits, c.refining = st, owner, keys, waits, joined
		if c.OnState != nil {
			c.OnState(st)
		}
	}
	var v View
	if c.rec != nil {
		v.Quality = c.rec.levels.Quality
		v.Warming = c.rec.warming
		v.NoSignal = c.rec.noSignal
		v.Device = c.rec.device
		v.DeviceNote = c.rec.deviceNote
		v.BackupDevice = c.rec.backupDevice
		v.Target = c.rec.targetLabel
		v.Send = c.rec.send
		if l, ok := c.rec.stream.(asr.Live); ok {
			v.Live = l.Live
		}
	}
	if n := len(live); n > 0 {
		// The take Esc cancels is the one shown: its wait has no end of its
		// own. With none, the newest take waiting on the model step is, one
		// a phone streams or one behind a recording, which Esc leaves be.
		t := esc
		for i := n - 1; t == nil && i >= 0; i-- {
			if live[i].refining {
				t = live[i]
			}
		}
		if t == nil {
			t = live[n-1]
		}
		v.EscCancels = esc != nil
		v.Delivering = t.delivering && t.send && t.targetLabel != ""
		v.Started = t.stopAt
		if v.Refining = t.refining; v.Refining && c.rec == nil {
			heard := t.heard
			v.Live = func() string { return heard }
		}
		if c.rec == nil {
			v.Send = t.send
			v.Target = t.targetLabel
			if t.fromBackup && t.backupWhole && t.backupDevice != "" {
				v.FromBackup = true
				v.Device = t.backupDevice
			} else {
				v.Device = t.device
				v.DeviceNote = t.deviceNote
				v.NoSignal = t.noSignal
				v.BackupDevice = t.backupDevice
			}
		}
		takes := slices.Clone(c.finished) // every one of them is ahead in the ASR queue
		v.Estimate = func() time.Duration {
			var p int64
			for _, t := range takes {
				p += t.pending.Load()
			}
			return c.est.left(p)
		}
	}
	if k := (viewKey{c.rec, v.Warming, v.NoSignal, v.Device, v.DeviceNote, v.BackupDevice, v.FromBackup, v.Started, v.Send, v.Target, v.Delivering, v.Refining, v.EscCancels}); k != c.shown {
		c.shown = k
		c.UI.Show(v)
	}
	if c.OnView != nil {
		c.OnView(st, v)
	}
}

// phaseOf is the phase of rec recording and live, the stopped takes still
// on their way.
func phaseOf(rec *take, live []*take) State {
	if rec != nil {
		return Recording
	}
	st := Idle
	for _, t := range live {
		st = max(st, Transcribing)
		if t.delivering {
			st = Delivering
		}
	}
	return st
}

// viewKey is what makes one View differ from another.
type viewKey struct {
	rec          *take
	warming      bool
	noSignal     bool
	device       string
	deviceNote   string
	backupDevice string
	fromBackup   bool
	started      time.Time
	send         bool
	target       string
	delivering   bool
	refining     bool
	escCancels   bool
}

func (c *Controller) newChunker() Chunker {
	if c.NewChunker != nil {
		return c.NewChunker()
	}
	return &audio.Chunker{}
}

func (c *Controller) chunkDir() string {
	if c.ChunkDir != "" {
		return c.ChunkDir
	}
	return filepath.Join(os.TempDir(), "megavoice-chunks")
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// release frees a target's retained references (an app target holds its
// window and element); safe on any target, nil included.
func release(t Target) {
	if rl, ok := t.(interface{ Release() }); ok {
		rl.Release()
	}
}
