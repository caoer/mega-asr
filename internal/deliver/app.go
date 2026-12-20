//go:build darwin

package deliver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caoer/mega-asr/internal/l10n"
	"github.com/caoer/mega-asr/internal/mac"
	"github.com/caoer/mega-asr/internal/session"
	"github.com/caoer/mega-asr/internal/store"
)

// The mac calls a delivery makes; a test replaces them.
var (
	pasteInto = mac.PasteInto
	copyText  = mac.CopyText
	appOf     = mac.AppOf
)

// Target is a locked delivery target: a herdr pane, an app and the window
// that was focused in it, or the clipboard.
type Target struct {
	Pane      string // herdr pane id; empty for an app target
	Workspace string // the pane's herdr workspace label
	Agent     string // the agent herdr sees in the pane ("claude", "codex"); "" for a shell
	App       mac.App
	Clipboard bool // the text is copied and no key is pressed

	herdr   Herdr             // where a pane target is read (PaneText)
	sent    time.Time         // when the pane got its last key: the paste, or the Enter
	entered bool              // Submit pressed Enter in the pane
	receipt *mac.PasteReceipt // confirmation from the captured composer

	chatOnce sync.Once   // the chat is asked once, at the target's first record
	chat     *store.Chat // the chat in front of a chat app then; nil: none
}

// CopyOnly reports whether the target is the clipboard: a delivery copies
// the text and presses nothing.
func (t *Target) CopyOnly() bool { return t.Clipboard }

// ChatOf is whom the chat in front is with when the app running as pid
// (its bundle id, the name macOS gives it) is a chat app and its window is
// in front, read off that window now; nil for another app, with chat
// recognition off, or when the window names nobody. serve sets it.
var ChatOf func(pid int32, bundle, name string) *store.Chat

// Record is the target as a take's record gives it: kind herdr, app or
// clipboard, the pane and its workspace, the app by name, pid and bundle id
// with its focused window's title (for a pane, the terminal that hosts
// herdr), and for a chat app the chat in front when the target was first
// recorded: at a take's start, the chat the take is said into.
func (t *Target) Record() store.Target {
	if t.Clipboard {
		return store.Target{Kind: "clipboard"}
	}
	kind := "app"
	if t.Pane != "" {
		kind = "herdr"
	}
	r := store.Target{Kind: kind, Pane: t.Pane, Workspace: t.Workspace, Agent: t.Agent, App: t.App.Name,
		PID: int(t.App.PID), BundleID: t.App.BundleID, Title: t.App.Title}
	if t.Pane == "" && ChatOf != nil {
		t.chatOnce.Do(func() { t.chat = ChatOf(t.App.PID, t.App.BundleID, t.App.Name) })
		r.Chat = t.chat
	}
	return r
}

// Secure reports whether what is typed in the target is secret now: its
// captured field is a password field, or the system's secure keyboard input
// is on (refine.Spot).
func (t *Target) Secure() bool {
	return !t.Clipboard && (mac.SecureInput() || t.Pane == "" && t.App.PasswordField())
}

// FieldText is the captured field's text and the cursor's place in it, in
// UTF-16 units: the start of the selection, or the end of the text when the
// field gives no selection (refine.Spot). ok is false for a pane, the
// clipboard, and a field whose value is not text.
func (t *Target) FieldText(ctx context.Context) (text string, cursor int, ok bool) {
	if t.Clipboard || t.Pane != "" {
		return "", 0, false
	}
	if text, ok = t.App.Text(ctx); !ok {
		return "", 0, false
	}
	cursor, _, sel := t.App.Selection(ctx)
	if !sel {
		cursor = -1
	}
	return text, cursor, true
}

// PaneText is the pane's last lines (refine.Spot); ok is false for a
// target that is not a pane.
func (t *Target) PaneText(ctx context.Context, lines int) (string, bool, error) {
	if t.Pane == "" {
		return "", false, nil
	}
	text, err := t.herdr.PaneTail(ctx, t.Pane, lines)
	return text, true, err
}

