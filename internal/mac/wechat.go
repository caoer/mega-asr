//go:build darwin

package mac

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"

	"github.com/caoer/mega-asr/internal/wechat"
)

var (
	cgColorSpaceCreateWithName       func(name uintptr) uintptr
	cgColorSpaceRelease              func(uintptr)
	cgBitmapContextCreate            func(data unsafe.Pointer, w, h, bpc, bpr uintptr, space uintptr, info uint32) uintptr
	cgBitmapContextCreateImage       func(ctx uintptr) uintptr
	cgContextDrawImage               func(ctx uintptr, r CGRect, img uintptr)
	cgContextSetInterpolationQuality func(ctx uintptr, q int32)
	cgContextRelease                 func(uintptr)
	kColorSpaceSRGB                  uintptr

	pixelsOnce sync.Once
	pixelsErr  error
)

// rgbx is the layout of wechat.Pixels: 8 bits a channel, R G B then a byte
// skipped (kCGImageAlphaNoneSkipLast | kCGBitmapByteOrder32Big).
const rgbx = 5 | 4<<12

func loadPixels() error {
	if err := loadScreen(); err != nil {
		return err
	}
	pixelsOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				pixelsErr = fmt.Errorf("image drawing is not available on this macOS: %v", r)
			}
		}()
		purego.RegisterLibFunc(&cgColorSpaceCreateWithName, libCG, "CGColorSpaceCreateWithName")
		purego.RegisterLibFunc(&cgColorSpaceRelease, libCG, "CGColorSpaceRelease")
		purego.RegisterLibFunc(&cgBitmapContextCreate, libCG, "CGBitmapContextCreate")
		purego.RegisterLibFunc(&cgBitmapContextCreateImage, libCG, "CGBitmapContextCreateImage")
		purego.RegisterLibFunc(&cgContextDrawImage, libCG, "CGContextDrawImage")
		purego.RegisterLibFunc(&cgContextSetInterpolationQuality, libCG, "CGContextSetInterpolationQuality")
		purego.RegisterLibFunc(&cgContextRelease, libCG, "CGContextRelease")
		kColorSpaceSRGB = symbolValue(libCG, "kCGColorSpaceSRGB")
	})
	return pixelsErr
}

// Window is the window in front: its window number, its size in points,
// and the app it is of, by pid, bundle id and the name macOS gives it.
type Window struct {
	ID     uint32
	PID    int32
	W, H   float64
	Bundle string
	App    string
}

// FrontWindow is the window in front: the first ordinary window in the
// system's front-to-back order, as Screen.Front reads it; ok is false when
// there is none. A floating panel (Mega Voice's own) is not ordinary, so
// it never hides the window under it.
func FrontWindow() (w Window, ok bool, err error) {
	if err := loadScreen(); err != nil {
		return w, false, err
	}
	WithPool(func() {
		list := cgWindowListCopyWindowInfo(windowsOnScreen|windowsNoDesktop, 0)
		if list == 0 {
			err = errors.New("the window list is not readable")
			return
		}
		defer cfRelease(list)
		for i := range cfArrayGetCount(list) {
			d := cfArrayGetValueAtIndex(list, i)
			layer, _ := dictInt(d, kWindowLayer)
			pid, ok1 := dictInt(d, kWindowOwnerPID)
			id, ok2 := dictInt(d, kWindowNumber)
			var alpha float64
			if a := cfDictionaryGetValue(d, kWindowAlpha); a != 0 {
				cfNumberGetValue(a, cfNumberFloat64, unsafe.Pointer(&alpha))
			}
			var r CGRect
			if b := cfDictionaryGetValue(d, kWindowBounds); b != 0 {
				cgRectMakeWithDictionaryRepresentation(b, &r)
			}
			if layer != 0 || !ok1 || !ok2 || alpha == 0 || r.W < minWindow || r.H < minWindow {
				continue
			}
			w, ok = Window{ID: uint32(id), PID: int32(pid), W: r.W, H: r.H}, true
			if app := send(class("NSRunningApplication"), "runningApplicationWithProcessIdentifier:", int32(pid)); app != 0 {
				w.Bundle, w.App = goString(send(app, "bundleIdentifier")), goString(send(app, "localizedName"))
			}
			return
		}
	})
	return w, ok, err
}

