//go:build darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caoer/mega-asr/internal/ctl"
	"github.com/caoer/mega-asr/internal/mac"
	"github.com/caoer/mega-asr/internal/store"
	"github.com/caoer/mega-asr/internal/takes"
	"github.com/caoer/mega-asr/internal/wechat"
)

// The control socket's handler hands the take commands to takeCommands.
func TestServerHandleDelegates(t *testing.T) {
	f := &fakeCtl{fakeEnder: fakeEnder{ok: true}}
	s := &server{cmds: &takeCommands{ctrl: f, flash: func(string) {}, exit: func(int) {}}}
	for _, cmd := range []string{"toggle", "stop", "cancel"} {
		if resp := s.handle(ctl.Request{Cmd: cmd}); !resp.OK {
			t.Errorf("%s: %+v", cmd, resp)
		}
	}
	if got := strings.Join(f.calls, ","); got != "toggle ctl,stop ctl ,cancel ctl " {
		t.Fatalf("calls %q", got)
	}
}

// The resend picker leaves out the app RunningApps marks active: the
// browser showing the Takes page.
func TestTargetsLeaveOutActiveApp(t *testing.T) {
	th := takes.New(t.TempDir(), nil, func() []takes.Engine { return nil })
	th.Panes = func() ([]takes.Pane, error) { return nil, errors.New("herdr: not running") }
	th.Apps = appsFrom(func() []mac.App {
		return []mac.App{
			{PID: 700, BundleID: "org.example.browser", Name: "Browser", Title: "Takes", Active: true},
			{PID: 501, BundleID: "org.example.notes", Name: "Notes", Title: "Shopping list"},
		}
	})
	w := httptest.NewRecorder()
	th.ServeHTTP(w, httptest.NewRequest("GET", "/takes/api/targets", nil))
	var out takes.Targets
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%d %s: %v", w.Code, w.Body, err)
	}
	var to []string
	for _, x := range out.Targets {
		to = append(to, x.To)
	}
	if got := strings.Join(to, " "); got != "app:501:org.example.notes clipboard" {
		t.Fatalf("targets %q, want the notes app and the clipboard", got)
	}
}

// The tap's results go through onTap and dispatch to the controller in
// order, each noted with its action: the chord as hotkey.
func TestDispatch(t *testing.T) {
	s := &server{taps: make(chan tapIn, 16), cmds: &takeCommands{ctrl: &fakeCtl{}, flash: func(string) {}}}
	s.onTap(mac.Result{Chord: true, Swallow: true}, time.Now())
	s.onTap(mac.Result{Tap: true}, time.Now())
	close(s.taps)
	f := &fakeTaker{}
	s.dispatch(f)
	var actions []string
	for _, e := range s.events {
		actions = append(actions, e.Action)
	}
	if got, want := strings.Join(f.calls, ","), "hotkey,toggle tap"; got != want {
		t.Errorf("calls %q, want %q", got, want)
	}
	if got := strings.Join(actions, ","); got != "hotkey,tap" {
		t.Errorf("actions %q", got)
	}
}

// onTap runs inside the tap's callback and never blocks it: with the queue
// full, a result is dropped.
func TestOnTapNeverBlocks(t *testing.T) {
	s := &server{taps: make(chan tapIn, 1)}
	s.onTap(mac.Result{Tap: true}, time.Now())
	done := make(chan struct{})
	go func() { s.onTap(mac.Result{Chord: true, Swallow: true}, time.Now()); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("onTap blocked on a full queue")
	}
	if in := <-s.taps; !in.r.Tap || len(s.taps) != 0 {
		t.Fatalf("queued %+v and %d more, want the tap alone", in.r, len(s.taps))
	}
}

// recount stores the Takes index's count of undelivered takes for the
// menu; a store it cannot read keeps the last count and says why once.
func TestRecount(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "20200605-141500")
	at := time.Date(2020, 6, 5, 14, 15, 0, 0, time.Local)
	for i, e := range []store.Event{{Ev: "start", Trigger: "tap"}, {Ev: "stop", Kind: "tap", DurS: 2}, {Ev: "text", Chars: 4}, {Ev: "hold", Why: "deliver_failed"}} {
		e.At = at.Add(time.Duration(i) * time.Second)
		if err := store.Append(base, e); err != nil {
			t.Fatal(err)
		}
	}
	s := &server{takes: takes.New(dir, nil, nil)}
	if failed := s.recount(""); failed != "" || s.undelivered.Load() != 1 {
		t.Fatalf("failed %q, count %d; want 1", failed, s.undelivered.Load())
	}
	notDir := filepath.Join(dir, "not-a-directory")
	if err := os.WriteFile(notDir, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s.takes = takes.New(notDir, nil, nil)
	if failed := s.recount(""); failed == "" || s.undelivered.Load() != 1 {
		t.Fatalf("an unreadable store: failed %q, count %d; want an error and the last count", failed, s.undelivered.Load())
	}
}

// The hotkey's hint names the configured tap key.
func TestChordKey(t *testing.T) {
	if a, b := chordKey("right_shift"), chordKey("right_option"); a != "右Shift" || b != "右Option" {
		t.Fatalf("right_shift %q, right_option %q", a, b)
	}
}