// Release frees the captured window reference; safe to call twice.
func (t *Target) Release() {
	if t.receipt != nil {
		t.receipt.Release()
	}
	t.App.Release()
}

func (t *Target) String() string {
	if t.Clipboard {
		return l10n.T("剪贴板", "Clipboard")
	}
	if t.Pane != "" {
		return "herdr pane " + t.Pane
	}
	return fmt.Sprintf("%s (%s) %q", t.App.Name, t.App.BundleID, t.App.Title)
}

// Deliverer delivers to the target locked when the recording started.
type Deliverer struct {
	// Pane, when set, is every take's target in place of what is frontmost:
	// a scratch instance for checks delivers to a pane of its own.
	Pane  string
	Herdr Herdr
	// Agents, when set and true, has a capture note the agent herdr sees in
	// the pane (Target.Agent), for a model step that delivers differently to
	// an agent; otherwise a capture asks herdr nothing more than it did.
	Agents    func() bool
	HerdrApps []string      // bundle ids of terminals that host herdr
	FocusWait time.Duration // how long the captured window has to take focus
	Settle    time.Duration // between the text and the Enter that sends it
	// Yield, when set, runs before the frontmost app's focus is read at a
	// take's start and before a take's text is pasted into an app: a
	// window of megavoice's own holding the keyboard gives it back, so the
	// app in front is the one that has it.
	Yield func()
}

// Capture locks the target: what is frontmost now.
func (d Deliverer) Capture() session.Target {
	agents := d.Agents != nil && d.Agents()
	if d.Pane != "" {
		t := &Target{Pane: d.Pane, herdr: d.Herdr}
		if !agents {
			return t
		}
		if p, err := d.Herdr.pane("pane "+d.Pane, func(p Pane) bool { return p.ID == d.Pane }); err != nil {
			log.Printf("deliver: %v", err)
		} else {
			t.Agent = p.Agent
		}
		return t
	}
	if d.Yield != nil {
		d.Yield()
	}
	t := &Target{App: mac.Frontmost(), herdr: d.Herdr}
	if slices.Contains(d.HerdrApps, t.App.BundleID) {
		p, err := d.Herdr.pane("focused pane", func(p Pane) bool { return p.Focused })
		switch {
		case err != nil:
			log.Printf("deliver: %v", err)
		case herdrFront(t.App.BundleID, t.App.Title, d.HerdrApps, p.Workspace):
			t.Pane, t.Workspace = p.ID, p.Workspace
			if agents {
				t.Agent = p.Agent
			}
		}
	}
	return t
}

// Resolve is the target a resend names: front (what has focus now, as a
// take's start captures it), pane:<id> (a herdr pane), app:<pid>:<bundle id>
// (the focused window of the app running as pid, when that app is still the
// one the caller saw) or clipboard. A pane herdr does not list, a pid no app
// runs as or another app runs as now, and a pid without its bundle id are
// refused; a target that goes away after this fails its delivery, which
// says why.
func (d Deliverer) Resolve(to string) (session.Target, error) {
	kind, arg, _ := strings.Cut(to, ":")
	switch {
	case to == "" || to == "front":
		return d.Capture(), nil
	case to == "clipboard":
		return &Target{Clipboard: true}, nil
	case kind == "pane" && arg != "":
		panes, err := d.Herdr.Panes()
		if err != nil {
			return nil, fmt.Errorf("target %q: %w", to, err)
		}
		for _, p := range panes {
			if p.ID == arg {
				return &Target{Pane: arg, Workspace: p.Workspace, herdr: d.Herdr}, nil
			}
		}
		return nil, fmt.Errorf("target %q: herdr lists no such pane", to)
	case kind == "app":
		spid, bundle, _ := strings.Cut(arg, ":")
		pid, err := strconv.ParseInt(spid, 10, 32)
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("target %q: app:<pid>:<bundle id> wants a pid", to)
		}
		if bundle == "" { // a pid alone cannot tell the app the caller saw from one that took its pid since
			return nil, fmt.Errorf("target %q: name the app too, app:<pid>:<bundle id>", to)
		}
		a, err := appOf(int32(pid))
		if err != nil {
			return nil, fmt.Errorf("target %q: %w", to, err)
		}
		if a.BundleID != bundle {
			a.Release()
			return nil, fmt.Errorf("target %q: pid %d runs %s (%s) now", to, pid, a.Name, a.BundleID)
		}
		return &Target{App: a}, nil
	}
	return nil, fmt.Errorf("target %q: want front, pane:<id>, app:<pid>:<bundle id> or clipboard", to)
}

