// Package learn turns the user's corrections into vocabulary. A label's
// corrected text beside the text the take delivered says which words were
// misheard. A word put right — not text added, and not a sentence said
// another way — becomes a rule megavoice reads at every take:
//
//   - a recheck (rechecks.d/learned.tsv): a clip whose decode holds the
//     heard form is decoded again with the meant form as a hot word, so the
//     model decides by the sound;
//   - a correction (corrections.d/learned.tsv), once the same word was put
//     right in two takes: the heard form is replaced wherever it is
//     recognised.
//
// Both files are derived: each run writes them whole from the label file,
// so a correction changed or cleared takes its rule with it.
package learn

import (
	"cmp"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/caoer/mega-asr/internal/names"
	"github.com/caoer/mega-asr/internal/textdiff"
)

// File is the name of the learned table in corrections.d and rechecks.d.
const File = "learned.tsv"

// CorpusTakes is how many of the newest takes say what an everyday word is.
const CorpusTakes = 3000

// The bounds of a word put right: longer than these on either side is text
// rewritten.
const (
	maxWords = 6
	maxRunes = 24
)

// Label is a take's correction: the text it delivered and the text the user
// says is right.
type Label struct{ ID, Delivered, Ref string }

// Pair is a mishearing learned from the corrections.
type Pair struct {
	From  string   `json:"from"`  // as recognised, in lower case
	To    string   `json:"to"`    // as corrected
	Fixed bool     `json:"fixed"` // a correction; false: a recheck
	Takes []string `json:"-"`     // the takes it was put right in, in order
}

// Pairs is what the labels teach. corpus is the delivered text of the
// user's recent takes: a heard form in more than one in fifty of them (and
// more than five) is an everyday word, which no rule may hang on.
func Pairs(labels []Label, corpus []string) []Pair {
	labels = slices.Clone(labels)
	slices.SortFunc(labels, func(a, b Label) int { return cmp.Compare(a.ID, b.ID) })
	type key struct{ from, to string }
	takes := map[key][]string{}
	add := func(from, to, id string) {
		k := key{strings.ToLower(from), to}
		if !slices.Contains(takes[k], id) {
			takes[k] = append(takes[k], id)
		}
	}
	type single struct{ id, left, right string }
	singles := map[key][]single{}
	for _, l := range labels {
		for _, f := range fixes(l.Delivered, l.Ref) {
			if f.single {
				k := key{f.from, f.to}
				singles[k] = append(singles[k], single{l.ID, f.left, f.right})
				continue
			}
			add(f.from, f.to, l.ID)
		}
	}
	// one character put right says nothing of where its word ends: the
	// neighbours every instance shares do
	for k, ins := range singles {
		if len(ins) < 2 {
			continue
		}
		left, right := ins[0].left, ins[0].right
		for _, in := range ins[1:] {
			if in.left != left {
				left = ""
			}
			if in.right != right {
				right = ""
			}
		}
		if left == "" && right == "" {
			continue
		}
		for _, in := range ins {
			add(left+k.from+right, left+k.to+right, in.id)
		}
	}

	limit := max(5, len(corpus)/50)
	low := make([]string, len(corpus))
	for i, t := range corpus {
		low[i] = strings.ToLower(t)
	}
	everyday := func(from string) bool {
		n := 0
		for _, t := range low {
			if strings.Contains(t, from) {
				if n++; n > limit {
					return true
				}
			}
		}
		return false
	}
	// a heard form the user left standing in a corrected text is a word of
	// theirs: it is rechecked, never replaced outright
	kept := func(from string) bool {
		for _, l := range labels {
			if strings.Contains(strings.ToLower(l.Ref), from) {
				return true
			}
		}
		return false
	}

	byFrom := map[string][]Pair{}
	for k, ids := range takes {
		if !mishearing(k.from, k.to) || everyday(k.from) {
			continue
		}
		byFrom[k.from] = append(byFrom[k.from], Pair{From: k.from, To: k.to, Takes: ids})
	}
	var out []Pair
	for from, ps := range byFrom {
		slices.SortFunc(ps, func(a, b Pair) int {
			return cmp.Or(cmp.Compare(len(b.Takes), len(a.Takes)), cmp.Compare(a.To, b.To))
		})
		// a correction needs the same fix in two takes, and one meaning
		if len(ps[0].Takes) >= 2 && (len(ps) == 1 || len(ps[1].Takes) < len(ps[0].Takes)) && !kept(from) {
			ps[0].Fixed = true
			ps = ps[:1]
		}
		out = append(out, ps...)
	}
	slices.SortFunc(out, func(a, b Pair) int { return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To)) })
	return out
}

// ByTake is the pairs each take's correction taught.
func ByTake(pairs []Pair) map[string][]Pair {
	out := map[string][]Pair{}
	for _, p := range pairs {
		for _, id := range p.Takes {
			out[id] = append(out[id], p)
		}
	}
	return out
}

// mishearing reports whether from is to misheard, as far as their forms
// say: a rule can be made of both, and where both are Chinese they sound
// alike. A digit on either side is a number said another way.
func mishearing(from, to string) bool {
	for _, s := range []string{from, to} {
		if strings.ContainsAny(s, "\t\n\r,") || strings.ContainsFunc(s, unicode.IsDigit) {
			return false
		}
	}
	fh, th := hanOnly(from), hanOnly(to)
	switch {
	case fh && th:
		return alike([]rune(from), []rune(to))
	case hasHan(to) && !hasHan(from):
		return utf8.RuneCountInString(to) >= 2 // one character is no hot word
	case !hasHan(from):
		return letters(from) >= 4 // a recheck fires on its trigger inside a word too: "com" is in "company"
	}
	return true
}

