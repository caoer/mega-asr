package wechat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// screen is a chat with the given bubbles: "me:text", "them:text",
// "me!text" for a bubble cut at the edge, "me:call 1:05" for a call.
func screen(name string, bs ...string) *Screen {
	s := &Screen{Title: &Title{Name: name}}
	for _, b := range bs {
		side, rest, cut := Me, "", false
		switch {
		case strings.HasPrefix(b, "me:"):
			rest = b[3:]
		case strings.HasPrefix(b, "me!"):
			rest, cut = b[3:], true
		default:
			side, rest = Partner, strings.TrimPrefix(b, "them:")
		}
		bb := Bubble{Side: side, Kind: Text, Text: rest, Cut: cut}
		if d, ok := strings.CutPrefix(rest, "call "); ok {
			bb = Bubble{Side: side, Kind: Call, Duration: d, Text: "Q 通话时长 " + d}
		}
		s.Bubbles = append(s.Bubbles, bb)
	}
	return s
}

func kept(t *testing.T, dir, file string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func TestRecorderKeepsOwnLinesOnce(t *testing.T) {
	dir := t.TempDir()
	r := &Recorder{Dir: dir}
	now := time.Date(2026, 12, 9, 1, 0, 0, 0, time.UTC)
	steps := []struct {
		s    *Screen
		want int
		why  string
	}{
		{screen("老陈", "them:在吗", "me:在", "them:明天开会", "me:好的", "me:几点"), 3, "first sight: every own line"},
		{screen("老陈", "them:在吗", "me:在", "them:明天开会", "me:好的", "me:几点"), 0, "the same frame"},
		{screen("老陈", "them:明天开会", "me:好的", "me:几点", "them:十点", "me:好的"), 1, "scrolled down: the second 好的 is new"},
		{screen("老陈", "me:好的", "me:几点", "them:十点", "me:好的"), 0, "scrolled down further"},
		{screen("老陈", "me:上周的事", "them:在吗", "me:在", "them:明天开会", "me:好的"), 1, "scrolled up: only the older line"},
		{screen("老陈", "me!被切掉的半句", "me:在", "me:好的"), 0, "a cut bubble is not kept; the rest seen"},
		{screen("老陈", "me:几点", "them:十点", "me:好的", "me:call 3:25", "them:call 0:41"), 1, "the user's call; the partner's is not kept"},
	}
	for _, st := range steps {
		n, err := r.Observe(st.s, now)
		if err != nil {
			t.Fatal(err)
		}
		if n != st.want {
			t.Errorf("%s: added %d, want %d", st.why, n, st.want)
		}
	}
	lines := kept(t, dir, "老陈.jsonl")
	all := strings.Join(lines, "\n")
	for _, partner := range []string{"在吗", "明天开会", "十点", "0:41", "被切掉"} {
		if strings.Contains(all, partner) {
			t.Errorf("the record holds %q", partner)
		}
	}
	if len(lines) != 6 {
		t.Errorf("%d lines kept, want 6:\n%s", len(lines), all)
	}
	if !strings.Contains(lines[len(lines)-1], `"kind":"call","duration":"3:25"`) || strings.Contains(lines[len(lines)-1], "通话时长") {
		t.Errorf("the call line: %s", lines[len(lines)-1])
	}

	// a restart reads the record back: nothing on screen is kept twice
	r2 := &Recorder{Dir: dir}
	if n, _ := r2.Observe(screen("老陈", "me:几点", "them:十点", "me:好的", "me:call 3:25"), now); n != 0 {
		t.Errorf("after a restart, %d lines kept again", n)
	}
	if fi, err := os.Stat(filepath.Join(dir, "老陈.jsonl")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("record file mode: %v %v", fi, err)
	}
}

func TestRecorderPartnerSwitchAndChats(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	g := screen("门店运营群", "them:三点", "me:收到")
	g.Title.Group = true
	r := &Recorder{Dir: dir}
	if n, _ := r.Observe(g, now); n != 1 {
		t.Errorf("group: %d", n)
	}
	if n, _ := r.Observe(&Screen{Bubbles: []Bubble{{Side: Me, Kind: Text, Text: "x"}}}, now); n != 0 {
		t.Error("a screen with no title was kept")
	}
	if got := kept(t, dir, "门店运营群（群）.jsonl"); len(got) != 1 || !strings.Contains(got[0], `"group":true`) {
		t.Errorf("group record: %v", got)
	}
	k := &Recorder{Dir: dir, KeepPartner: true}
	if n, _ := k.Observe(screen("a/b", "them:你好", "me:你好"), now); n != 2 {
		t.Errorf("with the partner's lines kept: %d", n)
	}
	if got := kept(t, dir, "a_b.jsonl"); len(got) != 2 {
		t.Errorf("a/b record: %v", got)
	}
}

// The side window reads a chat back: both sides in the order kept, a group
// member by name, the same after a restart, the last n only.
func TestRecorderTail(t *testing.T) {
	dir := t.TempDir()
	s := screen("门店运营群", "them:明天几点到货", "me:上午十点", "them:好的")
	s.Title.Group = true
	s.Bubbles[0].Sender, s.Bubbles[2].Sender = "老周", "小林"
	r := &Recorder{Dir: dir, KeepPartner: true}
	if n, err := r.Observe(s, time.Unix(1700000000, 0)); err != nil || n != 3 {
		t.Fatalf("kept %d, %v; want 3", n, err)
	}
	for _, rec := range []*Recorder{r, {Dir: dir, KeepPartner: true}} { // the second: a restart, from the file
		es, err := rec.Tail(s.Title, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(es) != 2 || es[0].Side != Me || es[0].Text != "上午十点" || es[1].Side != Partner || es[1].Sender != "小林" || es[1].Text != "好的" {
			t.Fatalf("tail %+v, want my line then 小林's", es)
		}
	}
	if es, _ := r.Tail(&Title{Name: "没聊过的人"}, 5); len(es) != 0 {
		t.Fatalf("a chat with no record gave %+v", es)
	}
}

// A title read with the space and without it is one chat: its lines go on
// in the record it has, and either reading gives the same last lines.
func TestRecorderOneChatWhateverTheSpacing(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	if n, _ := (&Recorder{Dir: dir}).Observe(screen("芹菜 Lee", "me:周五到货"), now); n != 1 {
		t.Fatalf("first reading kept %d", n)
	}
	r := &Recorder{Dir: dir}
	if n, _ := r.Observe(screen("芹菜Lee", "me:周五到货", "me:单号发你"), now); n != 1 {
		t.Fatalf("second reading kept %d", n)
	}
	if got := kept(t, dir, "芹菜 Lee.jsonl"); len(got) != 2 {
		t.Fatalf("the record: %v", got)
	}
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Fatalf("%d records for one chat", len(es))
	}
	for _, name := range []string{"芹菜 Lee", "芹菜Lee"} {
		if tail, err := r.Tail(&Title{Name: name}, 10); err != nil || len(tail) != 2 {
			t.Fatalf("tail of %q: %v, %v", name, tail, err)
		}
	}
}
