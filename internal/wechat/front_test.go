package wechat

import (
	"path/filepath"
	"strings"
	"testing"
)

// ideal is a recogniser that reads lines exactly: the whole frame's, or a
// region's with boxes from the region's corner. calls counts its reads.
func ideal(lines []Line, calls *int) OCR {
	return func(r *Box) ([]Line, error) {
		if calls != nil {
			*calls++
		}
		if r == nil {
			return lines, nil
		}
		var out []Line
		for _, l := range lines {
			if r.holds(l) {
				out = append(out, Line{l.Text, Box{l.Box.Left - r.Left, l.Box.Top - r.Top, l.Box.Right - r.Left, l.Box.Bottom - r.Top}})
			}
		}
		return out, nil
	}
}

func window(t *testing.T, name string, id uint32) (Window, fixture) {
	t.Helper()
	f := load(t, name)
	return Window{App: App{Key: WeChat, Name: "微信"}, ID: id, Scale: f.Scale, Pix: pixels(t, f.png)}, f
}

// The name's crop alone names each chat as the whole window's reading
// does, and no page that is no chat.
func TestReadTitle(t *testing.T) {
	for _, name := range screens {
		f := load(t, name)
		title, chat, err := ReadTitle(f.W, f.H, f.Scale, pixels(t, f.png), ideal(f.Lines, nil))
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case !f.Chat:
			if chat {
				t.Errorf("%s: no chat, read as %+v", name, title)
			}
		case title == nil || title.Name != f.Title || title.Group != f.Group || title.Members != f.Count:
			t.Errorf("%s: title %+v, want %q group=%v count=%d", name, title, f.Title, f.Group, f.Count)
		}
	}
}

// Coming back to a window whose top rows a name was read from costs no
// reading, whatever the messages under them are now; other top rows are
// read; a page that is no chat names nobody.
func TestFrontNamesTheChatByItsPixels(t *testing.T) {
	var front Front
	a, fa := window(t, "one_to_one_remark_light", 7)
	reads := 0
	scr, err := front.Screen(a, ideal(fa.Lines, &reads))
	if err != nil || scr == nil || scr.Title == nil || scr.Title.Name != fa.Title || len(scr.Bubbles) == 0 {
		t.Fatalf("first look: %+v, %v", scr, err)
	}

	// the same window later: new messages under the same title bar
	moved := *a.Pix.(*Pixels)
	moved.Pix = append([]byte(nil), moved.Pix...)
	for i := len(moved.Pix) / 2; i < len(moved.Pix)*3/4; i++ {
		moved.Pix[i] ^= 0x40
	}
	back := a
	back.Pix = &moved
	reads = 0
	if title, err := front.Name(back, ideal(nil, &reads)); err != nil || title == nil || title.Name != fa.Title || reads != 0 {
		t.Fatalf("back at the chat: %+v after %d reads, %v", title, reads, err)
	}

	b, fb := window(t, "group_light", 7)
	if title, err := front.Name(b, ideal(fb.Lines, nil)); err != nil || title == nil || title.Name != fb.Title || !title.Group {
		t.Fatalf("another chat: %+v, %v", title, err)
	}
	if app, title := front.Chat(); app.Key != WeChat || title == nil || title.Name != fb.Title {
		t.Fatalf("the newest look: %+v %+v", app, title)
	}

	// another window with the same pixels is another window
	if title, _ := front.Name(a, ideal(fa.Lines, nil)); title == nil {
		t.Fatal("the first chat again was not named")
	}
	other := a
	other.ID = 8
	reads = 0
	if title, _ := front.Name(other, ideal(fa.Lines, &reads)); title == nil || title.Name != fa.Title || reads == 0 {
		t.Fatalf("another window: %+v after %d reads", title, reads)
	}

	none, fn := window(t, "contact_card_light", 7)
	if title, err := front.Name(none, ideal(fn.Lines, nil)); err != nil || title != nil {
		t.Fatalf("no chat named %+v, %v", title, err)
	}
	if _, title := front.Chat(); title != nil {
		t.Fatalf("a page that is no chat kept %+v", title)
	}
	front.Forget()
	if app, title := front.Chat(); app != (App{}) || title != nil {
		t.Fatalf("forgotten, yet %+v %+v", app, title)
	}
}

