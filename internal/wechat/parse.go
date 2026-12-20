// Package wechat reads a Mac WeChat 4.x chat window from its picture: who
// the chat is with (the 1:1 remark or nickname, or the group's name), and
// for each message on screen whether it is the user's (green, right) or the
// partner's, with the sender's name in a group. A call record is told
// apart from a message. Of another chat app's window it reads one thing,
// whom the chat is with (pane.go, the apps in apps.go). Front follows the
// chat in front from one look at a window to the next. It is pure Go and
// runs on any OS; the Mac capture and text recognition live in
// internal/mac.
//
// Sizes are written in points and multiplied by the window's scale (2 on a
// Retina display): WeChat draws its elements at a fixed point size,
// whatever the window's size.
package wechat

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Box is a line of text's pixel box in the window's picture, origin top
// left.
type Box struct{ Left, Top, Right, Bottom int }

func (b Box) height() int  { return b.Bottom - b.Top }
func (b Box) centerX() int { return (b.Left + b.Right) / 2 }
func (b Box) centerY() int { return (b.Top + b.Bottom) / 2 }

func (b Box) holds(l Line) bool {
	x, y := l.Box.centerX(), l.Box.centerY()
	return x >= b.Left && x <= b.Right && y >= b.Top && y <= b.Bottom
}

// Line is one line of recognised text and its box.
type Line struct {
	Text string `json:"text"`
	Box  Box    `json:"box"`
}

// Frame is the window's pixels, read a few points at a time, as 0xRRGGBB.
type Frame interface {
	Width() int
	Height() int
	RGB(x, y int) uint32
}

// at reads f at (x, y) clamped into the picture.
func at(f Frame, x, y int) uint32 {
	return f.RGB(min(max(x, 0), f.Width()-1), min(max(y, 0), f.Height()-1))
}

// Side is whose a message is.
type Side string

const (
	Me      Side = "me"
	Partner Side = "partner"
)

// Kind is what a bubble is: a message, or a call record.
type Kind string

const (
	Text Kind = "text"
	Call Kind = "call"
)

// Bubble is one message on screen. A call has its Duration (m:ss or
// h:mm:ss) and the bubble's text as read. Cut is set when the bubble runs
// past the top or bottom of the message area, so its text may be part of
// the message.
type Bubble struct {
	Side     Side
	Kind     Kind
	Text     string
	Duration string
	Sender   string // a group member's name above the partner's bubble, when read
	Box      Box
	Cut      bool
}

// Shown is how the bubble reads in a printout: its text, or 「通话 m:ss」.
func (b Bubble) Shown() string {
	if b.Kind == Call {
		return "通话 " + b.Duration
	}
	return b.Text
}

// Title is the chat's title bar: the remark (the nickname when none is
// set), or a group's name and member count.
type Title struct {
	Name    string
	Group   bool
	Members int
}

// Screen is a chat page read off the window. Title is nil while the title
// bar shows no name (对方正在输入…).
type Screen struct {
	Title   *Title
	Bubbles []Bubble
}

var (
	statusText = regexp.MustCompile(`^(\d{1,2}[:：]\d{2}|\d{1,3}%?)$`)
	groupTitle = regexp.MustCompile(`^(.+?)\s*[(（]\s*(\d{1,5})\s*[)）]$`)
	trailing   = regexp.MustCompile(`\s*(\.{2,}|…+|·{2,}|⋯+|[•●]{2,})$`)
	// the title bar while the partner types, in WeChat's Chinese and
	// English: no name is on screen then
	typing = regexp.MustCompile(`^(对方正在输入|對方正在輸入|(?i:typing)$)`)
	// the time in each chat list row's top right (10:21, 昨天, 星期二,
	// 12/01): with boxes alone, they find the list's right edge
	listTime = regexp.MustCompile(`^(\d{1,2}[:：]\d{2}|昨天|前天|星期[一二三四五六日天]|周[一二三四五六日天]|\d{1,4}/\d{1,2}(/\d{1,2})?)$`)
	// a call record: the phone icon, which text recognition reads as a
	// letter or two (Q), then 通话时长 or Duration and the call's length
	callText = regexp.MustCompile(`^(?:\S{1,2}\s*)?(?:(?:Call\s*)?Duration|通话时长|通話時長)\s*[:：]?\s*(\d{1,2})[:：.](\d{2})(?:[:：.](\d{2}))?$`)
)

