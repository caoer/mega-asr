package wechat

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Entry is one line of a chat's record: a message or a call seen on
// screen, with the time it was first seen.
type Entry struct {
	At       time.Time `json:"at"`
	Chat     string    `json:"chat"`
	Group    bool      `json:"group,omitempty"`
	Side     Side      `json:"side"`
	Kind     Kind      `json:"kind"`
	Sender   string    `json:"sender,omitempty"` // a group member's name, when read above the bubble
	Text     string    `json:"text,omitempty"`
	Duration string    `json:"duration,omitempty"`
	// Up fingerprints the line of the same side above this one on screen
	// when it was kept (FNV-64a of its key); "" when that was off screen.
	// A restart reads the record's adjacency back from it.
	Up string `json:"up,omitempty"`
}

// Recorder keeps each chat's record as an append-only JSONL file in Dir,
// one file a chat: a title read with other spacing is the same chat and
// goes on in the file it has. With KeepPartner the partner's lines are kept beside the
// user's own, as their context; without it they are dropped before anything
// is written.
//
// Whether a line on screen is already kept is read from the lines of its
// side around it, since a text may repeat (「好的」 twice):
//   - kept, when the record has it right after the line above it on
//     screen;
//   - new, when its text is nowhere in the record;
//   - for the topmost line of a side on screen (the line above is off
//     screen): kept when its text is anywhere in the record;
//   - otherwise its text is kept but not after this line: a repeat when the
//     line below it on screen is new or there is none below, else the same
//     line seen before from another scroll position.
//
// So a scroll adds nothing twice, and a line scrolled into view from
// further up is added with the time it was first seen. The limits: the
// topmost line of a side on screen repeating an earlier text word for word
// is taken as kept; a line once kept as the only line of its side on
// screen, then seen with the line above it and none below, is kept again.
type Recorder struct {
	Dir         string
	KeepPartner bool

	mu    sync.Mutex
	chats map[string]*chat
}

type chat struct {
	path  string
	texts map[string]bool    // fingerprints of the lines seen
	pairs map[[2]string]bool // (the line above, the line): fingerprints of lines seen with the line above them
	tail  []Entry            // the record's last lines, at most tailMax
}

// tailMax is how many of a record's last lines Tail can give.
const tailMax = 200

func (c *chat) keep(es ...Entry) {
	c.tail = append(c.tail, es...)
	if n := len(c.tail) - tailMax; n > 0 {
		c.tail = append(c.tail[:0], c.tail[n:]...)
	}
}

