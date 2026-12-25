package asr

import (
	"bufio"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/caoer/mega-asr/internal/textdiff"
)

// A Recheck is a hot word given only to the clips that need it. A term the
// model mishears (it writes "password" for a spoken "passkey") is fixed by
// listing it, but a standing hot word shifts the decode of every clip; a
// Recheck lists it only when the clip's first decode holds the Trigger, and
// takes from the decode with it what that decode put where the Trigger
// stood: the rest of the clip keeps its first decode.
type Recheck struct {
	Trigger string   // matched in the first decode's text, any case
	Terms   []string // added to the clip's hot words for the second decode
}

// ReadRechecks reads `trigger<TAB>term[, term]...` lines from each path in
// turn; blank lines and # comments are skipped, a line without a tab, a
// trigger or a term is dropped with a log line. A missing file adds nothing.
func ReadRechecks(paths ...string) []Recheck {
	var rs []Recheck
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Printf("asr: rechecks: %v", err)
			}
			continue
		}
		sc := bufio.NewScanner(f)
		for n := 1; sc.Scan(); n++ {
			line := strings.TrimSpace(sc.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			trigger, terms, _ := strings.Cut(line, "\t")
			r := Recheck{Trigger: strings.TrimSpace(trigger)}
			for _, t := range strings.Split(terms, ",") {
				if t = strings.TrimSpace(t); t != "" {
					r.Terms = append(r.Terms, t)
				}
			}
			if r.Trigger == "" || len(r.Terms) == 0 {
				log.Printf("asr: rechecks: %s:%d dropped: want trigger<TAB>term[, term]", filepath.Base(path), n)
				continue
			}
			rs = append(rs, r)
		}
		f.Close()
	}
	return rs
}

// Rechecking decodes each clip with Transcriber and, when the text holds a
// Recheck's trigger, decodes it again with that Recheck's terms added to the
// hot words, and takes what the second decode put at the triggers (adopt).
// A clip without a trigger gets the first decode unchanged; a failed second
// decode keeps the first, and so does one whose hot-word pass did not end
// at EOG (ErrRecheckCut).
type Rechecking struct {
	Transcriber
	Rechecks func() []Recheck // read per clip; nil means none
}

func (r Rechecking) Transcribe(ctx context.Context, wav string, whole bool) (string, error) {
	text, err := r.Transcriber.Transcribe(ctx, wav, whole)
	if err != nil || r.Rechecks == nil {
		return text, err
	}
	var add, triggers []string
	low := strings.ToLower(text)
	for _, rc := range r.Rechecks() {
		if strings.Contains(low, strings.ToLower(rc.Trigger)) {
			add = append(add, rc.Terms...)
			triggers = append(triggers, rc.Trigger)
		}
	}
	if len(add) == 0 {
		return text, nil
	}
	again, err := r.Transcriber.Transcribe(context.WithValue(ctx, extraKey{}, add), wav, whole)
	if err != nil {
		log.Printf("asr: recheck of %s: %v; the first decode stands", filepath.Base(wav), err)
		return text, nil
	}
	return adopt(text, again, triggers), nil
}

// adopt is the first decode with what the recheck's decode put where a
// trigger stood. A hot word moves more of a clip than the word it is for —
// a comma, a numeral, a word dropped far from it — and none of that is
// evidence; a change is taken only where it touches a trigger. Texts too
// long to lay side by side keep the first decode.
func adopt(first, again string, triggers []string) string {
	a, b := textdiff.Tokenize(first), textdiff.Tokenize(again)
	segs, ok := textdiff.Align(a, b)
	if !ok {
		return first
	}
	// at[i] is where a[i] starts in first, in bytes; at[len(a)] its end
	at := make([]int, len(a)+1)
	for i, t := range a {
		at[i+1] = at[i] + len(t.Text)
	}
	low := strings.ToLower(first)
	if len(low) != len(first) { // a letter whose lower case is another length: match as written
		low = first
	}
	var spans [][2]int
	for _, t := range triggers {
		t = strings.ToLower(t)
		for from := 0; t != ""; {
			i := strings.Index(low[from:], t)
			if i < 0 {
				break
			}
			spans = append(spans, [2]int{from + i, from + i + len(t)})
			from += i + len(t)
		}
	}
	touches := func(s textdiff.Seg) bool {
		lo, hi := at[s.A0], at[s.A1]
		for _, sp := range spans {
			if lo < sp[1] && hi > sp[0] || lo == hi && lo > sp[0] && lo < sp[1] {
				return true
			}
		}
		return false
	}
	var out strings.Builder
	for _, s := range segs {
		if s.Same || !touches(s) {
			out.WriteString(textdiff.Join(a[s.A0:s.A1]))
			continue
		}
		out.WriteString(textdiff.Join(b[s.B0:s.B1]))
	}
	return out.String()
}

// TranscribeFunc is a function as a Transcriber.
type TranscribeFunc func(ctx context.Context, wav string, whole bool) (string, error)

func (f TranscribeFunc) Transcribe(ctx context.Context, wav string, whole bool) (string, error) {
	return f(ctx, wav, whole)
}

type extraKey struct{}

// ErrRecheckCut is a recheck decode the CLI answered with its plain pass
// because the hot-word pass did not end at EOG: the loop guard or the token
// cap cut it (cutMark on stderr). The recheck is not kept; the first decode
// stands.
var ErrRecheckCut = errors.New("asr: recheck: the hot-word pass did not end at EOG")

// ErrCut is a plain-pass decode cut short at the CLI's loop guard (loopMark on
// stderr). Transcribe returns the cleaned text before the loop alongside ErrCut
// so the session keeps those words while counting the window as a failed chunk.
var ErrCut = errors.New("asr: decode cut at loop guard")

// cutMark is the CLI's stderr line for a hot-word pass dropped at the loop
// guard or the cap (runtime/funasr-cli-serve.patch). loopMark is emitted when
// any pass hits the loop guard; hwLoopDrop follows loopMark when a discarded
// hot-word pass was the one that looped.
const (
	cutMark    = "[hotwords] pass ended at"
	loopMark   = "[loop] "
	hwLoopDrop = "[hotwords] pass ended at the loop guard"
)

// recheck reports a decode a Recheck asked for.
func recheck(ctx context.Context) bool {
	extra, _ := ctx.Value(extraKey{}).([]string)
	return len(extra) > 0
}

// withExtra is the clip's hot words: list, then the terms a Recheck added
// through ctx that list lacks, at the end; list gives way at its tail so the
// added terms fit MaxHotwords.
func withExtra(ctx context.Context, list []string) []string {
	extra, _ := ctx.Value(extraKey{}).([]string)
	var add []string
	for _, t := range extra {
		if !slices.Contains(list, t) && !slices.Contains(add, t) {
			add = append(add, t)
		}
	}
	if len(add) == 0 {
		return list
	}
	if keep := MaxHotwords - len(add); len(list) > keep {
		list = list[:max(keep, 0)]
	}
	return append(append([]string{}, list...), add...)
}