// scaler turns points into pixels.
type scaler float64

func (s scaler) p(points float64) int { return int(math.Round(points * float64(s))) }

// layout is where the chat pane is: its left edge, the title line, the
// message area's top and bottom, and the lines inside the pane.
type layout struct {
	paneLeft   int
	nameBox    Box
	title      Line
	bodyTop    int
	bodyBottom int
	divider    bool // bodyBottom is the input area's drawn edge
	pane       []Line
}

// 姓名从聊天面板的左边距开始。按标题像素之间的空白找右边界，
// 保留中英混排的词间距，隔开通话等按钮。坐标按窗口缩放比例换算。
const nameStartInset = 52

func chatNameBox(w, h, left int, s scaler, f Frame) Box {
	b := Box{left, s.p(6), w, min(h, s.p(48))}
	if f == nil {
		return b
	}
	top := s.p(10)
	if top >= b.Bottom {
		return Box{}
	}
	bgX := left + s.p(3)
	background := make([]uint32, b.Bottom-top)
	for i := range background {
		background[i] = f.RGB(bgX, top+i)
	}
	hasInk := func(x int) bool {
		for i, bg := range background {
			if distance(f.RGB(x, top+i), bg) > 32 {
				return true
			}
		}
		return false
	}
	first, last := -1, -1
	for x := bgX + 1; x < w; x++ {
		if (first < 0 && x > left+s.p(nameStartInset)) || (last >= 0 && x-last > s.p(36)) {
			break
		}
		if !hasInk(x) {
			continue
		}
		// 靠近右侧工具栏时，按钮前较短的留白也能分隔文字与按钮。
		if last >= 0 && x >= w-s.p(138) && x-last > s.p(10) {
			break
		}
		if first < 0 {
			first = x
		}
		last = x
	}
	if last < 0 {
		return Box{}
	}
	b.Left, b.Right = max(left, first-s.p(5)), min(w, last+s.p(5)+1)
	return b
}

func readLayout(w, h int, s scaler, lines []Line, f Frame) (layout, bool) {
	var all []Line
	for _, l := range lines {
		if t := strings.TrimSpace(l.Text); t != "" {
			all = append(all, Line{t, l.Box})
		}
	}
	// 1. the pane's left edge: the divider between the chat list and the pane
	paneLeft, ok := 0, false
	if f != nil {
		paneLeft, ok = verticalDivider(f)
	}
	if !ok {
		paneLeft, ok = listRightEdge(all, w, s)
	}
	if !ok {
		paneLeft = 0
	}
	if w-paneLeft <= s.p(200) {
		return layout{}, false
	}
	nameBox := chatNameBox(w, h, paneLeft, s, f)
	var pane, header []Line
	for _, l := range all {
		if l.Box.Left < paneLeft {
			continue
		}
		pane = append(pane, l)
		if l.Box.centerY() >= nameBox.Top && l.Box.centerY() < nameBox.Bottom &&
			l.Box.Left < nameBox.Right && l.Box.Right <= nameBox.Right+s.p(10) {
			header = append(header, l)
		}
	}
	L := layout{paneLeft: paneLeft, nameBox: nameBox}
	// 先隔开标题和工具栏，再合并姓名里的文字片段。
	for _, l := range joinRowFragments(header) {
		if l.Box.Left > paneLeft+s.p(nameStartInset) || statusText.MatchString(l.Text) || !hasLetterOrNumber(l.Text) {
			continue
		}
		// 有像素时核对姓名两端；漏读前缀或后缀时交给局部复读。
		if f != nil && (l.Box.Left > nameBox.Left+s.p(12) || l.Box.Right < nameBox.Right-s.p(12)) {
			continue
		}
		L.title = l
		break
	}
	if L.title.Text == "" {
		return L, false
	}
	L.bodyTop = L.title.Box.Bottom + s.p(10)
	L.pane = joinRowFragments(pane)
	if f != nil {
		L.bodyBottom, L.divider = horizontalDivider(f, L.paneLeft)
	}
	if !L.divider {
		L.bodyBottom = h - s.p(150)
		for _, l := range L.pane {
			if strings.HasPrefix(l.Text, "发送") && l.Box.Top > h/2 {
				L.bodyBottom = l.Box.Top - s.p(100)
				break
			}
		}
	}
	return L, true
}

