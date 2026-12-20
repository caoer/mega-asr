//go:build darwin

package deliver

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"errors"
	"github.com/caoer/mega-asr/internal/mac"
	"github.com/caoer/mega-asr/internal/session"
	"github.com/caoer/mega-asr/internal/store"
)

// A resend to the clipboard copies the text and presses nothing: no focus
// change, no paste, no Enter.
func TestClipboardPressesNothing(t *testing.T) {
	var calls []string
	copyText = func(s string) error { calls = append(calls, "copy:"+s); return nil }
	pasteInto = func(mac.App, string, time.Duration, time.Duration) (*mac.PasteReceipt, error) {
		calls = append(calls, "paste")
		return nil, nil
	}
	t.Cleanup(func() { copyText, pasteInto = mac.CopyText, mac.PasteInto })
	d := Deliverer{}
	to, err := d.Resolve("clipboard")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Deliver(to, "a line written for the test"); err != nil {
		t.Fatal(err)
	}
	if err := d.Submit(to); err == nil {
		t.Error("Submit to the clipboard did not refuse")
	}
	if got := strings.Join(calls, ","); got != "copy:a line written for the test" {
		t.Fatalf("calls %s", got)
	}
	if r := to.(*Target).Record(); r.Kind != "clipboard" {
		t.Fatalf("record target %+v", r)
	}
}

// An unconfirmed original-composer read propagates as an uncertain delivery.
func TestAppReceived(t *testing.T) {
	pasteInto = func(mac.App, string, time.Duration, time.Duration) (*mac.PasteReceipt, error) {
		return nil, mac.ErrPasteUnconfirmed
	}
	t.Cleanup(func() { pasteInto = mac.PasteInto })
	d := Deliverer{}
	to := &Target{App: mac.App{PID: 4242, Name: "Fake composer"}}
	if err := d.Deliver(to, "invented text"); !errors.Is(err, session.ErrUnconfirmedPaste) {
		t.Fatal(err)
	}
	if err := d.Submit(to); !errors.Is(err, session.ErrUnconfirmedPaste) {
		t.Fatal(err)
	}
}

