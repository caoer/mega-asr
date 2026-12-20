package wechat

import "slices"

// The second pass: reading the whole window drops or misreads very short
// text in a bubble (Apple Vision missed a green 「好的」 and read another as
// 「好」). The bubbles in the message area are found by colour, and each
// one with no text or three characters at most is read again from a crop.

// maxRereads caps the crops read again per frame.
const maxRereads = 12

// RereadRegions are the bubbles to read again, in pixels, with a 4-point
// margin. None without a chat page.
func RereadRegions(w, h int, scale float64, lines []Line, f Frame) []Box {
	s := scaler(scale)
	L, ok := readLayout(w, h, s, lines, f)
	if !ok || f == nil {
		return nil
	}
	return bubbleRegions(w, h, s, L, f)
}

func bubbleRegions(w, h int, s scaler, L layout, f Frame) []Box {
	bgX := L.paneLeft + s.p(8)
	// the partner's bubble colour, from beside a line already read at the
	// left: not the background, not green
	mid := (L.paneLeft + w) / 2
	var partner uint32
	havePartner := false
	for _, l := range L.pane {
		if l.Box.Left < mid && l.Box.Top > L.bodyTop && l.Box.Bottom < L.bodyBottom {
			c, bg := at(f, l.Box.Left-s.p(4), l.Box.centerY()), at(f, bgX, l.Box.centerY())
			if !isGreen(c) && distance(c, bg) > 8 {
				partner, havePartner = c, true
				break
			}
		}
	}
	bubbleColoured := func(c uint32) bool {
		return isGreen(c) || havePartner && distance(c, partner) < 4
	}
	// every 2 points a row: from the first bubble-coloured pixel to the
	// last, with gaps of 16 points at most (the glyphs)
	type run struct{ left, right, top, bottom int }
	var open, done []run
	step, maxGap := max(1, s.p(2)), s.p(16)
	for y := L.bodyTop; y < L.bodyBottom; y += step {
		var runs []run
		// avatars sit 24–60 points in from either side and bubbles start at
		// 72: scanning from 64 keeps a white avatar out
		for x := L.paneLeft + s.p(64); x < w-s.p(64); {
			if !bubbleColoured(at(f, x, y)) {
				x++
				continue
			}
			end, gap := x, 0
			for k := x + 1; k < w-s.p(64) && gap <= maxGap; k++ {
				if bubbleColoured(at(f, k, y)) {
					end, gap = k, 0
				} else {
					gap++
				}
			}
			if end-x >= s.p(28) {
				runs = append(runs, run{x, end, y, y})
			}
			x = end + 1
		}
		var next []run
		for _, r := range runs {
			matched := -1
			for i, o := range open {
				if abs(o.left-r.left) <= s.p(3) && abs(o.right-r.right) <= s.p(3) {
					matched = i
					break
				}
			}
			if matched >= 0 {
				o := open[matched]
				open = append(open[:matched], open[matched+1:]...)
				o.bottom = y
				next = append(next, o)
			} else {
				next = append(next, r)
			}
		}
		done = append(done, open...)
		open = next
	}
	done = append(done, open...)

	var out []Box
	for _, r := range done {
		if r.bottom-r.top < s.p(24) {
			continue
		}
		area := Box{r.left, r.top, r.right, r.bottom}
		var inside []Line
		for _, l := range L.pane {
			if area.holds(l) {
				inside = append(inside, l)
			}
		}
		if chars(inside) > 3 {
			continue
		}
		// a 4-point margin only: wider takes in a group member's name, about
		// 8 points above the bubble
		out = append(out, Box{max(0, r.left-s.p(4)), max(0, r.top-s.p(4)), min(w, r.right+s.p(4)), min(h, r.bottom+s.p(4))})
	}
	return out
}

// OCR reads text: the whole frame when region is nil, else that region,
// with boxes relative to the region's top left.
type OCR func(region *Box) ([]Line, error)