// Parse reads one frame of the WeChat window: the text recognised on it,
// with the pixels when f is not nil (colour decides whose a bubble is;
// without pixels, position does). It returns nil when no chat is open (an
// empty page, a contact card).
func Parse(w, h int, scale float64, lines []Line, f Frame) *Screen {
	s := scaler(scale)
	L, ok := readLayout(w, h, s, lines, f)
	if !ok {
		return nil
	}
	title, ok := titleOf(L.title.Text)
	if !ok {
		return nil
	}
	scr := &Screen{Title: title}

	var inBody []Line
	for _, l := range L.pane {
		if l.Box.Top > L.bodyTop && l.Box.centerY() < L.bodyBottom {
			inBody = append(inBody, l)
		}
	}
	if len(inBody) == 0 {
		return scr
	}
	sort.SliceStable(inBody, func(i, j int) bool { return inBody[i].Box.Top < inBody[j].Box.Top })
	heights := make([]int, len(inBody))
	for i, l := range inBody {
		heights[i] = l.Box.height()
	}
	sort.Ints(heights)
	typical := heights[len(heights)*3/4]
	// a line cut in half under the title bar while scrolling reads as
	// garbage: dropped
	var body []Line
	for _, l := range inBody {
		if !(l.Box.Top < L.bodyTop+s.p(16) && float64(l.Box.height()) < float64(typical)*0.8) {
			body = append(body, l)
		}
	}

	g := geometry{paneLeft: L.paneLeft, width: w, s: s}
	// lines join into blocks by position first (a bubble's lines are left
	// aligned and close), then each block is judged: the short last line of
	// a long wrapped bubble of the user's sits at the left
	var blocks [][]Line
	for _, l := range body {
		if n := len(blocks); n > 0 && sameBubble(blocks[n-1][len(blocks[n-1])-1], l, g, f) {
			blocks[n-1] = append(blocks[n-1], l)
		} else {
			blocks = append(blocks, []Line{l})
		}
	}
	kinds := make([]kind, len(blocks))
	for i, b := range blocks {
		kinds[i] = classify(b, g, f)
	}
	group := scr.Title == nil || scr.Title.Group

	for i, block := range blocks {
		k := kinds[i]
		if k == kName && group && i+1 < len(blocks) && kinds[i+1] != kMe && kinds[i+1] != kOther && isName(block[0], blocks[i+1][0], g) {
			continue
		}
		var side Side
		switch k {
		case kMe:
			side = Me
		case kPartner:
			side = Partner
		case kName:
			if f != nil {
				continue
			}
			side = Partner // boxes alone: a single line at the left above no bubble is the partner's short message
		default:
			continue
		}
		b := Bubble{Side: side, Kind: Text, Text: join(block), Box: union(block)}
		if side == Partner && group && i > 0 && kinds[i-1] == kName && isName(blocks[i-1][0], block[0], g) {
			b.Sender = blocks[i-1][0].Text
		}
		if m := callText.FindStringSubmatch(b.Text); m != nil {
			b.Kind, b.Duration = Call, duration(m[1], m[2], m[3])
		}
		b.Cut = b.Box.Top < L.bodyTop+s.p(16) || L.divider && b.Box.Bottom > L.bodyBottom-s.p(12)
		scr.Bubbles = append(scr.Bubbles, b)
	}
	return scr
}

// titleOf is the chat a title line names: a group with its member count
// apart, and nil while the line says the partner is typing. ok is false
// for a line that is no title.
func titleOf(line string) (t *Title, ok bool) {
	name := strings.TrimSpace(trailing.ReplaceAllString(line, ""))
	switch {
	case name == "":
		return nil, false
	case typing.MatchString(name):
		return nil, true
	}
	if m := groupTitle.FindStringSubmatch(name); m != nil {
		if n, err := strconv.Atoi(m[2]); err == nil {
			return &Title{Name: strings.TrimSpace(m[1]), Group: true, Members: n}, true
		}
	}
	return &Title{Name: name}, true
}

// duration is a call's length as m:ss, or h:mm:ss past an hour, from the
// record's two or three fields.
func duration(a, b, c string) string {
	x, _ := strconv.Atoi(a)
	y, _ := strconv.Atoi(b)
	if c == "" {
		return strconv.Itoa(x) + ":" + b
	}
	if x == 0 {
		return strconv.Itoa(y) + ":" + c
	}
	return strconv.Itoa(x) + ":" + b + ":" + c
}

type geometry struct {
	paneLeft, width int
	s               scaler
}