// Going from one chat app's window to another's and back reads neither
// again: each window keeps the name read off its own top rows.
func TestFrontRemembersEachWindow(t *testing.T) {
	var front Front
	a, fa := window(t, "one_to_one_remark_light", 7)
	var fx appFixture
	readJSON(t, filepath.Join("testdata", "apps", "telegram_light.json"), &fx)
	app := App{Key: "telegram", Name: fx.App.Name}
	b := Window{App: app, ID: 3, Scale: fx.Scale, Pix: pixels(t, filepath.Join("testdata", "apps", "telegram_light.png"))}
	reads := 0
	for i := range 3 {
		ta, err := front.Name(a, ideal(fa.Lines, &reads))
		if err != nil || ta == nil || ta.Name != fa.Title {
			t.Fatalf("round %d, WeChat: %+v, %v", i, ta, err)
		}
		tb, err := front.Name(b, ideal(lines(fx.Lines), &reads))
		if err != nil || tb == nil || tb.Name != fx.Expect.Title {
			t.Fatalf("round %d, Telegram: %+v, %v", i, tb, err)
		}
		if got, _ := front.Chat(); got != app {
			t.Fatalf("round %d: the newest look is of %+v", i, got)
		}
	}
	if reads != 2 {
		t.Errorf("two windows read %d times in three rounds", reads)
	}
}

// The whole window's reading names a WeChat chat for good. The name's
// crop alone, which a take asks of rows not seen before, names it until
// then (here the crop is read with a letter wrong); and once the whole
// window has named the rows, a later reading of them that differs (here
// without the space) does not rename the chat.
func TestFrontTheWholeWindowNamesAChatForGood(t *testing.T) {
	var front Front
	a, fa := window(t, "one_to_one_nickname_light", 7)
	retitled := func(as string) []Line {
		ls := append([]Line(nil), fa.Lines...)
		for i := range ls {
			if fa.Roles[i] == "title" {
				ls[i].Text = as
			}
		}
		return ls
	}
	nameCrop := func(r *Box) bool { return r != nil && r.Top < scaler(fa.Scale).p(20) }
	cropWrong := func(r *Box) ([]Line, error) {
		if nameCrop(r) {
			return ideal(retitled("Sunnv 小王"), nil)(r)
		}
		return ideal(fa.Lines, nil)(r)
	}
	if title, err := front.Name(a, cropWrong); err != nil || title == nil || title.Name != "Sunnv 小王" {
		t.Fatalf("the crop alone: %+v, %v", title, err)
	}
	scr, err := front.Screen(a, cropWrong)
	if err != nil || scr == nil || scr.Title == nil || scr.Title.Name != fa.Title || len(scr.Bubbles) == 0 {
		t.Fatalf("the whole window: %+v, %v", scr, err)
	}
	if title, _ := front.Name(a, cropWrong); title == nil || title.Name != fa.Title {
		t.Fatalf("a take after it: %+v", title)
	}
	scr, err = front.Screen(a, ideal(retitled("Sunny小王"), nil))
	if err != nil || scr == nil || scr.Title == nil || scr.Title.Name != fa.Title {
		t.Fatalf("read again without the space: %+v, %v", scr, err)
	}
}

// Where the whole window's reading finds no title (here it misses the
// name) the name's crop names the chat.
func TestFrontTakesTheCropsNameWhenTheWholeWindowHasNone(t *testing.T) {
	var front Front
	a, fa := window(t, "one_to_one_remark_light", 7)
	var rest []Line
	for i, l := range fa.Lines {
		if fa.Roles[i] != "title" {
			rest = append(rest, l)
		}
	}
	missed := func(r *Box) ([]Line, error) {
		if r == nil {
			return rest, nil
		}
		return ideal(fa.Lines, nil)(r)
	}
	scr, err := front.Screen(a, missed)
	if err != nil || scr == nil || scr.Title == nil || scr.Title.Name != fa.Title {
		t.Fatalf("the whole window: %+v, %v", scr, err)
	}
}

// typingOver is w with its title bar repainted to say the partner is
// typing, and the recogniser that reads it so.
func typingOver(t *testing.T, w Window, says string) (Window, OCR) {
	t.Helper()
	src := w.Pix.(*Pixels)
	s := scaler(w.Scale)
	L, _ := readLayout(src.W, src.H, s, nil, src)
	if L.nameBox.Right <= L.nameBox.Left {
		t.Fatal("no name to paint over")
	}
	p := &Pixels{W: src.W, H: src.H, Pix: append([]byte(nil), src.Pix...)}
	// longer ink than the name: the box readLayout finds grows with it
	ink := Box{L.nameBox.Left + s.p(5), s.p(20), L.nameBox.Right + s.p(40), s.p(36)}
	for y := ink.Top; y < ink.Bottom; y++ {
		for x := ink.Left; x < ink.Right; x += 2 {
			copy(p.Pix[(y*p.W+x)*4:], []byte{0x20, 0x20, 0x20})
		}
	}
	w.Pix = p
	return w, func(r *Box) ([]Line, error) {
		if r == nil {
			return []Line{{says, ink}}, nil
		}
		return []Line{{says, Box{ink.Left - r.Left, ink.Top - r.Top, ink.Right - r.Left, ink.Bottom - r.Top}}}, nil
	}
}