// Read reads one frame: the whole window once, then each bubble the first
// read missed or read only a few characters of, cropped (at most 12), and
// parses the result.
func Read(w, h int, scale float64, f Frame, ocr OCR) (*Screen, []Line, error) {
	lines, err := ocr(nil)
	if err != nil {
		return nil, nil, err
	}
	s := scaler(scale)
	L, named := readLayout(w, h, s, lines, f)
	if !named && f != nil && L.nameBox.Right > L.nameBox.Left {
		// 全图 OCR 可能漏掉姓名，或将姓名与按钮读成同一行。
		// 原错误行即使更长也不能覆盖这次独立的姓名识别。
		box := L.nameCrop(w, h, s)
		crop, err := ocr(&box)
		if err != nil {
			return nil, nil, err
		}
		band := L.nameBox
		lines = slices.DeleteFunc(slices.Clone(lines), func(l Line) bool {
			return l.Box.centerY() >= band.Top && l.Box.centerY() < band.Bottom &&
				l.Box.Left < box.Right && l.Box.Right > box.Left
		})
		lines = append(lines, nameLines(box, band, crop)...)
		L, named = readLayout(w, h, s, lines, f)
	}
	if !named {
		return nil, lines, nil
	}
	if f == nil {
		return Parse(w, h, scale, lines, nil), lines, nil
	}
	regions := bubbleRegions(w, h, s, L, f)
	if len(regions) > maxRereads {
		regions = regions[:maxRereads]
	}
	for _, r := range regions {
		crop, err := ocr(&r)
		if err != nil {
			return nil, nil, err
		}
		lines = Merge(lines, r, crop)
	}
	return Parse(w, h, scale, lines, f), lines, nil
}

// nameCrop is the name's box as it is read on its own: 4 more points of
// the title bar's bare background on each side, never left of the pane,
// and 16 more points down. The box ends 5 points from the name's ink, and
// Vision's box of a short name read from a crop that tight touches the
// crop's edge, where BestReading drops it as cut; the title bar is bare
// for 10 points past the ink (chatNameBox), so the wider crop still holds
// the name alone. The box's lower edge is where a title line's middle may
// be, so a crop ending there cuts the line's descenders (y read as v, g
// as a): the taller crop holds the whole line, and what is under it has
// its middle outside the box and is no title.
func (L layout) nameCrop(w, h int, s scaler) Box {
	b := L.nameBox
	b.Left, b.Right = max(L.paneLeft, b.Left-s.p(4)), min(w, b.Right+s.p(4))
	b.Bottom = min(h, b.Bottom+s.p(16))
	return b
}

// nameLines are the lines read from the name's crop, in the window's
// pixels, whose middle is in the name's band: the crop reaches under the
// band, and what it reads there is the whole window's to read.
func nameLines(crop, band Box, read []Line) []Line {
	var out []Line
	for _, l := range appendCrop(nil, crop, read) {
		if y := l.Box.centerY(); y >= band.Top && y < band.Bottom {
			out = append(out, l)
		}
	}
	return out
}

// ReadTitle reads only whom the chat is with: the name's crop, found by
// its pixels, and no message. chat is false when the window shows no
// chat; a chat whose title bar says the partner is typing has no title.
func ReadTitle(w, h int, scale float64, f Frame, ocr OCR) (t *Title, chat bool, err error) {
	s := scaler(scale)
	L, _ := readLayout(w, h, s, nil, f)
	if L.nameBox.Right <= L.nameBox.Left {
		return nil, false, nil
	}
	box := L.nameCrop(w, h, s)
	crop, err := ocr(&box)
	if err != nil {
		return nil, false, err
	}
	L, named := readLayout(w, h, s, nameLines(box, L.nameBox, crop), f)
	if !named {
		return nil, false, nil
	}
	t, chat = titleOf(L.title.Text)
	return t, chat, nil
}

// BestReading is, of several readings of one crop (as it is and scaled up
// twice), the one with the most characters; a line touching the crop's
// edge (a glyph cut in two) does not count.
func BestReading(readings [][]Line, cropW, cropH int) []Line {
	var best []Line
	bestN := -1
	for _, r := range readings {
		var kept []Line
		for _, l := range r {
			if l.Box.Top > 0 && l.Box.Left > 0 && l.Box.Bottom < cropH && l.Box.Right < cropW {
				kept = append(kept, l)
			}
		}
		if n := chars(kept); n > bestN {
			best, bestN = kept, n
		}
	}
	return best
}

// Merge replaces the whole frame's lines inside region with the crop's
// (boxes relative to the region). Of two readings, the one with more
// characters stays: a misreading mostly drops characters, it seldom adds.
func Merge(lines []Line, region Box, crop []Line) []Line {
	var inside, kept []Line
	for _, l := range lines {
		if region.holds(l) {
			inside = append(inside, l)
		} else {
			kept = append(kept, l)
		}
	}
	if chars(crop) < chars(inside) {
		return lines
	}
	return appendCrop(kept, region, crop)
}

func appendCrop(lines []Line, region Box, crop []Line) []Line {
	for _, l := range crop {
		lines = append(lines, Line{l.Text, Box{l.Box.Left + region.Left, l.Box.Top + region.Top, l.Box.Right + region.Left, l.Box.Bottom + region.Top}})
	}
	return lines
}