// CaptureWindow is the picture of window id alone, at the display's own
// resolution, drawn into into when it has the size (a buffer kept from the
// frame before), else into a new one.
func CaptureWindow(id uint32, into *wechat.Pixels) (*wechat.Pixels, error) {
	if err := loadPixels(); err != nil {
		return nil, err
	}
	null := CGRect{math.Inf(1), math.Inf(1), 0, 0}
	img := cgWindowListCreateImage(null, windowsIncludingWindow, id, imageBoundsIgnoreFrame)
	if img == 0 {
		return nil, errors.New("the window gave no picture")
	}
	defer cgImageRelease(img)
	return pixelsOf(img, into)
}

// pixelsOf draws img into RGBX pixels.
func pixelsOf(img uintptr, into *wechat.Pixels) (*wechat.Pixels, error) {
	w, h := int(cgImageGetWidth(img)), int(cgImageGetHeight(img))
	if w == 0 || h == 0 {
		return nil, errors.New("an empty picture")
	}
	p := into
	if p == nil || p.W != w || p.H != h {
		p = &wechat.Pixels{W: w, H: h, Pix: make([]byte, w*h*4)}
	}
	space := cgColorSpaceCreateWithName(kColorSpaceSRGB)
	defer cgColorSpaceRelease(space)
	var pin runtime.Pinner
	pin.Pin(&p.Pix[0])
	defer pin.Unpin()
	ctx := cgBitmapContextCreate(unsafe.Pointer(&p.Pix[0]), uintptr(w), uintptr(h), 8, uintptr(w*4), space, rgbx)
	if ctx == 0 {
		return nil, errors.New("no bitmap to draw the picture into")
	}
	cgContextDrawImage(ctx, CGRect{0, 0, float64(w), float64(h)}, img)
	cgContextRelease(ctx)
	return p, nil
}

// imageOf is a CGImage of p's pixels, made from a bitmap over them
// (CGImageCreate's eleven arguments would put three on the stack). release
// frees both; p must not change before it.
func imageOf(p *wechat.Pixels) (img uintptr, release func(), err error) {
	if p.W == 0 || p.H == 0 {
		return 0, nil, errors.New("an empty picture")
	}
	space := cgColorSpaceCreateWithName(kColorSpaceSRGB)
	defer cgColorSpaceRelease(space)
	pin := new(runtime.Pinner)
	pin.Pin(&p.Pix[0])
	ctx := cgBitmapContextCreate(unsafe.Pointer(&p.Pix[0]), uintptr(p.W), uintptr(p.H), 8, uintptr(p.W*4), space, rgbx)
	if ctx == 0 {
		pin.Unpin()
		return 0, nil, errors.New("no bitmap over the picture")
	}
	img = cgBitmapContextCreateImage(ctx)
	release = func() {
		if img != 0 {
			cgImageRelease(img)
		}
		cgContextRelease(ctx)
		pin.Unpin()
	}
	if img == 0 {
		release()
		return 0, nil, errors.New("the picture could not be made")
	}
	return img, release, nil
}

// scaled2 is img drawn twice its size with high-quality interpolation; the
// caller releases it.
func scaled2(img uintptr) uintptr {
	w, h := cgImageGetWidth(img)*2, cgImageGetHeight(img)*2
	space := cgColorSpaceCreateWithName(kColorSpaceSRGB)
	defer cgColorSpaceRelease(space)
	ctx := cgBitmapContextCreate(nil, w, h, 8, 0, space, rgbx)
	if ctx == 0 {
		return 0
	}
	defer cgContextRelease(ctx)
	cgContextSetInterpolationQuality(ctx, 3) // kCGInterpolationHigh
	cgContextDrawImage(ctx, CGRect{0, 0, float64(w), float64(h)}, img)
	return cgBitmapContextCreateImage(ctx)
}