// alike reports whether two runs of Chinese characters sound alike: the
// same length, every character a reading in common with its opposite, but
// for one that shares only its initial or only its final; or, of different
// lengths, as the names scan hears them.
func alike(a, b []rune) bool {
	if len(a) != len(b) {
		return names.SoundsLike(string(a), string(b))
	}
	if len(a) < 2 {
		return false
	}
	near := 0
	for i := range a {
		switch sound(a[i], b[i]) {
		case 0:
			return false
		case 1:
			near++
		}
	}
	return near <= 1
}

// sound is how alike two characters sound: 2 with a reading in common, 1
// with readings that share an initial or a final, else 0.
func sound(a, b rune) int {
	if a == b {
		return 2
	}
	best := 0
	for _, x := range names.Readings(a) {
		for _, y := range names.Readings(b) {
			switch {
			case x == y:
				return 2
			case x[0] == y[0] || x[1] == y[1]:
				best = 1
			}
		}
	}
	return best
}

// fix is one stretch of a delivered text put right. single is one Chinese
// character for one, with the Chinese characters beside it.
type fix struct {
	from, to    string
	single      bool
	left, right string
}

// fixes is the words put right between a delivered text and its
// correction. Where the stretches too long to be a word put right make up
// half of the text, the sentence was said another way, and teaches nothing.
func fixes(delivered, ref string) []fix {
	a, b := textdiff.Tokenize(delivered), textdiff.Tokenize(ref)
	segs, ok := textdiff.Align(a, b)
	if !ok {
		return nil
	}
	long := 0
	for _, s := range segs {
		if nf, nt := textdiff.Words(a[s.A0:s.A1]), textdiff.Words(b[s.B0:s.B1]); !s.Same && max(nf, nt) > maxWords {
			long += max(nf, nt)
		}
	}
	if long*2 >= max(textdiff.Words(a), textdiff.Words(b)) && long > 0 {
		return nil
	}
	var out []fix
	for _, s := range segs {
		if s.Same {
			continue
		}
		a0, a1 := trim(a, s.A0, s.A1)
		b0, b1 := trim(b, s.B0, s.B1)
		from, to := a[a0:a1], b[b0:b1]
		nf, nt := textdiff.Words(from), textdiff.Words(to)
		if nf == 0 || nt == 0 || nf > maxWords || nt > maxWords {
			continue
		}
		f := fix{from: textdiff.Join(from), to: textdiff.Join(to)}
		if utf8.RuneCountInString(f.from) > maxRunes || utf8.RuneCountInString(f.to) > maxRunes || fold(f.from) == fold(f.to) {
			continue
		}
		if len(from) == 1 && len(to) == 1 && from[0].Kind == textdiff.Han && to[0].Kind == textdiff.Han {
			f.single = true
			if a0 > 0 && a[a0-1].Kind == textdiff.Han {
				f.left = a[a0-1].Text
			}
			if a1 < len(a) && a[a1].Kind == textdiff.Han {
				f.right = a[a1].Text
			}
		}
		out = append(out, f)
	}
	return out
}

func fold(s string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsSpace(c) {
			return -1
		}
		return unicode.ToLower(c)
	}, s)
}

// trim is ts[i:j] without the spaces and punctuation at its ends.
func trim(ts []textdiff.Token, i, j int) (int, int) {
	for i < j && ts[i].Kind >= textdiff.Space {
		i++
	}
	for j > i && ts[j-1].Kind >= textdiff.Space {
		j--
	}
	return i, j
}

func hasHan(s string) bool {
	return strings.ContainsFunc(s, func(c rune) bool { return unicode.Is(unicode.Han, c) })
}

func hanOnly(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(c rune) bool { return !unicode.Is(unicode.Han, c) })
}

func letters(s string) int {
	n := 0
	for _, c := range s {
		if unicode.IsLetter(c) {
			n++
		}
	}
	return n
}

var takeText = regexp.MustCompile(`^\d{8}-\d{6}(-\d+)?\.txt$`)

// Corpus is the delivered text of the newest n takes in dir, the take
// store, by name.
func Corpus(dir string, n int) []string {
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, e := range es {
		if takeText.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	if len(names) > n {
		names = names[len(names)-n:]
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			out = append(out, string(b))
		}
	}
	return out
}

// Write writes the learned tables under dir, megavoice's config directory:
// corrections.d/learned.tsv and rechecks.d/learned.tsv, each whole and in
// one rename.
func Write(dir string, pairs []Pair) error {
	var fixed, checks strings.Builder
	fixed.WriteString("# Learned from your corrections: a word you put right in two takes.\n# megavoice rewrites this file; your own rules go in corrections.tsv.\n")
	checks.WriteString("# Learned from your corrections: a clip holding the first word is heard again with the second.\n# megavoice rewrites this file; your own rules go in rechecks.tsv.\n")
	for i := 0; i < len(pairs); i++ {
		p := pairs[i]
		if p.Fixed {
			fixed.WriteString(p.From + "\t" + p.To + "\n")
			continue
		}
		terms := []string{p.To}
		for i+1 < len(pairs) && pairs[i+1].From == p.From && !pairs[i+1].Fixed {
			i++
			terms = append(terms, pairs[i].To)
		}
		checks.WriteString(p.From + "\t" + strings.Join(terms, ", ") + "\n")
	}
	for sub, text := range map[string]string{"corrections.d": fixed.String(), "rechecks.d": checks.String()} {
		if err := replace(filepath.Join(dir, sub, File), text); err != nil {
			return err
		}
	}
	return nil
}

// replace puts text at path in one rename; a file that holds it already is
// left alone.
func replace(path, text string) error {
	if b, err := os.ReadFile(path); err == nil && string(b) == text {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".learned-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(text); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