// The side window shows the chat of the newest look, and the app it is
// in: a WeChat chat with its record's lines, another app's with its name
// alone; a look that names nobody leaves it empty.
func TestSideShowsTheNewestLook(t *testing.T) {
	w := &wechatWatch{rec: &wechat.Recorder{Dir: t.TempDir(), KeepPartner: true}}
	w.on.Store(true)
	w.access.Store(true)
	shot := func(name string) *wechat.Pixels {
		f, err := os.Open(filepath.Join("..", "..", "internal", "wechat", "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		img, err := png.Decode(f)
		if err != nil {
			t.Fatal(err)
		}
		return wechat.FromImage(img)
	}
	chat := shot("screens/one_to_one_remark_light.png")
	scr, err := w.front.Screen(wechat.Window{App: wechat.App{Key: wechat.WeChat, Name: "WeChat"}, ID: 1, Scale: 2, Pix: chat}, mac.WeChatOCR(chat))
	if err != nil || scr == nil || scr.Title == nil {
		t.Fatalf("the WeChat window: %+v, %v", scr, err)
	}
	if _, err := w.rec.Observe(scr, time.Now()); err != nil {
		t.Fatal(err)
	}
	if side := w.sideChat(); side.App != wechat.WeChat || side.Name != scr.Title.Name || len(side.Lines) == 0 {
		t.Fatalf("WeChat in front: %+v", side)
	}

	other := shot("apps/telegram_light.png")
	tg := wechat.App{Key: "telegram", Name: "Telegram"}
	title, err := w.front.Name(wechat.Window{App: tg, ID: 2, Scale: 2, Pix: other}, mac.WeChatOCR(other))
	if err != nil || title == nil {
		t.Fatalf("the Telegram window: %+v, %v", title, err)
	}
	if side := w.sideChat(); side.App != "telegram" || side.AppName != "Telegram" || side.Name != title.Name || len(side.Lines) != 0 {
		t.Fatalf("Telegram in front: %+v", side)
	}

	none := shot("screens/contact_card_light.png")
	if title, err := w.front.Name(wechat.Window{App: wechat.App{Key: wechat.WeChat}, ID: 1, Scale: 2, Pix: none}, mac.WeChatOCR(none)); err != nil || title != nil {
		t.Fatalf("a page that is no chat: %+v, %v", title, err)
	}
	if side := w.sideChat(); side.Name != "" || len(side.Lines) != 0 {
		t.Fatalf("a page that is no chat kept %+v", side)
	}
}

// TestWarmHelper is the fresh process of TestRecognitionMendsItself: it
// reads the line of text as `megavoice wechat warm` does.
func TestWarmHelper(t *testing.T) {
	if os.Getenv("MEGAVOICE_WARM_HELPER") == "" {
		t.Skip("run by TestRecognitionMendsItself")
	}
	if err := warmOCR(); err != nil {
		t.Fatal(err)
	}
}

// When the system empties this process's compiled recognition models,
// every reading fails (mac.ErrModels). A reading through wechatWatch.ocr
// puts megavoice's copy of them back and reads, with no fresh process;
// without a copy, a fresh process reads a line of text, which compiles
// them again, and the copy is made anew. The test empties its own cache,
// as macOS does when the disk is short of space.
func TestRecognitionMendsItself(t *testing.T) {
	pix, err := warmPixels()
	if err != nil {
		t.Fatal(err)
	}
	w := &wechatWatch{models: filepath.Join(t.TempDir(), "models")}
	if lines, err := w.ocr(pix)(nil); err != nil || len(lines) == 0 {
		t.Fatalf("the line of text: %v, %v", lines, err)
	}
	home, _ := os.UserHomeDir()
	cache := filepath.Join(home, "Library", "Caches", filepath.Base(os.Args[0]), "com.apple.e5rt.e5bundlecache")
	files := func(dir string) (fs []string) {
		filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err == nil && info.Mode().IsRegular() {
				fs = append(fs, p)
			}
			return nil
		})
		return fs
	}
	empty := func() {
		for _, f := range files(cache) {
			if err := os.Remove(f); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := mac.WeChatOCR(pix)(nil); !errors.Is(err, mac.ErrModels) {
			t.Fatalf("with its models emptied, recognition gave %v", err)
		}
	}
	if len(files(cache)) == 0 {
		t.Skipf("this macOS keeps no compiled recognition models at %s", cache)
	}
	fresh := 0
	real := mendCmd
	mendCmd = func(ctx context.Context) (*exec.Cmd, error) {
		fresh++
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run", "^TestWarmHelper$")
		cmd.Env = append(os.Environ(), "MEGAVOICE_WARM_HELPER=1")
		return cmd, nil
	}
	t.Cleanup(func() { mendCmd = real })

	w.saveModels()
	if len(files(w.models)) != len(files(cache)) {
		t.Fatalf("the copy holds %d files of %d", len(files(w.models)), len(files(cache)))
	}
	empty()
	if lines, err := w.ocr(pix)(nil); err != nil || len(lines) == 0 || fresh != 0 {
		t.Fatalf("with a copy: %v, %v after %d fresh processes", lines, err, fresh)
	}

	if err := os.RemoveAll(w.models); err != nil {
		t.Fatal(err)
	}
	empty()
	_, err = w.ocr(pix)(nil)
	if fresh != 1 {
		t.Fatalf("without a copy: %d fresh processes, %v", fresh, err)
	}
	// now and then this process's readings fail a little longer
	for start := time.Now(); err != nil; _, err = mac.WeChatOCR(pix)(nil) {
		if time.Since(start) > 15*time.Second {
			t.Fatalf("15 s after a fresh process compiled the models: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
		t.Logf("still failing %d ms after the fresh process", time.Since(start).Milliseconds())
	}
	if len(files(w.models)) == 0 {
		t.Fatal("no copy was made of the models a fresh process compiled")
	}
}
