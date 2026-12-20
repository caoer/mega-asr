// Package textdiff lays two texts side by side word by word: a Chinese
// character is a word, and so is a run of letters and digits.
package textdiff

import (
	"strings"
	"unicode"
)

// Token kinds: a Chinese character, a run of letters and digits, a run of
// spaces, any other character.
const (
	Han = iota
	Word
	Space
	Other
)

// Token is one piece of a text.
type Token struct {
	Text string
	Kind int
}

// Tokenize cuts s into tokens; joined, they are s.
func Tokenize(s string) []Token {
	var out []Token
	rs := []rune(s)
	for i := 0; i < len(rs); {
		j := i + 1
		kind := Other
		switch c := rs[i]; {
		case unicode.Is(unicode.Han, c):
			kind = Han
		case unicode.IsSpace(c):
			kind = Space
			for j < len(rs) && unicode.IsSpace(rs[j]) {
				j++
			}
		case wordRune(c):
			kind = Word
			// an apostrophe between letters stays in the word: Sam's
			for j < len(rs) && (wordRune(rs[j]) || (rs[j] == '\'' || rs[j] == '’') && j+1 < len(rs) && wordRune(rs[j+1])) {
				j++
			}
		}
		out = append(out, Token{string(rs[i:j]), kind})
		i = j
	}
	return out
}

func wordRune(c rune) bool {
	return !unicode.Is(unicode.Han, c) && (unicode.IsLetter(c) || unicode.IsDigit(c))
}

// Words is how many of ts are words: Chinese characters and runs of letters
// and digits.
func Words(ts []Token) int {
	n := 0
	for _, t := range ts {
		if t.Kind == Han || t.Kind == Word {
			n++
		}
	}
	return n
}

// Join is the text ts were cut from.
func Join(ts []Token) string {
	var b strings.Builder
	for _, t := range ts {
		b.WriteString(t.Text)
	}
	return b.String()
}

// Seg is a stretch of two token lists: the same in both, or a[A0:A1] put as
// b[B0:B1].
type Seg struct {
	A0, A1, B0, B1 int
	Same           bool
}

// maxCells bounds the alignment's table: texts past it (some thousand words
// on each side) are not aligned.
const maxCells = 4 << 20

// Align is a and b side by side, by their longest common run of tokens; two
// changes with only spaces between them are one. ok is false for texts too
// long to align.
func Align(a, b []Token) (segs []Seg, ok bool) {
	n, m := len(a), len(b)
	if (n+1)*(m+1) > maxCells {
		return nil, false
	}
	// lcs[i*(m+1)+j] is the longest common run of a[i:] and b[j:]
	lcs := make([]int32, (n+1)*(m+1))
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			switch {
			case a[i].Text == b[j].Text:
				lcs[i*(m+1)+j] = lcs[(i+1)*(m+1)+j+1] + 1
			default:
				lcs[i*(m+1)+j] = max(lcs[(i+1)*(m+1)+j], lcs[i*(m+1)+j+1])
			}
		}
	}
	put := func(a0, a1, b0, b1 int, same bool) {
		if k := len(segs) - 1; k >= 0 && segs[k].Same == same {
			segs[k].A1, segs[k].B1 = a1, b1
			return
		}
		segs = append(segs, Seg{a0, a1, b0, b1, same})
	}
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && a[i].Text == b[j].Text:
			put(i, i+1, j, j+1, true)
			i, j = i+1, j+1
		case j == m || i < n && lcs[(i+1)*(m+1)+j] >= lcs[i*(m+1)+j+1]:
			put(i, i+1, j, j, false)
			i++
		default:
			put(i, i, j, j+1, false)
			j++
		}
	}
	// "Mac Boys" put as "Mega Voice" is one change, not two beside a space
	var out []Seg
	for k := 0; k < len(segs); k++ {
		s := segs[k]
		if l := len(out) - 1; s.Same && l >= 0 && !out[l].Same && k+1 < len(segs) && spaces(a[s.A0:s.A1]) {
			out[l].A1, out[l].B1 = segs[k+1].A1, segs[k+1].B1
			k++
			continue
		}
		out = append(out, s)
	}
	return out, true
}

func spaces(ts []Token) bool {
	for _, t := range ts {
		if t.Kind != Space {
			return false
		}
	}
	return len(ts) > 0
}
