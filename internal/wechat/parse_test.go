package wechat

import (
	"encoding/json"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
)

// The screens in testdata/screens are synthetic Mac WeChat 4.x windows with
// invented content (tools/synth_screens.py on branch wechat-mac-trial, plus
// call_record_light): a 1:1 remark, a nickname on a low-contrast pane in a
// large window, a group with senders and a system notice, dark mode, 1x
// with a draft, a long chat cut off under the header, a call record, and
// two pages that are no chat (a contact card, nothing open). Each has the
// chat list beside it. screens-ocr holds RapidOCR's reading of them and
// screens-vision Apple Vision's, with its crop re-reads.
var screens = []string{
	"one_to_one_remark_light", "one_to_one_nickname_light", "group_light", "group_dark",
	"one_to_one_dark_1x", "long_chat_light", "call_record_light", "contact_card_light", "no_chat_dark", "title_toolbar_light",
}

type fixture struct {
	W, H   int
	Scale  float64
	Lines  []Line
	Roles  []string
	Chat   bool
	Title  string
	Group  bool
	Count  int
	Expect []want
	png    string
}

type want struct{ Side, Text, Sender, Kind string }

type jsonLine struct {
	Text string `json:"text"`
	Box  [4]int `json:"box"`
	Role string `json:"role"`
}

func lines(js []jsonLine) []Line {
	out := make([]Line, len(js))
	for i, l := range js {
		out[i] = Line{l.Text, Box{l.Box[0], l.Box[1], l.Box[2], l.Box[3]}}
	}
	return out
}

