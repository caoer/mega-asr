//go:build darwin

package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"image/png"
	"io"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/caoer/mega-asr/internal/app"
	"github.com/caoer/mega-asr/internal/mac"
	"github.com/caoer/mega-asr/internal/store"
	"github.com/caoer/mega-asr/internal/takes"
	"github.com/caoer/mega-asr/internal/wechat"
)

// wechatWatch is chat recognition in serve (the menu's WeChat Recognition):
// while on, about once a second, it captures the window in front when a
// chat app's (wechat.AppOf) and, when the picture changed, reads on this
// Mac whom the chat is with (Vision, then internal/wechat); of WeChat it
// reads the messages too and keeps the chat's lines per chat
// (wechat.Recorder). A take asks whom the chat in front is with when it
// starts (chatOf): that window is read then, never taken from an earlier
// look. The side window shows the chat last looked at. What is read stays
// in memory, the chat records, the takes' records and the side window:
// never the model step, a speech engine, the network or the log, which
// gets counts.
type wechatWatch struct {
	on     atomic.Bool
	access atomic.Bool // Screen Recording was allowed at the last look
	rec    *wechat.Recorder
	front  wechat.Front
	wake   chan struct{}

	models string     // megavoice's copy of the compiled recognition models
	mend   sync.Mutex // one mending of text recognition at a time
	mended time.Time  // when a fresh process last compiled the models: the next waits mendEvery
}

// wechatEvery is how often the window in front is looked at.
const wechatEvery = time.Second

// sideLines is how many of a chat's last lines the side window gets.
const sideLines = 80

// takeChatWait is how long a take's start waits to learn whom the chat in
// front is with. Reading a name takes a fraction of it; the first text
// recognition of a run takes many seconds (the system loads its models),
// and a take is not held for that.
const takeChatWait = time.Second

// chatMinW and chatMinH are the smallest window, in points, that can show
// a chat: a smaller one in front (a picker, a preview) is not looked at.
const (
	chatMinW = 320
	chatMinH = 240
)

// warmPNG is a line of text, Chinese and Latin: reading it once has the
// system load its recognition models before the first chat is read.
//
//go:embed wechat_warm.png
var warmPNG []byte

// warmPixels is warmPNG's picture.
func warmPixels() (*wechat.Pixels, error) {
	img, err := png.Decode(bytes.NewReader(warmPNG))
	if err != nil {
		return nil, err
	}
	return wechat.FromImage(img), nil
}

// warmOCR reads warmPNG in this process: `megavoice wechat warm`.
func warmOCR() error {
	pix, err := warmPixels()
	if err != nil {
		return err
	}
	_, err = mac.WeChatOCR(pix)(nil)
	return err
}

// mendEvery is the least time from one fresh process compiling the
// recognition models to the next (it takes seconds of a processor), and
// mendTries readings mendPause apart are made once it has.
const (
	mendEvery = time.Minute
	mendTries = 4
	mendPause = 300 * time.Millisecond
)

// mendCmd is the fresh megavoice that reads a line of text; a test
// replaces it.
var mendCmd = func(ctx context.Context) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	return exec.CommandContext(ctx, exe, "wechat", "warm"), nil
}

