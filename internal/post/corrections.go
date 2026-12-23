package post

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// zhPrefix before a mishearing limits the rule to Chinese context.
const zhPrefix = "zh:"

// Rule replaces a known mishearing with the intended text.
//
// A mishearing with no upper-case letter matches in any case; one with an
// upper-case letter matches only as written. A Latin letter or digit at
// either end of the mishearing matches only at a word boundary, and Chinese
// text beside it counts as one. A Zh rule fires only where the nearest
// non-space character on one side is a Chinese character or unambiguous
// CJK/full-width punctuation, which suits a mishearing that is also an
// ordinary English word.
type Rule struct {
	From, To string
	Zh       bool
	re       *regexp.Regexp
}

// Corrections is a correction table. Longer patterns apply first, so a short
// rule cannot break a longer one; of two the same length, the exact-case one
// applies first.
type Corrections []Rule

// ParseCorrections reads "mishearing<TAB>intended" lines; blank lines and
// lines starting with # are skipped. "zh:" before the mishearing makes a Zh
// rule.
func ParseCorrections(r io.Reader) (Corrections, error) {
	c, err := parse(r)
	c.order()
	return c, err
}

// parse reads the lines of a table as rules, in the table's order.
func parse(r io.Reader) (Corrections, error) {
	var c Corrections
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimRight(sc.Text(), "\r")
		if n == 1 {
			line = strings.TrimPrefix(line, "\ufeff") // a byte-order mark is not part of the first mishearing
		}
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		from, to, ok := strings.Cut(line, "\t")
		zh := strings.HasPrefix(from, zhPrefix)
		from = strings.TrimPrefix(from, zhPrefix)
		if !ok || from == "" {
			return nil, fmt.Errorf("line %d: want mishearing<TAB>intended", n) // not the line: a log holds no vocabulary
		}
		c = append(c, Rule{From: from, To: to, Zh: zh, re: compile(from)})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return c, nil
}

// order puts longer patterns first and, of two the same length, the
// exact-case one first.
func (c Corrections) order() {
	sort.SliceStable(c, func(i, j int) bool {
		if len(c[i].From) != len(c[j].From) {
			return len(c[i].From) > len(c[j].From)
		}
		return !folds(c[i].From) && folds(c[j].From)
	})
}

func folds(s string) bool { return !strings.ContainsFunc(s, unicode.IsUpper) }

func isWord(r rune) bool {
	return r < utf8.RuneSelf && (r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r))
}

func compile(from string) *regexp.Regexp {
	p := regexp.QuoteMeta(from)
	if first, _ := utf8.DecodeRuneInString(from); isWord(first) {
		p = `\b` + p
	}
	if last, _ := utf8.DecodeLastRuneInString(from); isWord(last) {
		p += `\b`
	}
	if folds(from) {
		p = "(?i)" + p
	}
	return regexp.MustCompile(p)
}

// Apply rewrites every occurrence of every rule.
func (c Corrections) Apply(s string) string {
	for _, r := range c {
		s = r.apply(s)
	}
	return s
}

func (r Rule) apply(s string) string {
	if !r.Zh {
		return r.re.ReplaceAllLiteralString(s, r.To)
	}
	var b strings.Builder
	last := 0
	for _, m := range r.re.FindAllStringIndex(s, -1) {
		if !hanBeside(s, m[0], m[1]) {
			continue
		}
		b.WriteString(s[last:m[0]])
		b.WriteString(r.To)
		last = m[1]
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// hanBeside reports whether the nearest non-space character before i or
// after j is a Chinese character or unambiguous CJK/full-width punctuation.
func hanBeside(s string, i, j int) bool {
	before := strings.TrimRightFunc(s[:i], unicode.IsSpace)
	after := strings.TrimLeftFunc(s[j:], unicode.IsSpace)
	r1, _ := utf8.DecodeLastRuneInString(before)
	r2, _ := utf8.DecodeRuneInString(after)
	return isZhContext(r1) || isZhContext(r2)
}

func isZhContext(r rune) bool {
	if unicode.Is(unicode.Han, r) {
		return true
	}
	switch r {
	case '、', '。', '〈', '〉', '《', '》', '「', '」', '『', '』', '【', '】',
		'！', '（', '）', '，', '：', '；', '？':
		return true
	}
	return false
}

// CorrectionsFile is CorrectionsFiles over the one path.
func CorrectionsFile(path string) Stage {
	return CorrectionsFiles(func() []string { return []string{path} })
}

// CorrectionsFiles is a Stage that reads the tables paths names on every
// call and applies them as one table, so an edit, a new file or a removed
// one takes effect at the next utterance.
func CorrectionsFiles(paths func() []string) Stage {
	return func(s string) string {
		all := Corrections(ReadRules(paths()...))
		all.order()
		return all.Apply(s)
	}
}

// ReadRules reads the tables at paths as one list of rules, in the order
// the files give them. A missing file adds nothing, nor does a path that is
// not a regular file; a malformed one is logged, by its path and the line,
// and skipped, and the others still count.
func ReadRules(paths ...string) []Rule {
	var all []Rule
	for _, path := range paths {
		if !Regular(path) {
			continue
		}
		f, err := os.Open(path)
		var c Corrections
		if err == nil {
			c, err = parse(f)
			f.Close()
		}
		if err != nil {
			log.Printf("post: corrections %s: %v", path, err)
			continue
		}
		all = append(all, c...)
	}
	return all
}

// Regular reports whether path is a file to read as a list: there, and a
// regular file. A pipe or a device under a .d directory would never finish
// reading, and a take would wait on it.
func Regular(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}