// A title bar saying the partner is typing keeps the chat named before it
// over the same messages, in Chinese and in English; over other messages
// it names nobody, and it is never read as a chat called Typing.
func TestFrontKeepsTheChatWhileThePartnerTypes(t *testing.T) {
	for _, says := range []string{"对方正在输入...", "Typing..."} {
		var front Front
		a, fa := window(t, "one_to_one_remark_light", 7)
		if title, _ := front.Name(a, ideal(fa.Lines, nil)); title == nil {
			t.Fatal("the chat was not named")
		}
		typing, ocr := typingOver(t, a, says)
		if title, err := front.Name(typing, ocr); err != nil || title == nil || title.Name != fa.Title {
			t.Fatalf("%s over the same messages: %+v, %v", says, title, err)
		}
		scr, err := front.Screen(typing, ocr)
		if err != nil || scr == nil || scr.Title == nil || scr.Title.Name != fa.Title {
			t.Fatalf("%s, the whole window: %+v, %v", says, scr, err)
		}

		b, _ := window(t, "one_to_one_nickname_light", 7)
		elsewhere, ocrB := typingOver(t, b, says)
		if title, err := front.Name(elsewhere, ocrB); err != nil || title != nil {
			t.Fatalf("%s over other messages named %+v, %v", says, title, err)
		}
		// the typing title bar is the same pixels in every chat: it names none
		if title, _ := front.Name(typing, ocr); title == nil || title.Name != fa.Title {
			t.Fatalf("%s, back over the first messages: %+v", says, title)
		}
	}
}

// The synthetic windows of other chat apps (testdata/apps, by
// synth_apps.py): the name at the top left of the conversation, whatever
// columns, bars and panels stand around it; a window of one column names
// nobody.
var appScreens = []string{
	"telegram_light", "telegram_info_dark", "whatsapp_dark", "lark_light", "dingtalk_light", "qq_group_light",
	"messages_light", "settings_light",
}

type appFixture struct {
	Width, Height int
	Scale         float64
	App           struct{ Bundle, Name string }
	Lines         []jsonLine
	Expect        struct {
		Title string
		Group bool
		Count int
	}
}

func TestPaneTitle(t *testing.T) {
	for _, name := range appScreens {
		var fx appFixture
		readJSON(t, filepath.Join("testdata", "apps", name+".json"), &fx)
		app := App{Key: strings.SplitN(name, "_", 2)[0], Name: fx.App.Name}
		pix := pixels(t, filepath.Join("testdata", "apps", name+".png"))
		title, err := PaneTitle(fx.Width, fx.Height, fx.Scale, pix, ideal(lines(fx.Lines), nil), app)
		if err != nil {
			t.Fatal(err)
		}
		e := fx.Expect
		switch {
		case e.Title == "":
			if title != nil {
				t.Errorf("%s: nobody, read as %+v", name, title)
			}
		case title == nil || title.Name != e.Title || title.Group != e.Group || title.Members != e.Count:
			t.Errorf("%s: %+v, want %q group=%v count=%d", name, title, e.Title, e.Group, e.Count)
		}
		// through Front, as a take asks: read once, then known by its pixels
		var front Front
		reads := 0
		w := Window{App: app, ID: 3, Scale: fx.Scale, Pix: pix}
		for range 2 {
			got, err := front.Name(w, ideal(lines(fx.Lines), &reads))
			if err != nil || (got == nil) != (title == nil) || got != nil && got.Name != title.Name {
				t.Errorf("%s through Front: %+v, %v", name, got, err)
			}
		}
		if reads > 1 {
			t.Errorf("%s: the same pixels read %d times", name, reads)
		}
	}
}

// A chat app whose window is read is known by its bundle id, or by its
// name when the bundle id is another build's; another app is none.
func TestAppOf(t *testing.T) {
	for _, c := range []struct{ bundle, name, key string }{
		{"com.tencent.xinWeChat", "WeChat", WeChat},
		{"com.tencent.xinWeChat.next", "微信", WeChat},
		{"ru.keepcoder.Telegram", "Telegram", ""},
		{"com.apple.Safari", "Safari", ""},
		{"com.apple.Terminal", "", ""},
	} {
		a, ok := AppOf(c.bundle, c.name)
		if ok != (c.key != "") || a.Key != c.key || ok && a.Name != c.name {
			t.Errorf("%s %q: %+v %v, want %q", c.bundle, c.name, a, ok, c.key)
		}
	}
}