// Tail is the last n lines (at most tailMax) of the record of the chat
// titled t, oldest first.
func (r *Recorder) Tail(t *Title, n int) ([]Entry, error) {
	if t == nil || t.Name == "" {
		return nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.open(t)
	if err != nil {
		return nil, err
	}
	return append([]Entry(nil), c.tail[max(0, len(c.tail)-max(n, 0)):]...), nil
}

// Observe records the new lines of a screen; it returns how many it
// added. A screen with no title (the partner's name not readable) adds
// nothing; nor does a bubble cut at the message area's edge.
func (r *Recorder) Observe(s *Screen, now time.Time) (int, error) {
	if s == nil || s.Title == nil || s.Title.Name == "" {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c, err := r.open(s.Title)
	if err != nil {
		return 0, err
	}
	// the side's whole lines on screen, top to bottom, each with the key
	// of the line above it ("" off screen or cut)
	type item struct {
		b     Bubble
		k, up string
		below int // the next line of its side on screen; -1 none
	}
	var items []item
	last := map[Side]int{}
	for _, b := range s.Bubbles {
		if b.Side == Partner && !r.KeepPartner {
			continue
		}
		if b.Cut {
			delete(last, b.Side)
			continue
		}
		it := item{b: b, k: fingerprint(b), below: -1}
		if i, ok := last[b.Side]; ok {
			it.up = items[i].k
			items[i].below = len(items)
		}
		last[b.Side] = len(items)
		items = append(items, it)
	}
	isNew := make([]bool, len(items))
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		switch {
		case it.up == "":
			isNew[i] = !c.texts[it.k]
		case c.pairs[[2]string{it.up, it.k}]:
		case !c.texts[it.k]:
			isNew[i] = true
		default:
			isNew[i] = it.below < 0 || isNew[it.below]
		}
	}
	var add []Entry
	for i, it := range items {
		if it.up != "" {
			c.pairs[[2]string{it.up, it.k}] = true
		}
		c.texts[it.k] = true
		if !isNew[i] {
			continue
		}
		e := Entry{At: now.UTC(), Chat: s.Title.Name, Group: s.Title.Group, Side: it.b.Side, Kind: it.b.Kind, Sender: it.b.Sender, Up: it.up}
		if it.b.Kind == Call {
			e.Duration = it.b.Duration
		} else {
			e.Text = it.b.Text
		}
		add = append(add, e)
	}
	if len(add) == 0 {
		return 0, nil
	}
	if err := appendLines(c.path, add); err != nil {
		return 0, err
	}
	c.keep(add...)
	return len(add), nil
}

// fingerprint is a bubble's side and key, FNV-64a in hex.
func fingerprint(b Bubble) string {
	h := fnv.New64a()
	h.Write([]byte(string(b.Side) + "\x00" + key(b)))
	return fmt.Sprintf("%016x", h.Sum64())
}

// key is what makes two readings of a bubble the same line: its text
// without white space, full-width ASCII as half-width; a call's length.
func key(b Bubble) string {
	if b.Kind == Call {
		return "call " + b.Duration
	}
	var s strings.Builder
	for _, c := range b.Text {
		switch {
		case unicode.IsSpace(c):
		case c >= 0xFF01 && c <= 0xFF5E:
			s.WriteRune(c - 0xFEE0)
		default:
			s.WriteRune(c)
		}
	}
	return s.String()
}

// open is the chat's record, read from its file the first time.
func (r *Recorder) open(t *Title) (*chat, error) {
	name := FileName(t)
	key := chatKey(name)
	if c, ok := r.chats[key]; ok {
		return c, nil
	}
	// the record a reading of this title has already, of several the
	// largest
	if es, err := os.ReadDir(r.Dir); err == nil {
		size := int64(-1)
		for _, e := range es {
			if chatKey(e.Name()) != key {
				continue
			}
			if info, err := e.Info(); err == nil && info.Size() > size {
				name, size = e.Name(), info.Size()
			}
		}
	}
	c := &chat{path: filepath.Join(r.Dir, name), texts: map[string]bool{}, pairs: map[[2]string]bool{}}
	f, err := os.Open(c.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			var e Entry
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				continue // a line cut short by a crash
			}
			k := fingerprint(Bubble{Side: e.Side, Kind: e.Kind, Text: e.Text, Duration: e.Duration})
			c.keep(e)
			c.texts[k] = true
			if e.Up != "" {
				c.pairs[[2]string{e.Up, k}] = true
			}
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	if r.chats == nil {
		r.chats = map[string]*chat{}
	}
	r.chats[key] = c
	return c, nil
}

// chatKey is what makes two readings of a title one chat: its record's
// file name without white space. A recogniser reads 「芹菜 Lee」 with the
// space on one frame and without it on the next.
func chatKey(file string) string { return strings.Join(strings.Fields(file), "") }

func appendLines(path string, es []Entry) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	var b []byte
	for _, e := range es {
		line, err := json.Marshal(e)
		if err != nil {
			f.Close()
			return err
		}
		b = append(append(b, line...), '\n')
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// FileName is a chat's record file: the name as WeChat shows it, a
// group's with （群） after it, made safe for a file name.
func FileName(t *Title) string {
	n := strings.Map(func(r rune) rune {
		switch {
		case r == '/' || r == ':' || r == '\\' || unicode.IsControl(r):
			return '_'
		}
		return r
	}, strings.TrimSpace(t.Name))
	if r := []rune(n); len(r) > 80 {
		n = string(r[:80])
	}
	if strings.HasPrefix(n, ".") {
		n = "_" + n[1:]
	}
	if t.Group {
		n += "（群）"
	}
	return n + ".jsonl"
}