// ocr is mac.WeChatOCR over p that mends text recognition. When the
// system has emptied this app's compiled recognition models
// (mac.ErrModels) every reading here fails until they are back: megavoice
// puts its copy of them back (w.models), which takes no time; without a
// copy that works, a fresh megavoice reads warmPNG, which compiles them in
// the seconds a run's first reading takes. The reading is then made again.
func (w *wechatWatch) ocr(p *wechat.Pixels) wechat.OCR {
	read := mac.WeChatOCR(p)
	return func(region *wechat.Box) ([]wechat.Line, error) {
		lines, err := read(region)
		if !errors.Is(err, mac.ErrModels) {
			return lines, err
		}
		w.mend.Lock()
		defer w.mend.Unlock()
		if lines, err = read(region); !errors.Is(err, mac.ErrModels) {
			return lines, err // mended while this reading waited
		}
		if n, rerr := mac.RestoreModels(w.models); rerr != nil {
			log.Printf("wechat: recognition models not put back: %v", rerr)
		} else if n > 0 {
			if lines, err = read(region); !errors.Is(err, mac.ErrModels) {
				log.Printf("wechat: the system had emptied the recognition models: %d files put back", n)
				return lines, err
			}
		}
		if time.Since(w.mended) < mendEvery {
			return nil, err
		}
		start := time.Now()
		w.mended = start
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cmd, cerr := mendCmd(ctx)
		if cerr == nil {
			var out []byte
			if out, cerr = cmd.CombinedOutput(); cerr != nil {
				cerr = fmt.Errorf("%w: %s", cerr, bytes.TrimSpace(out))
			}
		}
		if cerr != nil {
			log.Printf("wechat: text recognition not mended: %v", cerr)
			return nil, err
		}
		w.saveModels()
		// the models are back; this process's next reading may still be
		// the last to fail
		for try := 1; ; try++ {
			if lines, err = read(region); !errors.Is(err, mac.ErrModels) || try == mendTries {
				log.Printf("wechat: the system had emptied the recognition models: compiled again in %d ms, reading %v at try %d", time.Since(start).Milliseconds(), err == nil, try)
				return lines, err
			}
			time.Sleep(mendPause)
		}
	}
}

// saveModels keeps megavoice's copy of the compiled recognition models up
// to date: after a reading that worked, they are whole.
func (w *wechatWatch) saveModels() {
	if n, err := mac.SaveModels(w.models); err != nil {
		log.Printf("wechat: recognition models not copied: %v", err)
	} else if n > 0 {
		log.Printf("wechat: %d compiled recognition model files copied", n)
	}
}

func newWeChatWatch(c app.WeChatConfig) *wechatWatch {
	w := &wechatWatch{
		rec:    &wechat.Recorder{Dir: app.WeChatDir(), KeepPartner: c.KeepPartner},
		wake:   make(chan struct{}, 1),
		models: app.RecognitionModelsDir(),
	}
	w.on.Store(c.On)
	return w
}

// setOn switches recognition on or off at once.
func (w *wechatWatch) setOn(on bool) {
	w.on.Store(on)
	log.Printf("wechat: recognition %v", on)
	w.look()
}

// look wakes run: the window in front is looked at now.
func (w *wechatWatch) look() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// frontChat is the chat app's window in front and its picture, drawn into
// into when it has the size; ok is false when the window in front is no
// chat app's.
func frontChat(into *wechat.Pixels) (win wechat.Window, fw mac.Window, ok bool, err error) {
	fw, ok, err = mac.FrontWindow()
	if err != nil || !ok {
		return win, fw, false, err
	}
	a, ok := wechat.AppOf(fw.Bundle, fw.App)
	if !ok || fw.W < chatMinW || fw.H < chatMinH {
		return win, fw, false, nil
	}
	pix, err := mac.CaptureWindow(fw.ID, into)
	if err != nil {
		return win, fw, false, err
	}
	return wechat.Window{App: a, ID: fw.ID, Scale: float64(pix.W) / fw.W, Pix: pix}, fw, true, nil
}

