package wechat

import "regexp"

// Another chat app's window (Telegram, WhatsApp, 飞书 …) is asked one
// thing: whom the chat in front is with. Chat apps share a shape: columns
// side by side, the conversation the widest of them right of the first,
// and its name the first text at the top left of that column. Only that
// corner is read; no message is.

const (
	// paneBand is how far down from the window's top, in points, the name
	// is looked for: an app's own bar, then the conversation's header.
	paneBand = 110
	// paneInset is how far right of the conversation's left edge, in
	// points, the name may start: a picture comes first in some apps.
	paneInset = 100
	// paneMin is the narrowest conversation, and columnMin the narrowest
	// column, in points: a narrower strip is an edge's own width.
	paneMin   = 200
	columnMin = 40
)

var (
	// a search field's hint, after the glass text recognition reads as a
	// letter: an app's own bar above the conversation has one
	searchHint = regexp.MustCompile(`(?i)^(?:\S{1,2}\s*)?(搜索|搜尋|search|查找)`)
	// the line under a name: presence, or a group's size
	presence = regexp.MustCompile(`(?i)^(online|在线|typing|正在输入)\W*$|^(last seen|最近上线|上次上线|click here|tap here|点击此处)|^\d[\d,.]*\s*(members?|subscribers?|位成员|名成员|位订阅者|人)`)
	// Messages writes whom the chat is to before the name
	recipient = regexp.MustCompile(`^(To|收件人|收件者)\s*[:：]\s*`)
)

// PaneTitle reads whom the chat in a's window is with from the window's
// pixels: the first text at the top left of the conversation's column that
// is a name (not the app's own, a search field's hint, a time or the
// line under a name). nil when the window has one column or that corner
// names nobody.
func PaneTitle(w, h int, scale float64, f Frame, ocr OCR, a App) (*Title, error) {
	s := scaler(scale)
	left, right, ok := conversation(f, s)
	if !ok {
		return nil, nil
	}
	band := Box{left, 0, right, min(h, s.p(paneBand))}
	crop, err := ocr(&band)
	if err != nil {
		return nil, err
	}
	for _, l := range joinRowFragments(appendCrop(nil, band, crop)) {
		if l.Box.Left > left+s.p(paneInset) || !hasLetterOrNumber(l.Text) || statusText.MatchString(l.Text) ||
			searchHint.MatchString(l.Text) || presence.MatchString(l.Text) || a.is(l.Text) {
			continue
		}
		t, _ := titleOf(recipient.ReplaceAllString(l.Text, ""))
		return t, nil
	}
	return nil, nil
}

// conversation is the conversation's column, from its left edge to its
// right: of the columns the window's full-height edges cut it into, the
// widest right of the first (the chat list, or the bar left of it). ok is
// false for a window of one column.
func conversation(f Frame, s scaler) (left, right int, ok bool) {
	bounds := []int{0}
	for _, x := range columns(f, s) {
		if x-bounds[len(bounds)-1] >= s.p(columnMin) {
			bounds = append(bounds, x)
		}
	}
	if len(bounds) > 1 && f.Width()-bounds[len(bounds)-1] < s.p(columnMin) {
		bounds = bounds[:len(bounds)-1]
	}
	bounds = append(bounds, f.Width())
	for i := 1; i+1 < len(bounds); i++ {
		if bounds[i+1]-bounds[i] > right-left {
			left, right = bounds[i], bounds[i+1]
		}
	}
	return left, right, right-left >= s.p(paneMin)
}

// columns are the window's full-height edges, left to right: each x with a
// colour step on 90% or more of 40 rows between 15% and 85% of the
// height, the edges of one line taken as one.
func columns(f Frame, s scaler) []int {
	const n = 40
	w := f.Width()
	rows := make([][]uint32, n)
	for i := range rows {
		y := f.Height()*15/100 + i*f.Height()*70/100/n
		rows[i] = make([]uint32, w)
		for x := range rows[i] {
			rows[i][x] = f.RGB(x, y)
		}
	}
	var xs []int
	last := -1
	for x := 2; x < w-2; x++ {
		hits := 0
		for _, c := range rows {
			if edge(c[x-2], c[x], c[x+2]) {
				hits++
			}
		}
		if hits*10 < n*9 {
			continue
		}
		if last >= 0 && x-last <= s.p(3)+2 {
			xs[len(xs)-1] = x + 2
		} else {
			xs = append(xs, x+2)
		}
		last = x
	}
	return xs
}