// ErrModels is text recognition failing because the recognition models
// macOS compiled for this app are gone from its cache
// (~/Library/Caches/<bundle id>/com.apple.e5rt.e5bundlecache, which the
// system empties when the disk is short of space). Every accurate reading
// in this process then fails, at once and whatever it asks, until a fresh
// process of the same app has read some text, which compiles them again.
var ErrModels = errors.New("the compiled recognition models are gone")

// recognize reads img's text on this Mac with Vision's accurate
// recogniser, Simplified Chinese and English, each line with its pixel
// box (origin top left). Nothing leaves the Mac.
func recognize(img uintptr) (lines []wechat.Line, err error) {
	w, h := float64(cgImageGetWidth(img)), float64(cgImageGetHeight(img))
	WithPool(func() {
		req := send(send(class("VNRecognizeTextRequest"), "alloc"), "init")
		handler := send(send(class("VNImageRequestHandler"), "alloc"), "initWithCGImage:options:", img, send(class("NSDictionary"), "dictionary"))
		if req == 0 || handler == 0 {
			err = errors.New("text recognition is not available on this macOS")
			return
		}
		defer send(req, "release")
		defer send(handler, "release")
		langs := send(class("NSMutableArray"), "array")
		send(langs, "addObject:", nsString("zh-Hans"))
		send(langs, "addObject:", nsString("en-US"))
		send(req, "setRecognitionLevel:", 0) // VNRequestTextRecognitionLevelAccurate
		send(req, "setRecognitionLanguages:", langs)
		send(req, "setUsesLanguageCorrection:", false)
		var nserr objc.ID
		if !sendBool(handler, "performRequests:error:", send(class("NSArray"), "arrayWithObject:", req), unsafe.Pointer(&nserr)) {
			err = fmt.Errorf("text recognition: %s", goString(send(nserr, "localizedDescription")))
			if strings.Contains(goString(send(nserr, "description")), "e5rt") {
				err = fmt.Errorf("%w: %w", ErrModels, err)
			}
			return
		}
		results := send(req, "results")
		for i := range sendInt(results, "count") {
			obs := send(results, "objectAtIndex:", i)
			best := send(obs, "topCandidates:", 1)
			if sendInt(best, "count") == 0 {
				continue
			}
			r := objc.Send[CGRect](obs, sel("boundingBox")) // normalised, origin bottom left
			lines = append(lines, wechat.Line{
				Text: goString(send(send(best, "objectAtIndex:", 0), "string")),
				Box: wechat.Box{Left: int(r.X * w), Top: int((1 - r.Y - r.H) * h),
					Right: int(math.Ceil((r.X + r.W) * w)), Bottom: int(math.Ceil((1 - r.Y) * h))},
			})
		}
	})
	return lines, err
}

// WeChatOCR reads p's text with Vision for package wechat's readers: the
// whole picture, or a region read as it is and scaled up twice, keeping
// the reading with more characters (short text is often under-read small).
func WeChatOCR(p *wechat.Pixels) wechat.OCR {
	return func(region *wechat.Box) ([]wechat.Line, error) {
		if err := loadPixels(); err != nil {
			return nil, err
		}
		src := p
		if region != nil {
			src = p.Crop(*region, 1)
		}
		img, release, err := imageOf(src)
		if err != nil {
			return nil, err
		}
		defer release()
		lines, err := recognize(img)
		if err != nil || region == nil {
			return lines, err
		}
		readings := [][]wechat.Line{lines}
		if big := scaled2(img); big != 0 {
			bl, err := recognize(big)
			cgImageRelease(big)
			if err == nil {
				for i, l := range bl {
					bl[i].Box = wechat.Box{Left: l.Box.Left / 2, Top: l.Box.Top / 2, Right: (l.Box.Right + 1) / 2, Bottom: (l.Box.Bottom + 1) / 2}
				}
				readings = append(readings, bl)
			}
		}
		return wechat.BestReading(readings, src.W, src.H), nil
	}
}