func (g geometry) paneWidth() int  { return g.width - g.paneLeft }
func (g geometry) paneCenter() int { return (g.paneLeft + g.width) / 2 }

// kind is what a block of lines is: a bubble of the user's or the
// partner's; maybe a group member's name (a line outside a bubble, at the
// left); or other (a time, a system notice).
type kind int

const (
	kMe kind = iota
	kPartner
	kName
	kOther
)

func isName(name, first Line, g geometry) bool {
	gap := first.Box.Top - name.Box.Bottom
	// a member's name aligns with the bubble's edge, and the bubble's text
	// is 12 points in from it, so the name sits further left; from the
	// name's bottom to the text's top is about 17 points
	inset := first.Box.Left - name.Box.Left
	return gap >= -g.s.p(2) && gap <= g.s.p(26) && inset >= g.s.p(4) && inset <= g.s.p(22)
}

func classify(block []Line, g geometry, f Frame) kind {
	u := union(block)
	b := block[0].Box
	single := len(block) == 1
	pw := float64(g.paneWidth())
	centered := single && math.Abs(float64(b.centerX()-g.paneCenter())) < pw*0.05 &&
		float64(u.Left-g.paneLeft) > pw*0.2 && float64(g.width-u.Right) > pw*0.2
	name := single && float64(u.Left-g.paneLeft) < pw*0.3 && !centered
	if f != nil {
		bg := at(f, g.paneLeft+g.s.p(8), b.centerY())
		inside := at(f, b.Left-g.s.p(4), b.centerY())
		switch {
		case isGreen(inside):
			return kMe
		case distance(inside, bg) > 8:
			return kPartner
		case name:
			return kName
		}
		return kOther
	}
	switch {
	case centered:
		return kOther
	case g.width-u.Right < u.Left-g.paneLeft:
		return kMe
	case name:
		return kName
	}
	return kPartner
}

func sameBubble(prev, next Line, g geometry, f Frame) bool {
	gap := next.Box.Top - prev.Box.Bottom
	if float64(gap) > float64(prev.Box.height())*0.9 || abs(next.Box.Left-prev.Box.Left) > g.s.p(6) {
		return false
	}
	if f == nil {
		return true
	}
	// the gap between the two lines is still the bubble's colour
	x := prev.Box.Left - g.s.p(4)
	return distance(at(f, x, (prev.Box.Bottom+next.Box.Top)/2), at(f, x, prev.Box.centerY())) < 10
}

// joinRowFragments joins the pieces text recognition sometimes splits one
// line into (at a change between Chinese, Latin and digits, or after an
// icon read as a letter): pieces on one row close to each other. Two
// bubbles never sit side by side in WeChat; pieces far apart (the title
// and the ••• at the bar's right) stay apart.
func joinRowFragments(lines []Line) []Line {
	sorted := append([]Line(nil), lines...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Box.Left < sorted[j].Box.Left })
	var rows [][]Line
	for _, l := range sorted {
		placed := false
		for i, r := range rows {
			last := r[len(r)-1]
			h := max(last.Box.height(), l.Box.height())
			overlap := min(last.Box.Bottom, l.Box.Bottom) - max(last.Box.Top, l.Box.Top)
			if d := l.Box.Left - last.Box.Right; overlap > min(last.Box.height(), l.Box.height())/2 && d >= -h/2 && d <= h*2 {
				rows[i] = append(r, l)
				placed = true
				break
			}
		}
		if !placed {
			rows = append(rows, []Line{l})
		}
	}
	out := make([]Line, 0, len(rows))
	for _, r := range rows {
		if len(r) == 1 {
			out = append(out, r[0])
			continue
		}
		var t strings.Builder
		t.WriteString(r[0].Text)
		for i := 1; i < len(r); i++ {
			a, b := r[i-1], r[i]
			// a clear space between the pieces was a space in the text
			if b.Box.Left-a.Box.Right > max(a.Box.height(), b.Box.height())*3/10 {
				t.WriteByte(' ')
			}
			t.WriteString(b.Text)
		}
		out = append(out, Line{t.String(), union(r)})
	}
	// back in reading order, as the pane's lines came
	sort.SliceStable(out, func(i, j int) bool { return out[i].Box.Top < out[j].Box.Top })
	return out
}