// fakeHerdrList is a herdr whose pane list holds w1:p1 in workspace saltmarsh.
func fakeHerdrList(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "herdr")
	script := `#!/bin/sh
case "$1 $2" in
"pane list") echo '{"result":{"panes":[{"pane_id":"w1:p1","workspace_id":"w1"}]}}' ;;
"workspace list") echo '{"result":{"workspaces":[{"workspace_id":"w1","label":"saltmarsh"}]}}' ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// A pane herdr does not list is refused before anything reaches herdr's
// argv, so a pane id shaped as a flag is never one; so is a pid no app runs
// as, an app:<pid>:<bundle id> whose pid runs another app now, and a bare
// app:<pid>, which names no app.
func TestResolveRefusesGoneTargets(t *testing.T) {
	appOf = func(pid int32) (mac.App, error) {
		if pid != 4242 {
			return mac.App{}, fmt.Errorf("no running application with pid %d", pid)
		}
		return mac.App{PID: 4242, BundleID: "org.example.notes", Name: "Notes"}, nil
	}
	t.Cleanup(func() { appOf = mac.AppOf })
	d := Deliverer{Herdr: Herdr{Bin: fakeHerdrList(t)}}
	for to, want := range map[string]string{
		"pane:w1:p1":                 "herdr w1:p1 saltmarsh",
		"app:4242":                   "",
		"app:4242:org.example.notes": "Notes 4242 org.example.notes",
		"pane:w1:p9":                 "",
		"pane:--x":                   "",
		"app:4243":                   "",
		"app:4242:org.example.chat":  "",
		"app:0":                      "",
		"app:notes":                  "",
		"window:1":                   "",
	} {
		st, err := d.Resolve(to)
		switch {
		case want == "" && err == nil:
			t.Errorf("%s resolved to %v, want a refusal", to, st)
		case want == "":
		case err != nil:
			t.Errorf("%s: %v", to, err)
		default:
			r := st.(*Target).Record()
			got := strings.TrimSpace(fmt.Sprintf("%s %s %s", r.Kind, r.Pane, r.Workspace))
			if r.Kind == "app" {
				got = fmt.Sprintf("%s %d %s", r.App, r.PID, r.BundleID)
			}
			if got != want {
				t.Errorf("%s resolved to %q, want %q", to, got, want)
			}
		}
	}
	if _, err := d.Resolve("app:4242"); err == nil || !strings.Contains(err.Error(), "app:<pid>:<bundle id>") {
		t.Errorf("a bare pid: %v, want a refusal naming the bundle id", err)
	}
	d.Herdr.Bin = "/nonexistent/herdr"
	if _, err := d.Resolve("pane:w1:p1"); err == nil {
		t.Error("a pane resolved while herdr did not answer")
	}
}

// fakeHerdrAgents is a herdr whose pane list holds w1:p1 with no agent and
// w1:p2 with claude in it; each run is appended to calls.
func fakeHerdrAgents(t *testing.T) (bin, calls string) {
	t.Helper()
	dir := t.TempDir()
	bin, calls = filepath.Join(dir, "herdr"), filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo "$*" >> ` + calls + `
case "$1 $2" in
"pane list") echo '{"result":{"panes":[{"pane_id":"w1:p1","workspace_id":"w1"},{"pane_id":"w1:p2","workspace_id":"w1","agent":"claude"}]}}' ;;
"workspace list") echo '{"result":{"workspaces":[{"workspace_id":"w1","label":"saltmarsh"}]}}' ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

// With the model step off a capture asks herdr nothing and its record names
// no agent: a take's lines are what they were before the step existed.
func TestOffCaptureAsksHerdrNothing(t *testing.T) {
	bin, calls := fakeHerdrAgents(t)
	d := Deliverer{Pane: "w1:p2", Herdr: Herdr{Bin: bin}}
	r := d.Capture().(*Target).Record()
	if b, _ := os.ReadFile(calls); len(b) != 0 || r.Kind != "herdr" || r.Pane != "w1:p2" || r.Agent != "" {
		t.Fatalf("herdr was asked %q; record %+v", b, r)
	}
}

// While the step delivers differently to an agent (Agents), a capture notes
// the agent herdr sees in the pane; a pane with no agent is no agent's
// target. A resend's pane records no agent: no step runs on a resend.
func TestPaneRecordsItsAgent(t *testing.T) {
	bin, _ := fakeHerdrAgents(t)
	for pane, agent := range map[string]string{"w1:p1": "", "w1:p2": "claude"} {
		d := Deliverer{Pane: pane, Herdr: Herdr{Bin: bin}, Agents: func() bool { return true }}
		if r := d.Capture().(*Target).Record(); r.Kind != "herdr" || r.Agent != agent || r.IsAgent() != (agent != "") {
			t.Errorf("capture %s: record %+v", pane, r)
		}
		d.Agents = func() bool { return false }
		if r := d.Capture().(*Target).Record(); r.Agent != "" {
			t.Errorf("capture %s with Agents false: record %+v", pane, r)
		}
		resolved, err := d.Resolve("pane:" + pane)
		if err != nil {
			t.Fatal(err)
		}
		if r := resolved.(*Target).Record(); r.Agent != "" {
			t.Errorf("resend %s: record %+v", pane, r)
		}
	}
}

// A both copy into an agent's pane: the pane gets both texts through herdr,
// the clipboard the take's text alone, what a later Cmd-V pastes.
func TestPaneBothCopyClipboard(t *testing.T) {
	sock, got := fakeHerdr(t, `{"id":"megavoice","result":{"type":"ok"}}`)
	bin := filepath.Join(t.TempDir(), "herdr")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'socket: "+sock+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var copied []string
	copyText = func(s string) error { copied = append(copied, s); return nil }
	t.Cleanup(func() { copyText = mac.CopyText })
	r := &Router{Mac: Deliverer{Herdr: Herdr{Bin: bin}}}
	fixed := "用Haiku跑一下"
	sent := fixed + "\n\n[Mega Voice · as heard]\n用海库跑一下"
	if err := r.DeliverClip(&Target{Pane: "w1:p2", Agent: "claude"}, sent, fixed); err != nil {
		t.Fatal(err)
	}
	params, _ := (<-got)["params"].(map[string]any)
	if params["text"] != sent {
		t.Errorf("the pane got %q, want both texts", params["text"])
	}
	if !slices.Equal(copied, []string{fixed}) {
		t.Errorf("the clipboard got %q, want the take's text alone", copied)
	}
}

// A window of megavoice's own gives the keyboard back before a take's text
// is pasted into an app; the clipboard, which presses no key, asks nothing.
func TestYieldBeforeThePaste(t *testing.T) {
	var calls []string
	copyText = func(string) error { return nil }
	pasteInto = func(mac.App, string, time.Duration, time.Duration) (*mac.PasteReceipt, error) {
		calls = append(calls, "paste")
		return nil, nil
	}
	t.Cleanup(func() { copyText, pasteInto = mac.CopyText, mac.PasteInto })
	d := Deliverer{Yield: func() { calls = append(calls, "yield") }}
	if err := d.Deliver(&Target{App: mac.App{PID: 4242, Name: "Fake composer"}}, "invented text"); err != nil {
		t.Fatal(err)
	}
	if err := d.Deliver(&Target{Clipboard: true}, "invented text"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(calls, ","); got != "yield,paste" {
		t.Fatalf("calls %s, want the yield then the paste, once", got)
	}
}

// An app target asks whom the chat in front is with once, at its first
// record, by the app's pid, bundle id and name; every later record of the
// take gives that chat. A pane and the clipboard ask nothing.
func TestTargetAsksItsChatOnce(t *testing.T) {
	var asked []string
	ChatOf = func(pid int32, bundle, name string) *store.Chat {
		asked = append(asked, fmt.Sprintf("%d %s %s", pid, bundle, name))
		return &store.Chat{App: "telegram", Name: fmt.Sprintf("chat %d", len(asked))}
	}
	t.Cleanup(func() { ChatOf = nil })
	to := &Target{App: mac.App{PID: 42, BundleID: "ru.keepcoder.Telegram", Name: "Telegram"}}
	for range 3 {
		if r := to.Record(); r.Chat == nil || r.Chat.Name != "chat 1" || r.Chat.App != "telegram" {
			t.Fatalf("record %+v", r.Chat)
		}
	}
	if got := strings.Join(asked, ","); got != "42 ru.keepcoder.Telegram Telegram" {
		t.Fatalf("asked %q", got)
	}
	for _, other := range []*Target{{Pane: "w1:p1"}, {Clipboard: true}} {
		if r := other.Record(); r.Chat != nil {
			t.Fatalf("%+v recorded a chat", other)
		}
	}
	if len(asked) != 1 {
		t.Fatalf("a pane or the clipboard asked: %q", asked)
	}
}
