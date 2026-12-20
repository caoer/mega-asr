//go:build darwin

package mac

import (
	"encoding/json"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caoer/mega-asr/internal/wechat"
)

// Vision on this Mac reads the synthetic WeChat screens
// (internal/wechat/testdata/screens) through the same path the menu's
// WeChat recognition takes: pixels to a CGImage, whole-window read, crop
// re-reads, the parser. Title and each bubble's side and kind must be as
// the screen was drawn; a group sender Vision never read is not asked for.
func TestWeChatVision(t *testing.T) {
	pngs, _ := filepath.Glob("../wechat/testdata/screens/*.png")
	if len(pngs) == 0 {
		t.Skip("no screens")
	}
	for _, path := range pngs {
		name := strings.TrimSuffix(filepath.Base(path), ".png")
		var fx struct {
			Scale  float64
			Expect struct {
				Chat    bool
				Title   string
				Group   bool
				Count   int
				Bubbles []struct {
					Side   string
					Sender *string
					Kind   string
				}
			}
		}
		b, err := os.ReadFile(strings.TrimSuffix(path, ".png") + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &fx); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		pix := wechat.FromImage(img)
		scr, lines, err := wechat.Read(pix.W, pix.H, fx.Scale, pix, WeChatOCR(pix))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		e := fx.Expect
		// what a take asks at its start: the name's crop alone names the chat
		var front wechat.Front
		named, err := front.Name(wechat.Window{App: wechat.App{Key: wechat.WeChat}, ID: 1, Scale: fx.Scale, Pix: pix}, WeChatOCR(pix))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if want := e.Chat && e.Title != ""; (named != nil) != want || want && (strings.ReplaceAll(named.Name, " ", "") != strings.ReplaceAll(e.Title, " ", "") || named.Group != e.Group || named.Members != e.Count) {
			t.Errorf("%s: the name's crop gives %+v, want %q group=%v count=%d", name, named, e.Title, e.Group, e.Count)
		}
		if !e.Chat {
			if scr != nil {
				t.Errorf("%s: no chat, read as %+v", name, scr)
			}
			continue
		}
		if scr == nil || scr.Title == nil {
			t.Errorf("%s: no chat read", name)
			continue
		}
		if strings.ReplaceAll(scr.Title.Name, " ", "") != strings.ReplaceAll(e.Title, " ", "") || scr.Title.Group != e.Group || scr.Title.Members != e.Count {
			t.Errorf("%s: title %+v, want %q group=%v count=%d", name, *scr.Title, e.Title, e.Group, e.Count)
		}
		read := map[string]bool{}
		for _, l := range lines {
			read[l.Text] = true
		}
		var got, want []string
		for _, b := range scr.Bubbles {
			got = append(got, string(b.Side)+" "+string(b.Kind)+" "+b.Sender)
		}
		for _, b := range e.Bubbles {
			kind, sender := "text", ""
			if b.Kind != "" {
				kind = b.Kind
			}
			if b.Sender != nil && read[*b.Sender] {
				sender = *b.Sender
			}
			want = append(want, strings.ToLower(b.Side)+" "+kind+" "+sender)
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s:\n got  %v\n want %v", name, got, want)
		}
	}
}

// Vision on this Mac reads the synthetic windows of other chat apps
// (internal/wechat/testdata/apps) through the path a take's start and the
// watcher take: whom the chat is with, from the top left of the
// conversation; a window of one column names nobody.
func TestOtherChatAppsVision(t *testing.T) {
	pngs, _ := filepath.Glob("../wechat/testdata/apps/*.png")
	if len(pngs) == 0 {
		t.Skip("no screens")
	}
	for _, path := range pngs {
		name := strings.TrimSuffix(filepath.Base(path), ".png")
		var fx struct {
			Scale  float64
			App    struct{ Bundle, Name string }
			Expect struct {
				Title string
				Group bool
				Count int
			}
		}
		b, err := os.ReadFile(strings.TrimSuffix(path, ".png") + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &fx); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		app := wechat.App{Key: strings.SplitN(name, "_", 2)[0], Name: fx.App.Name}
		pix := wechat.FromImage(img)
		var front wechat.Front
		title, err := front.Name(wechat.Window{App: app, ID: 1, Scale: fx.Scale, Pix: pix}, WeChatOCR(pix))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		e := fx.Expect
		if (title != nil) != (e.Title != "") || title != nil && (strings.ReplaceAll(title.Name, " ", "") != strings.ReplaceAll(e.Title, " ", "") || title.Group != e.Group || title.Members != e.Count) {
			t.Errorf("%s: %+v, want %q group=%v count=%d", name, title, e.Title, e.Group, e.Count)
		}
	}
}
