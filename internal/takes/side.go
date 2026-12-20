package takes

import (
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/caoer/mega-asr/internal/learn"
	"github.com/caoer/mega-asr/internal/store"
	"github.com/caoer/mega-asr/internal/wechat"
)

// The side window (page/side.html) is one narrow page beside the app the
// user types into: whom the chat in front is with, in any chat app; of a
// WeChat chat what recognition reads, both sides; and the user's newest
// takes into any app, each with its text to correct. A correction is the
// take's label (POST /takes/api/label), the one the Takes page writes, and
// a take shows the words its correction taught megavoice (Handler.Learn).

// SideChat is chat recognition as the side window shows it.
type SideChat struct {
	On      bool           `json:"on"`                 // wechat.on
	Access  bool           `json:"access"`             // Screen Recording is allowed
	App     string         `json:"app,omitempty"`      // the chat app last looked at: its key ("wechat", "telegram", …)
	AppName string         `json:"app_name,omitempty"` // and its name, as macOS gives it
	Name    string         `json:"name"`               // whom its chat in front is with; "" nobody
	Group   bool           `json:"group,omitempty"`
	Members int            `json:"members,omitempty"`
	Lines   []wechat.Entry `json:"lines"` // WeChat: the last lines of that chat's record, oldest first
}

// SideTake is a take as the side window shows it.
type SideTake struct {
	ID      string        `json:"id"`
	At      time.Time     `json:"at"`
	State   string        `json:"state"`
	Target  *store.Target `json:"target,omitempty"`
	Text    string        `json:"text"`              // the delivered text
	Ref     string        `json:"ref,omitempty"`     // the label's corrected text
	Learned []learn.Pair  `json:"learned,omitempty"` // the words that correction taught megavoice
}

// Side is the side window's whole state.
type Side struct {
	Chat  *SideChat  `json:"chat"` // null: this megavoice has no WeChat recognition
	Takes []SideTake `json:"takes"`
}

// side answers GET /takes/api/side?n=: the chat and the newest n takes
// (default 20, at most 100), newest first.
func (h *Handler) side(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n <= 0 || n > 100 {
		n = 20
	}
	ts, err := h.index.Side(n)
	if err != nil {
		refuse(w, err)
		return
	}
	if by := h.learned.Load(); by != nil {
		for i := range ts {
			ts[i].Learned = (*by)[ts[i].ID]
		}
	}
	out := Side{Takes: ts}
	if h.Chat != nil {
		out.Chat = h.Chat()
	}
	reply(w, out, nil)
}

// Side is the newest n takes with their delivered and corrected texts.
func (x *Index) Side(n int) ([]SideTake, error) {
	pg, err := x.List(Query{N: n})
	if err != nil {
		return nil, err
	}
	out := make([]SideTake, 0, len(pg.Takes))
	x.mu.Lock()
	for _, row := range pg.Takes {
		out = append(out, SideTake{ID: row.ID, At: row.At, State: row.State, Target: row.Target, Ref: x.labels[row.ID].Ref})
	}
	x.mu.Unlock()
	for i := range out {
		if b, err := os.ReadFile(filepath.Join(x.Dir, out[i].ID+".txt")); err == nil {
			out[i].Text = strings.TrimSpace(string(b))
		}
	}
	return out, nil
}