// Deliver pastes text into a herdr pane through herdr, or focuses the captured
// app window again and pastes, or copies it for the clipboard. Either way the
// text stays on the clipboard, so clipboard history keeps every transcript;
// on failure the error says why.
func (d Deliverer) Deliver(st session.Target, text string) error {
	return d.DeliverClip(st, text, text)
}

// DeliverClip is Deliver leaving clip on the clipboard in text's place where
// the clipboard is not how text gets there: a herdr pane. The clipboard and
// an app, which is pasted through the clipboard, get text.
func (d Deliverer) DeliverClip(st session.Target, text, clip string) error {
	t := st.(*Target)
	if t.Pane == "" {
		clip = text
	}
	var err error
	if t.Clipboard || t.Pane != "" || t.App.PID == 0 {
		if err = copyText(clip); err != nil {
			return clipboardError(err)
		}
	}
	switch {
	case t.Clipboard:
	case t.Pane != "":
		if err = d.Herdr.SendText(t.Pane, text); err == nil {
			t.sent = time.Now()
		}
	case t.App.PID == 0:
		err = errors.New("no app was frontmost")
	default:
		if d.Yield != nil {
			d.Yield()
		}
		t.receipt, err = pasteInto(t.App, text, d.FocusWait, fieldDeadline)
		return clipboardError(err)
	}
	return err
}

// Submit presses Enter in the target after Deliver: herdr sends the key to
// the pane; an app gets a Return posted while its captured window still has
// focus. Settle lets the text land first, so the Enter is not read as part
// of a paste.
func (d Deliverer) Submit(st session.Target) error {
	t := st.(*Target)
	if t.Clipboard {
		return errors.New("the clipboard has no Enter")
	}
	time.Sleep(d.Settle)
	if t.Pane != "" {
		if err := d.Herdr.SendKeys(t.Pane, "enter"); err != nil {
			return err
		}
		t.sent, t.entered = time.Now(), true
		return nil
	}
	if t.receipt == nil {
		return session.ErrUnconfirmedPaste
	}
	return clipboardError(t.receipt.Submit())
}

// The controller reads a delivery's target back through Received.
var _ session.ReadBacker = Deliverer{}

// Received reads back what the target holds after Deliver, and after Submit
// when it ran: whole, short or unknown, and why; "" for the clipboard, which
// has nothing to read. A pane is read through herdr; an app's captured
// composer was verified before the Enter. It changes
// nothing in the target and returns within a few seconds.
func (d Deliverer) Received(st session.Target, text string) (verdict, why string) {
	t := st.(*Target)
	switch {
	case t.Clipboard:
		return "", ""
	case t.Pane != "":
		if t.sent.IsZero() {
			return Unknown, "no key reached the pane"
		}
		return d.Herdr.received(t.Pane, text, t.sent, t.entered)
	case t.receipt != nil:
		value, ok := t.receipt.Value()
		if !ok {
			return Unknown, "the field's value did not show the paste"
		}
		return field(text, value)
	}
	return Unknown, "not read"
}

func clipboardError(err error) error {
	switch {
	case errors.Is(err, mac.ErrClipboardPending):
		return fmt.Errorf("%w: %v", session.ErrClipboardBusy, err)
	case errors.Is(err, mac.ErrPasteUnconfirmed):
		return fmt.Errorf("%w: %v", session.ErrUnconfirmedPaste, err)
	}
	return err
}

// CopyText refuses to replace a paste whose consumer has not confirmed it.
func CopyText(text string) error { return clipboardError(mac.CopyText(text)) }