// chatOf is deliver.ChatOf: whom the chat in front is with, read off the
// window of the chat app running as pid as it is now. A reading not done
// within takeChatWait leaves the take without a chat and goes on, so the
// next take finds its name read.
func (w *wechatWatch) chatOf(pid int32, bundle, name string) *store.Chat {
	a, ok := wechat.AppOf(bundle, name)
	if !ok || !w.on.Load() || !(mac.Screen{}).Access() {
		return nil
	}
	start := time.Now()
	type answer struct {
		front bool
		title *wechat.Title
		err   error
	}
	done := make(chan answer, 1)
	go func() {
		var r answer
		win, fw, ok, err := frontChat(nil)
		r.err = err
		if r.front = err == nil && ok && fw.PID == pid; r.front {
			r.title, r.err = w.front.Name(win, w.ocr(win.Pix.(*wechat.Pixels)))
		}
		done <- r
	}()
	var r answer
	select {
	case r = <-done:
	case <-time.After(takeChatWait):
		log.Printf("wechat: a take's chat in %s: not read within %d ms", a.Key, takeChatWait.Milliseconds())
		return nil
	}
	// the log says how the asking went, never what was read
	log.Printf("wechat: a take's chat in %s: window in front %v, named %v, %d ms", a.Key, r.front, r.title != nil, time.Since(start).Milliseconds())
	if r.err != nil {
		log.Printf("wechat: a take's chat: %v", r.err)
	}
	if r.title == nil {
		return nil
	}
	w.look() // the messages under a name just read are read next
	return &store.Chat{App: a.Key, Name: r.title.Name, Group: r.title.Group}
}

func (w *wechatWatch) run(ctx context.Context) {
	t := time.NewTicker(wechatEvery)
	defer t.Stop()
	var (
		buf    *wechat.Pixels
		sig    wechat.Signature
		win    uint32
		failed string // the error last logged, logged once until it changes
		warmed bool   // text recognition has read its first picture
	)
	// a window in front that cannot be looked at shows no chat: the side
	// window does not keep the one before it
	unreadable := func(err error) {
		w.front.Forget()
		win = 0
		if err.Error() != failed {
			failed = err.Error()
			log.Printf("wechat: %v", err)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-w.wake:
		}
		if !w.on.Load() {
			w.front.Forget()
			buf, win = nil, 0
			continue
		}
		allowed := (mac.Screen{}).Access()
		w.access.Store(allowed)
		if !allowed {
			w.front.Forget()
			win = 0
			continue
		}
		if !warmed {
			// with megavoice's copy of the compiled models in place the
			// run's first reading compiles nothing
			warmed = true
			start := time.Now()
			put, _ := mac.RestoreModels(w.models)
			if pix, err := warmPixels(); err != nil {
				log.Printf("wechat: text recognition: %v", err)
			} else if _, err := w.ocr(pix)(nil); err != nil {
				log.Printf("wechat: text recognition: %v", err)
			} else {
				log.Printf("wechat: text recognition ready in %d ms, %d model files put back", time.Since(start).Milliseconds(), put)
				w.saveModels()
			}
		}
		look, fw, ok, err := frontChat(buf)
		if err != nil {
			unreadable(fmt.Errorf("%w (window %.0fx%.0f)", err, fw.W, fw.H))
			continue
		}
		if !ok {
			continue // the side window keeps the last chat until a chat app is in front again
		}
		buf = look.Pix.(*wechat.Pixels)
		s := wechat.Sign(buf)
		if look.ID == win && s == sig {
			continue
		}
		start := time.Now()
		ocr := w.ocr(buf)
		if look.App.Key != wechat.WeChat {
			title, err := w.front.Name(look, ocr)
			if err != nil {
				unreadable(fmt.Errorf("%w (window %.0fx%.0f)", err, fw.W, fw.H))
				continue
			}
			win, sig, failed = look.ID, s, ""
			log.Printf("wechat: %s read in %d ms: chat %v", look.App.Key, time.Since(start).Milliseconds(), title != nil)
			continue
		}
		scr, err := w.front.Screen(look, ocr)
		if err != nil {
			unreadable(fmt.Errorf("%w (window %.0fx%.0f)", err, fw.W, fw.H))
			continue
		}
		win, sig, failed = look.ID, s, ""
		n, err := w.rec.Observe(scr, time.Now())
		if err != nil && err.Error() != failed {
			failed = err.Error()
			log.Printf("wechat: %v", err)
		}
		bubbles := 0
		if scr != nil {
			bubbles = len(scr.Bubbles)
		}
		log.Printf("wechat: read in %d ms: chat %v, %d bubbles, %d lines kept", time.Since(start).Milliseconds(), scr != nil && scr.Title != nil, bubbles, n)
	}
}