// verticalDivider is the edge between the chat list and the pane: the
// rightmost column in the window's left 70% with a colour step on 90% or
// more of the sampled rows. A chat popped out into its own window has no
// list: none.
func verticalDivider(f Frame) (int, bool) {
	const n = 40
	limit := f.Width() * 7 / 10
	best, found := 0, false
	rows := make([][]uint32, n)
	for i := range rows {
		y := f.Height()*15/100 + i*f.Height()*70/100/n
		rows[i] = make([]uint32, limit+2)
		for x := range rows[i] {
			rows[i][x] = at(f, x, y)
		}
	}
	for x := 2; x < limit; x++ {
		hits := 0
		for _, c := range rows {
			if edge(c[x-2], c[x], c[x+2]) {
				hits++
			}
		}
		if hits*10 >= n*9 {
			best, found = x, true
		}
	}
	return best + 2, found
}

// horizontalDivider is the edge between the message area and the input
// area: the topmost row in the pane's lower part with a colour step on 90%
// or more of the sampled columns.
func horizontalDivider(f Frame, paneLeft int) (int, bool) {
	const n = 40
	pw := f.Width() - paneLeft
	start := max(2, f.Height()*4/10)
	cols := make([][]uint32, n)
	for i := range cols {
		x := paneLeft + pw/20 + i*pw*9/10/n
		cols[i] = make([]uint32, f.Height())
		for y := range cols[i] {
			cols[i][y] = at(f, x, y)
		}
	}
	for y := start; y < f.Height()-2; y++ {
		hits := 0
		for _, c := range cols {
			if edge(c[y-2], c[y], c[y+2]) {
				hits++
			}
		}
		if hits*10 >= n*9 {
			return y - 2, true
		}
	}
	return 0, false
}

// edge: a step (the two sides differ) or a one-pixel line (the middle
// differs from both).
func edge(a, m, b uint32) bool {
	return distance(a, b) > 6 || distance(m, a) > 6 && distance(m, b) > 6
}

// listRightEdge, with boxes alone: the times in the chat list's rows are
// right aligned in a column; the pane starts right of it.
func listRightEdge(lines []Line, w int, s scaler) (int, bool) {
	var rights []int
	for _, l := range lines {
		if listTime.MatchString(l.Text) && l.Box.centerX() < w/2 {
			rights = append(rights, l.Box.Right)
		}
	}
	sort.Ints(rights)
	// the largest group of right edges within 4 points of each other
	best, bestN := 0, 1
	for _, r := range rights {
		n, top := 0, 0
		for _, o := range rights {
			if abs(o-r) <= s.p(4) {
				n++
				top = max(top, o)
			}
		}
		if n > bestN {
			best, bestN = top, n
		}
	}
	if bestN < 2 {
		return 0, false
	}
	return best + s.p(12), true
}

func isGreen(c uint32) bool {
	r, g, b := int(c>>16&0xff), int(c>>8&0xff), int(c&0xff)
	return g > 100 && g-max(r, b) > 40
}

func distance(a, b uint32) float64 {
	dr := int(a>>16&0xff) - int(b>>16&0xff)
	dg := int(a>>8&0xff) - int(b>>8&0xff)
	db := int(a&0xff) - int(b&0xff)
	return math.Sqrt(float64(dr*dr + dg*dg + db*db))
}

func union(ls []Line) Box {
	u := ls[0].Box
	for _, l := range ls[1:] {
		u.Left, u.Top = min(u.Left, l.Box.Left), min(u.Top, l.Box.Top)
		u.Right, u.Bottom = max(u.Right, l.Box.Right), max(u.Bottom, l.Box.Bottom)
	}
	return u
}

// join is a bubble's lines as one text: a space only between two ASCII
// letters or digits.
func join(ls []Line) string {
	var t strings.Builder
	for i, l := range ls {
		if i > 0 && t.Len() > 0 && l.Text != "" {
			prev := []rune(t.String())
			a, b := prev[len(prev)-1], []rune(l.Text)[0]
			if asciiAlnum(a) && asciiAlnum(b) {
				t.WriteByte(' ')
			}
		}
		t.WriteString(l.Text)
	}
	return t.String()
}

func asciiAlnum(r rune) bool {
	return r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r))
}

func hasLetterOrNumber(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) >= 0
}

func chars(ls []Line) int {
	n := 0
	for _, l := range ls {
		for _, r := range l.Text {
			if unicode.IsLetter(r) || unicode.IsNumber(r) {
				n++
			}
		}
	}
	return n
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}