func load(t *testing.T, name string) fixture {
	t.Helper()
	var raw struct {
		Width, Height int
		Scale         float64
		Lines         []jsonLine
		Expect        struct {
			Chat    bool
			Title   string
			Group   bool
			Count   int
			Bubbles []struct {
				Side, Text string
				Sender     *string
				Kind       string
			}
		}
	}
	readJSON(t, filepath.Join("testdata", "screens", name+".json"), &raw)
	f := fixture{W: raw.Width, H: raw.Height, Scale: raw.Scale, Lines: lines(raw.Lines), Chat: raw.Expect.Chat,
		Title: raw.Expect.Title, Group: raw.Expect.Group, Count: raw.Expect.Count, png: filepath.Join("testdata", "screens", name+".png")}
	for _, l := range raw.Lines {
		f.Roles = append(f.Roles, l.Role)
	}
	for _, b := range raw.Expect.Bubbles {
		w := want{Side: strings.ToLower(b.Side), Text: b.Text, Kind: "text"}
		if b.Sender != nil {
			w.Sender = *b.Sender
		}
		if b.Kind != "" {
			w.Kind = b.Kind
		}
		f.Expect = append(f.Expect, w)
	}
	return f
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func pixels(t *testing.T, path string) *Pixels {
	t.Helper()
	r, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	img, err := png.Decode(r)
	if err != nil {
		t.Fatal(err)
	}
	return FromImage(img)
}

// Ideal boxes, jittered ±3 px as a recogniser's boxes are: title, sides,
// senders, kinds and text must all be exact, with pixels and with boxes
// alone.
func TestIdealBoxes(t *testing.T) {
	jitter := []int{0, 3, -2, 1, -3, 2}
	for _, name := range screens {
		f := load(t, name)
		ls := make([]Line, len(f.Lines))
		for i, l := range f.Lines {
			j := jitter[i%len(jitter)]
			ls[i] = Line{l.Text, Box{l.Box.Left + j, l.Box.Top - j, l.Box.Right - j, l.Box.Bottom + j}}
		}
		for _, px := range []bool{true, false} {
			var fr Frame
			if px {
				fr = pixels(t, f.png)
			}
			verify(t, fmt.Sprintf("%s pixels=%v", name, px), f, Parse(f.W, f.H, f.Scale, ls, fr), true)
		}
	}
}

// RapidOCR's and Apple Vision's real readings: title, sides and senders
// exact, text at least 0.85 similar. A sender the engine never read (dark
// mode's grey names are the likeliest) is not asked of the parser. Where
// the fixture has the Mac's crop re-reads, they are replayed.
func TestEngines(t *testing.T) {
	for _, dir := range []string{"screens-ocr", "screens-vision"} {
		for _, name := range screens {
			path := filepath.Join("testdata", dir, name+".json")
			if _, err := os.Stat(path); err != nil {
				continue // a screen made after the engine's run
			}
			f := load(t, name)
			var raw struct {
				Lines []jsonLine
				Crops []struct {
					Region [4]int
					Lines  []jsonLine
				}
			}
			readJSON(t, path, &raw)
			whole := lines(raw.Lines)
			fr := pixels(t, f.png)
			scr, merged, err := Read(f.W, f.H, f.Scale, fr, func(r *Box) ([]Line, error) {
				if r == nil {
					return whole, nil
				}
				for _, c := range raw.Crops {
					if (Box{c.Region[0], c.Region[1], c.Region[2], c.Region[3]}) == *r {
						return lines(c.Lines), nil
					}
				}
				var out []Line
				for _, l := range whole {
					if r.holds(l) {
						out = append(out, Line{l.Text, Box{l.Box.Left - r.Left, l.Box.Top - r.Top, l.Box.Right - r.Left, l.Box.Bottom - r.Top}})
					}
				}
				return out, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			read := map[string]bool{}
			for _, l := range merged {
				read[norm(l.Text)] = true
			}
			for i, b := range f.Expect {
				if b.Sender != "" && !read[norm(b.Sender)] {
					f.Expect[i].Sender = ""
				}
			}
			verify(t, dir+"/"+name+" pixels=true", f, scr, false)
			verify(t, dir+"/"+name+" pixels=false", f, Parse(f.W, f.H, f.Scale, merged, nil), false)
		}
	}
}

// 混排姓名可能被拆成几个文字框；右侧更高的按钮也可能被读成汉字和字母。
func TestTitleIsAnchoredAtChatPane(t *testing.T) {
	for _, scale := range []float64{1, 2} {
		s := scaler(scale)
		box := func(x0, y0, x1, y1 int) Box {
			return Box{s.p(float64(x0)), s.p(float64(y0)), s.p(float64(x1)), s.p(float64(y1))}
		}
		button := Line{"Q、G", box(480, 15, 540, 33)}
		for _, tc := range []struct {
			label, want string
			lines       []Line
		}{
			{"mixed", "云杉 Studio", []Line{{"云杉", box(16, 17, 44, 30)}, {"Studio", box(49, 17, 92, 30)}}},
			{"one_letter", "G", []Line{{"G", box(16, 17, 24, 30)}}},
			{"buttons_only", "", nil},
			{"buttons_and_body", "", []Line{{"分享", box(18, 50, 47, 62)}}},
		} {
			t.Run(fmt.Sprintf("%s_%gx", tc.label, scale), func(t *testing.T) {
				screen := Parse(s.p(600), s.p(410), scale, append([]Line{button}, tc.lines...), nil)
				got := ""
				if screen != nil && screen.Title != nil {
					got = screen.Title.Name
				}
				if got != tc.want {
					t.Fatalf("title = %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// 全图识别漏掉左侧名字或把整排按钮并入名字时，只复读姓名所在的像素。
func TestTitleRecoveredFromNameCrop(t *testing.T) {
	f := load(t, "one_to_one_nickname_light")
	frame := pixels(t, f.png)
	var title Line
	var rest []Line
	for i, l := range f.Lines {
		if f.Roles[i] == "title" {
			title = l
		} else {
			rest = append(rest, l)
		}
	}
	button := Line{"Q", Box{f.W - 200, title.Box.Top - 5, f.W - 80, title.Box.Bottom}}
	b := title.Box
	for _, tc := range []struct {
		label string
		first []Line
	}{
		{"missing", nil},
		{"fused", []Line{{title.Text + " Q", Box{b.Left, b.Top, button.Box.Right, b.Bottom}}}},
		{"partial", []Line{{"S", Box{b.Left, b.Top, b.Left + 8, b.Bottom}}}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			whole := append([]Line{button}, rest...)
			whole = append(whole, tc.first...)
			nameReads := 0
			screen, _, err := Read(f.W, f.H, f.Scale, frame, func(r *Box) ([]Line, error) {
				if r == nil {
					return whole, nil
				}
				if !r.holds(title) {
					return nil, nil
				}
				if r.Right <= title.Box.Right || r.Right >= button.Box.Left || r.Left > title.Box.Left {
					t.Fatalf("name crop %+v for title %+v, button %+v", r, title.Box, button.Box)
				}
				nameReads++
				b := title.Box
				return []Line{{title.Text, Box{b.Left - r.Left, b.Top - r.Top, b.Right - r.Left, b.Bottom - r.Top}}}, nil
			})
			if err != nil || nameReads != 1 || screen == nil || screen.Title == nil || screen.Title.Name != f.Title {
				t.Fatalf("name reads %d, screen %+v, err %v; want %q", nameReads, screen, err, f.Title)
			}
		})
	}
}

// When the whole-window read misses the short messages (three characters
// or fewer, what Vision drops), the second pass finds their bubbles by
// colour and reads them again; the result equals the ideal one. The control
// shows messages are missing without it.
func TestRereadRecoversShortBubbles(t *testing.T) {
	dropped := 0
	for _, name := range screens {
		f := load(t, name)
		var missing []Line
		short := 0
		for i, l := range f.Lines {
			if (f.Roles[i] == "me" || f.Roles[i] == "them") && len([]rune(l.Text)) <= 3 {
				short++
				continue
			}
			missing = append(missing, l)
		}
		dropped += short
		fr := pixels(t, f.png)
		crops := 0
		scr, _, _ := Read(f.W, f.H, f.Scale, fr, func(r *Box) ([]Line, error) {
			if r == nil {
				return missing, nil
			}
			crops++
			var out []Line
			for _, l := range f.Lines {
				if r.holds(l) {
					out = append(out, Line{l.Text, Box{l.Box.Left - r.Left, l.Box.Top - r.Top, l.Box.Right - r.Left, l.Box.Bottom - r.Top}})
				}
			}
			return out, nil
		})
		if crops < short {
			t.Errorf("%s: %d crops for %d short messages", name, crops, short)
		}
		verify(t, name+" reread", f, scr, true)
		if f.Chat && short > 0 {
			if without := Parse(f.W, f.H, f.Scale, missing, fr); without != nil && len(without.Bubbles) == len(f.Expect) {
				t.Errorf("%s: the control without the second pass is not missing messages", name)
			}
		}
	}
	if dropped < 5 {
		t.Errorf("only %d short messages across the screens", dropped)
	}
}

// A call record is a call with its length, never a message: as the ideal
// boxes give it, and as Vision reads the icon (a letter) in its own box
// beside the text.
func TestCallRecord(t *testing.T) {
	f := load(t, "call_record_light")
	fr := pixels(t, f.png)
	ls := append([]Line(nil), f.Lines...)
	for i, l := range ls {
		if strings.Contains(l.Text, "通话时长") {
			// the icon as its own box, read as a letter, left of the text
			ls[i].Text = strings.TrimSpace(strings.TrimLeftFunc(l.Text, func(r rune) bool { return !unicode.Is(unicode.Han, r) }))
			icon, gap := int(16*f.Scale), int(6*f.Scale) // the drawn icon, 6 points left of the text
			ls = append(ls, Line{"Q", Box{l.Box.Left - gap - icon, l.Box.Top, l.Box.Left - gap, l.Box.Bottom}})
		}
	}
	for _, px := range []bool{true, false} {
		var frame Frame
		if px {
			frame = fr
		}
		scr := Parse(f.W, f.H, f.Scale, ls, frame)
		verify(t, fmt.Sprintf("call split pixels=%v", px), f, scr, false)
	}
	for _, tc := range []struct{ text, dur string }{
		{"Q Duration 00:12", "0:12"}, {"QDuration 03:05", "3:05"}, {"通话时长 01:02:03", "1:02:03"},
		{"通话时长 00:00:41", "0:41"}, {"& 通话时长 12:00", "12:00"},
	} {
		m := callText.FindStringSubmatch(tc.text)
		if m == nil {
			t.Errorf("%q: not a call", tc.text)
			continue
		}
		if d := duration(m[1], m[2], m[3]); d != tc.dur {
			t.Errorf("%q: duration %q, want %q", tc.text, d, tc.dur)
		}
	}
	for _, msg := range []string{"通话时长是多少", "Duration matters", "我们 12:00 见"} {
		if callText.MatchString(msg) {
			t.Errorf("%q read as a call", msg)
		}
	}
}

// The long chat is cut off under the header: its first bubble is Cut,
// the rest are whole.
func TestCut(t *testing.T) {
	f := load(t, "long_chat_light")
	scr := Parse(f.W, f.H, f.Scale, f.Lines, pixels(t, f.png))
	if scr == nil || len(scr.Bubbles) < 2 {
		t.Fatalf("long chat: %+v", scr)
	}
	if !scr.Bubbles[0].Cut {
		t.Errorf("the first bubble, cut by the header, is not Cut: %+v", scr.Bubbles[0])
	}
	for _, b := range scr.Bubbles[1:] {
		if b.Cut {
			t.Errorf("a whole bubble is Cut: %+v", b)
		}
	}
}

func TestSignatureNoticesChange(t *testing.T) {
	a := pixels(t, "testdata/screens/group_light.png")
	b := pixels(t, "testdata/screens/group_dark.png")
	if Sign(a) != Sign(a) {
		t.Error("one frame, two signatures")
	}
	if Sign(a) == Sign(b) {
		t.Error("light and dark, one signature")
	}
}

func TestPanelLines(t *testing.T) {
	f := load(t, "group_light")
	scr := Parse(f.W, f.H, f.Scale, f.Lines, pixels(t, f.png))
	if h := Header(scr); h != "群聊：门店运营群（28 人）" {
		t.Errorf("header %q", h)
	}
	var who []string
	for _, b := range scr.Bubbles {
		who = append(who, Who(scr, b))
	}
	if got := strings.Join(who, " "); got != "店长阿梅 老周 我 小林 我" {
		t.Errorf("who: %s", got)
	}
	if (Bubble{Kind: Call, Duration: "1:05"}).Shown() != "通话 1:05" {
		t.Error("a call does not show as 通话")
	}
}

func verify(t *testing.T, label string, f fixture, s *Screen, exact bool) {
	t.Helper()
	if !f.Chat {
		if s != nil {
			t.Errorf("%s: no chat, read as %+v", label, s)
		}
		return
	}
	if s == nil || s.Title == nil {
		t.Errorf("%s: no chat or no title: %+v", label, s)
		return
	}
	if norm(s.Title.Name) != norm(f.Title) || s.Title.Group != f.Group || s.Title.Members != f.Count {
		t.Errorf("%s: title %+v, want %q group=%v count=%d", label, *s.Title, f.Title, f.Group, f.Count)
	}
	var got, exp []string
	for _, b := range s.Bubbles {
		got = append(got, fmt.Sprintf("%s %s %s", b.Side, b.Kind, or(b.Sender)))
	}
	for _, b := range f.Expect {
		exp = append(exp, fmt.Sprintf("%s %s %s", b.Side, b.Kind, or(b.Sender)))
	}
	if strings.Join(got, "|") != strings.Join(exp, "|") {
		t.Errorf("%s: bubbles\n got  %v\n want %v", label, got, exp)
		return
	}
	for i, w := range f.Expect {
		g := s.Bubbles[i].Text
		if exact && norm(g) != norm(w.Text) || !exact && similarity(norm(g), norm(w.Text)) < 0.85 {
			t.Errorf("%s: bubble %d %q, want %q", label, i, g, w.Text)
		}
	}
}

func or(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// norm drops white space and turns full-width ASCII half-width: recognisers
// are not steady on the width of brackets and commas.
func norm(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
		case r >= 0xFF01 && r <= 0xFF5E:
			b.WriteRune(r - 0xFEE0)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// similarity is 1 − edit distance / the longer length, over letters and
// digits.
func similarity(a, b string) float64 {
	keep := func(s string) []rune {
		var out []rune
		for _, r := range s {
			if unicode.IsLetter(r) || unicode.IsNumber(r) {
				out = append(out, r)
			}
		}
		return out
	}
	x, y := keep(a), keep(b)
	d := make([]int, len(y)+1)
	for j := range d {
		d[j] = j
	}
	for i := 1; i <= len(x); i++ {
		prev := d[0]
		d[0] = i
		for j := 1; j <= len(y); j++ {
			cur := d[j]
			c := 1
			if x[i-1] == y[j-1] {
				c = 0
			}
			d[j] = min(d[j]+1, d[j-1]+1, prev+c)
			prev = cur
		}
	}
	return 1 - float64(d[len(y)])/float64(max(len(x), len(y), 1))
}