// sideChat is takes.Handler.Chat: recognition's state, the chat last
// looked at and, of a WeChat chat, the last lines of its record.
func (w *wechatWatch) sideChat() *takes.SideChat {
	c := &takes.SideChat{On: w.on.Load(), Access: w.access.Load(), Lines: []wechat.Entry{}}
	a, t := w.front.Chat()
	if !c.On || !c.Access || t == nil {
		return c
	}
	c.App, c.AppName, c.Name, c.Group, c.Members = a.Key, a.Name, t.Name, t.Group, t.Members
	if a.Key != wechat.WeChat {
		return c
	}
	if ls, err := w.rec.Tail(t, sideLines); err != nil {
		log.Printf("wechat: side window: %v", err)
	} else if ls != nil {
		c.Lines = ls
	}
	return c
}

// wechatCmd is `megavoice wechat check [--scale N] [--app NAME] PNG…`:
// chat recognition run on picture files, as serve reads a captured window
// — Vision on this Mac, then internal/wechat — printing whom each chat is
// with and, of WeChat, whose each message is. Needs no permission.
// `megavoice wechat warm` reads one line of text and prints nothing: serve
// runs it to have the system compile the recognition models again
// (wechatWatch.ocr).
func wechatCmd(args []string, out io.Writer) error {
	if len(args) == 1 && args[0] == "warm" {
		return warmOCR()
	}
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprint(os.Stderr, subUsage("wechat"))
		return exitCode(2)
	}
	fs := flag.NewFlagSet("wechat check", flag.ContinueOnError)
	scale := fs.Float64("scale", 2, "pixels a point: 2 for a Retina capture, 1 otherwise")
	of := fs.String("app", "WeChat", "the chat app the pictures are of: its name as macOS shows it, or its bundle id")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() == 0 {
		return exitCode(2)
	}
	a, ok := wechat.AppOf(*of, *of)
	if !ok {
		// an app serve does not read yet: its picture is read as another
		// chat app's, for the name at the top left of the conversation
		a = wechat.App{Key: strings.ToLower(*of), Name: *of}
	}
	var errs []error
	for _, path := range fs.Args() {
		if err := checkPNG(path, *scale, a, out); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
		}
	}
	return errors.Join(errs...)
}

func checkPNG(path string, scale float64, a wechat.App, out io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	img, err := png.Decode(f)
	f.Close()
	if err != nil {
		return err
	}
	pix := wechat.FromImage(img)
	win := wechat.Window{App: a, ID: 1, Scale: scale, Pix: pix}
	var (
		front wechat.Front
		scr   *wechat.Screen
	)
	start := time.Now()
	if a.Key == wechat.WeChat {
		scr, err = front.Screen(win, mac.WeChatOCR(pix))
	} else if title, e := front.Name(win, mac.WeChatOCR(pix)); title != nil {
		scr = &wechat.Screen{Title: title}
	} else {
		err = e
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s (%s, %dx%d, scale %g, %d ms)\n", path, a.Name, pix.W, pix.H, scale, time.Since(start).Milliseconds())
	if scr == nil {
		fmt.Fprintln(out, "  no chat")
		return nil
	}
	fmt.Fprintf(out, "  %s\n", wechat.Header(scr))
	for _, b := range scr.Bubbles {
		cut := ""
		if b.Cut {
			cut = " (cut)"
		}
		fmt.Fprintf(out, "  %-7s %-4s %s%s\n", b.Side, b.Kind, wechat.Who(scr, b)+": "+b.Shown(), cut)
	}
	return nil
}
