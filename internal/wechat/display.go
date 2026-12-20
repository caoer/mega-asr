package wechat

import (
	"fmt"
	"image"
	"image/draw"
)

// Pixels is a picture held as RGBA bytes, four a pixel, rows packed.
type Pixels struct {
	W, H int
	Pix  []byte
}

func (p *Pixels) Width() int  { return p.W }
func (p *Pixels) Height() int { return p.H }

func (p *Pixels) RGB(x, y int) uint32 {
	i := (y*p.W + x) * 4
	return uint32(p.Pix[i])<<16 | uint32(p.Pix[i+1])<<8 | uint32(p.Pix[i+2])
}

// FromImage is img's pixels.
func FromImage(img image.Image) *Pixels {
	b := img.Bounds()
	rgba, ok := img.(*image.RGBA)
	if !ok || rgba.Stride != b.Dx()*4 || b.Min != (image.Point{}) {
		rgba = image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
		draw.Draw(rgba, rgba.Bounds(), img, b.Min, draw.Src)
	}
	return &Pixels{W: b.Dx(), H: b.Dy(), Pix: rgba.Pix}
}

// Crop is the region r of p, scaled up by k (1 or 2: each pixel repeated).
func (p *Pixels) Crop(r Box, k int) *Pixels {
	r.Left, r.Top = max(0, r.Left), max(0, r.Top)
	r.Right, r.Bottom = min(p.W, r.Right), min(p.H, r.Bottom)
	w, h := max(0, r.Right-r.Left)*k, max(0, r.Bottom-r.Top)*k
	out := &Pixels{W: w, H: h, Pix: make([]byte, w*h*4)}
	for y := range h {
		for x := range w {
			src := ((r.Top+y/k)*p.W + r.Left + x/k) * 4
			copy(out.Pix[(y*w+x)*4:(y*w+x)*4+4], p.Pix[src:src+4])
		}
	}
	return out
}

// Signature is a frame's fingerprint: 64×64 points spread over the
// picture, each colour with its low 3 bits dropped. An unchanged
// signature is not read again; a blinking cursor seldom lands on a point.
type Signature struct {
	W, H  int
	cells [64 * 64]uint32
}

func Sign(f Frame) Signature {
	s := Signature{W: f.Width(), H: f.Height()}
	const n = 64
	for j := range n {
		y := (j*2 + 1) * f.Height() / (n * 2)
		for i := range n {
			s.cells[j*n+i] = f.RGB((i*2+1)*f.Width()/(n*2), y) & 0xF8F8F8
		}
	}
	return s
}

// sign fingerprints every pixel of region r, each colour with its low 3
// bits dropped: two frames with one fingerprint show the same there.
func sign(f Frame, r Box) uint64 {
	h := uint64(14695981039346656037)
	for y := max(r.Top, 0); y < min(r.Bottom, f.Height()); y++ {
		for x := max(r.Left, 0); x < min(r.Right, f.Width()); x++ {
			h = (h ^ uint64(f.RGB(x, y)&0xF8F8F8)) * 1099511628211
		}
	}
	return h
}

// Header is the first line `megavoice wechat check` prints for a screen: who
// the chat is with.
func Header(s *Screen) string {
	switch {
	case s == nil:
		return "没有打开聊天"
	case s.Title == nil:
		return "（标题栏暂时读不出名字）"
	case s.Title.Group:
		return fmt.Sprintf("群聊：%s（%d 人）", s.Title.Name, s.Title.Members)
	}
	return fmt.Sprintf("正在和「%s」聊天", s.Title.Name)
}

// Who names a bubble's side in that printout: 我, 对方, or the group member.
func Who(s *Screen, b Bubble) string {
	switch {
	case b.Side == Me:
		return "我"
	case b.Sender != "":
		return b.Sender
	case s.Title != nil && s.Title.Group:
		return "群成员"
	}
	return "对方"
}
