package wechat

import "sync"

// Window is a chat app's window in front, as one look takes it.
type Window struct {
	App   App
	ID    uint32  // the window's number
	Scale float64 // pixels a point
	Pix   Frame
}

// Front follows whom the chat in front is with, one look at a window at a
// time. A name belongs to the pixels it was read from, never to how
// lately it was read:
//   - a window showing the top rows a name was read from shows that chat,
//     whenever it is looked at again;
//   - other rows are read, and name the chat or nobody;
//   - WeChat's title bar saying the partner is typing keeps the chat named
//     before it while the messages under it are the same pixels.
//
// A take asks Name when it starts; the watcher asks Name, or Screen for
// WeChat's messages, when the picture changes. Both may ask at once. Of
// WeChat the whole window's reading (Screen) names a chat for good: the
// name's crop alone (Name on rows not seen before) names it until then.
type Front struct {
	mu    sync.Mutex
	last  *look            // the newest look
	named map[uint32]*look // by window, the newest look whose own top rows name its chat
}

type look struct {
	app    App
	win    uint32
	head   uint64 // the top rows, where the name is
	body   uint64 // WeChat: the messages under the title bar
	title  *Title // nil: no name
	typing bool   // WeChat's title bar says the partner is typing
	whole  bool   // the title is the whole window's reading, not the name's crop alone
}

// headRows is how far down, in points, an app's window names the chat.
func headRows(a App) float64 {
	if a.Key == WeChat {
		return 48
	}
	return paneBand
}

func (f *Front) see(w Window) look {
	s, width, height := scaler(w.Scale), w.Pix.Width(), w.Pix.Height()
	k := look{app: w.App, win: w.ID, head: sign(w.Pix, Box{0, 0, width, min(height, s.p(headRows(w.App)))})}
	if w.App.Key == WeChat {
		k.body = sign(w.Pix, Box{width / 2, min(height, s.p(64)), width, height / 2})
	}
	return k
}

// known is the name already read off k's top rows, k then being the
// newest look; with whole, only a name the whole window's reading gave.
func (f *Front) known(k look, whole bool) (*Title, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, o := range []*look{f.named[k.win], f.last} {
		if o != nil && !o.typing && o.win == k.win && o.head == k.head && (o.whole || !whole) {
			k.title, k.whole = o.title, o.whole
			f.keepLocked(k)
			return k.title, true
		}
	}
	return nil, false
}

// keep makes k, its top rows just read, the newest look, and gives its
// chat.
func (f *Front) keep(k look) *Title {
	f.mu.Lock()
	defer f.mu.Unlock()
	if k.typing {
		k.title = nil
		if n := f.named[k.win]; n != nil && n.body == k.body {
			k.title = n.title
		}
	}
	f.keepLocked(k)
	return k.title
}

func (f *Front) keepLocked(k look) {
	f.last = &k
	if k.title != nil && !k.typing {
		if f.named == nil {
			f.named = map[uint32]*look{}
		}
		f.named[k.win] = &k
	}
}

// Name reads whom the chat in w is with, and nothing else of the window:
// the name's own crop in WeChat, the top left of the conversation in
// another app. nil when the window names nobody.
func (f *Front) Name(w Window, ocr OCR) (*Title, error) {
	k := f.see(w)
	if t, ok := f.known(k, false); ok {
		return t, nil
	}
	var err error
	if w.App.Key == WeChat {
		var chat bool
		k.title, chat, err = ReadTitle(w.Pix.Width(), w.Pix.Height(), w.Scale, w.Pix, ocr)
		k.typing = chat && k.title == nil
	} else {
		k.title, err = PaneTitle(w.Pix.Width(), w.Pix.Height(), w.Scale, w.Pix, ocr, w.App)
	}
	if err != nil {
		return nil, err
	}
	return f.keep(k), nil
}

// Screen reads the whole of WeChat's window w: the messages on screen and
// whom the chat is with. Top rows the whole window was read under before
// keep the name read then, so one chat is not named two ways as a
// recogniser's reading of the same pixels varies with what is under them;
// otherwise the title this reading finds names the chat; where it finds
// none, Name's rules do. nil when the window shows no chat; Title is nil
// when its chat cannot be named.
func (f *Front) Screen(w Window, ocr OCR) (*Screen, error) {
	k := f.see(w)
	scr, _, err := Read(w.Pix.Width(), w.Pix.Height(), w.Scale, w.Pix, ocr)
	if err != nil {
		return nil, err
	}
	var t *Title
	if o, ok := f.known(k, true); ok {
		t = o
	} else if scr != nil && scr.Title != nil {
		k.title, k.whole = scr.Title, true
		t = f.keep(k)
	} else if o, ok := f.known(k, false); ok {
		t = o
	} else {
		k.typing = scr != nil
		t = f.keep(k)
	}
	if scr == nil {
		if t == nil {
			return nil, nil
		}
		scr = &Screen{}
	}
	scr.Title = t
	return scr, nil
}

// Chat is the chat of the newest look: its app, and nil when that look
// named nobody or there was none.
func (f *Front) Chat() (App, *Title) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.last == nil {
		return App{}, nil
	}
	return f.last.app, f.last.title
}

// Forget drops the newest look: no chat is in front until the next look.
// The names read stay with their pixels.
func (f *Front) Forget() {
	f.mu.Lock()
	f.last = nil
	f.mu.Unlock()
}
