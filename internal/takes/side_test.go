package takes

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/caoer/mega-asr/internal/compare"
	"github.com/caoer/mega-asr/internal/learn"
	"github.com/caoer/mega-asr/internal/store"
	"github.com/caoer/mega-asr/internal/wechat"
)

// The side window gets, under the key alone, the chat serve gives it and
// the newest takes with their texts; a correction saved as a take's label
// comes back as its ref.
func TestSideWindow(t *testing.T) {
	dir := t.TempDir()
	take(t, dir, "20200314-092653", "dust the pistol gently", "Dust the pistol gently.")
	take(t, dir, "20200314-093500", "water the ferns", "Water the ferns.")
	h := New(dir, &compare.Labels{Path: filepath.Join(t.TempDir(), "labels.jsonl")}, func() []Engine { return nil })
	h.Chat = func() *SideChat {
		return &SideChat{On: true, Access: true, Name: "周总", Lines: []wechat.Entry{
			{At: time.Unix(1700000000, 0), Chat: "周总", Side: wechat.Partner, Kind: wechat.Text, Text: "明天几点到货"},
			{At: time.Unix(1700000060, 0), Chat: "周总", Side: wechat.Me, Kind: wechat.Text, Text: "上午十点"},
		}}
	}
	g := &Guard{Next: h, Key: func() (string, error) { return key, nil }, Port: "7865", Policy: Policy()}

	if w := post(g, "/takes/api/label", `{"id":"20200314-092653","ref":"Dust the pistil gently."}`, nil); w.Code != http.StatusOK {
		t.Fatalf("label: %d %s", w.Code, w.Body)
	}
	var s Side
	w := request(g, http.MethodGet, "/takes/api/side", nil)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &s) != nil {
		t.Fatalf("GET side: %d %s", w.Code, w.Body)
	}
	if len(s.Takes) != 2 || s.Takes[0].ID != "20200314-093500" || s.Takes[0].Text != "Water the ferns." || s.Takes[0].Ref != "" ||
		s.Takes[1].Text != "Dust the pistol gently." || s.Takes[1].Ref != "Dust the pistil gently." || s.Takes[1].Target == nil {
		t.Fatalf("takes %+v, want the newest first, the older one corrected", s.Takes)
	}
	if s.Chat == nil || s.Chat.Name != "周总" || len(s.Chat.Lines) != 2 || s.Chat.Lines[0].Side != wechat.Partner || s.Chat.Lines[1].Text != "上午十点" {
		t.Fatalf("chat %+v", s.Chat)
	}

	nokey := func(r *http.Request) { r.Header.Del(Header); r.Header.Set("Sec-Fetch-Site", "none") }
	if w := request(g, http.MethodGet, "/takes/api/side", nokey); w.Code != http.StatusForbidden {
		t.Errorf("GET side without the key: %d, want 403", w.Code)
	}
	for _, p := range []string{"/takes/side.html", "/takes/side.js", "/takes/side.css"} {
		if w := request(g, http.MethodGet, p, nokey); w.Code != http.StatusOK {
			t.Errorf("GET %s without the key: %d, want the page file", p, w.Code)
		}
	}

	h.Chat = nil // a megavoice without WeChat recognition
	w = request(g, http.MethodGet, "/takes/api/side?n=1", nil)
	s = Side{}
	if json.Unmarshal(w.Body.Bytes(), &s) != nil || s.Chat != nil || len(s.Takes) != 1 {
		t.Fatalf("without recognition, n=1: %s", w.Body)
	}
}

// After the Mac moves from Beijing to New York, the side window and the
// list put the morning takes named on New York's clock first, though the
// evening takes named on Beijing's sort higher by name; paging follows.
func TestNewestFirstAcrossATimeZoneChange(t *testing.T) {
	dir := t.TempDir()
	beijing, newYork := time.FixedZone("CST", 8*3600), time.FixedZone("EST", -5*3600)
	for _, at := range []time.Time{
		time.Date(2026, 12, 10, 17, 55, 2, 0, beijing),
		time.Date(2026, 12, 10, 5, 10, 22, 0, newYork),
		time.Date(2026, 12, 10, 8, 11, 18, 0, newYork),
	} {
		if err := store.Append(filepath.Join(dir, at.Format("20060102-150405")), store.Event{At: at, Ev: "start"}); err != nil {
			t.Fatal(err)
		}
	}
	x := &Index{Dir: dir}
	side, err := x.Side(3)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range side {
		got = append(got, s.ID)
	}
	want := []string{"20261210-081118", "20261210-051022", "20261210-175502"}
	if !slices.Equal(got, want) {
		t.Fatalf("side %v, want %v", got, want)
	}
	before := ""
	for i, id := range want {
		pg, err := x.List(Query{N: 1, Before: before})
		if err != nil || len(pg.Takes) != 1 || pg.Takes[0].ID != id || pg.More != (i < len(want)-1) {
			t.Fatalf("page %d after %q: %+v %v, want %s", i, before, pg.Takes, err, id)
		}
		before = id
	}
}

// A correction saved runs the learning, and the side window shows the take
// with the words its correction taught.
func TestSideShowsWhatACorrectionTaught(t *testing.T) {
	dir := t.TempDir()
	take(t, dir, "20200314-092653", "dust the pistol gently", "Dust the pistol gently.")
	take(t, dir, "20200314-093500", "water the ferns", "Water the ferns.")
	h := New(dir, &compare.Labels{Path: filepath.Join(t.TempDir(), "labels.jsonl")}, func() []Engine { return nil })
	ran := make(chan struct{}, 1)
	h.Learn = func() ([]learn.Pair, error) {
		rows, err := h.Labels.Latest()
		if err != nil || len(rows) == 0 {
			return nil, err
		}
		defer func() { ran <- struct{}{} }()
		return []learn.Pair{{From: "pistol", To: "pistil", Takes: []string{"20200314-092653"}}}, nil
	}
	g := &Guard{Next: h, Key: func() (string, error) { return key, nil }, Port: "7865", Policy: Policy()}
	h.Relearn() // no label yet: nothing learned
	if w := post(g, "/takes/api/label", `{"id":"20200314-092653","ref":"Dust the pistil gently."}`, nil); w.Code != http.StatusOK {
		t.Fatalf("label: %d %s", w.Code, w.Body)
	}
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("the saved label ran no learning")
	}
	h.Relearn() // waits out the run the label started
	<-ran
	var s Side
	if w := request(g, http.MethodGet, "/takes/api/side", nil); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &s) != nil {
		t.Fatalf("GET side: %d %s", w.Code, w.Body)
	}
	if len(s.Takes) != 2 || len(s.Takes[0].Learned) != 0 || len(s.Takes[1].Learned) != 1 || s.Takes[1].Learned[0].To != "pistil" {
		t.Fatalf("takes %+v, want the corrected one with what it taught", s.Takes)
	}
}
