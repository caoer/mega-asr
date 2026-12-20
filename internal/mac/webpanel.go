//go:build darwin

package mac

import (
	"sync"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

// WebPanel is a small floating window showing one page of megavoice's own
// loopback listener: the side window. It floats over other windows with a
// title bar to move, resize and close it. A click in it gives it the
// keyboard, to correct a take's text, without making megavoice the active
// app: the app beside it stays in front.
type WebPanel struct {
	title string

	// main thread only
	panel, view objc.ID
}

// NewWebPanel is a panel titled title, not yet shown.
func NewWebPanel(title string) *WebPanel { return &WebPanel{title: title} }

// webKit loads WebKit and reports whether it gives a web view.
var webKit = sync.OnceValue(func() bool {
	_, err := purego.Dlopen(fw+"WebKit.framework/WebKit", purego.RTLD_GLOBAL|purego.RTLD_NOW)
	return err == nil && objc.GetClass("WKWebView") != 0 && objc.GetClass("WKWebViewConfiguration") != 0
})

// Show puts the panel in front with url loaded, building it the first time
// at the top right of the screen. It reports false, and shows nothing, on a
// Mac that gives no web view: the caller opens url in a browser.
func (p *WebPanel) Show(url string) bool {
	ok := false
	DoSync(func() {
		if ok = p.load(url); ok {
			send(p.panel, "orderFrontRegardless")
		}
	})
	return ok
}

// Yield gives the keyboard back to the app beside the panel when the panel
// holds it: a window off the screen cannot hold the keyboard, so the panel
// leaves and comes straight back in front, where it does not take it.
func (p *WebPanel) Yield() {
	DoSync(func() {
		if p.panel == 0 || !sendBool(p.panel, "isKeyWindow") {
			return
		}
		send(p.panel, "orderOut:", objc.ID(0))
		send(p.panel, "orderFrontRegardless")
	})
}

// load builds the panel when there is none and loads url in it.
func (p *WebPanel) load(url string) bool {
	if !webKit() {
		return false
	}
	u := send(class("NSURL"), "URLWithString:", nsString(url))
	if u == 0 {
		return false
	}
	if p.panel == 0 {
		p.build()
	}
	send(p.view, "loadRequest:", send(class("NSURLRequest"), "requestWithURL:", u))
	return true
}

func (p *WebPanel) build() {
	const w, h = 360.0, 640.0
	x, y := 80.0, 80.0
	if scr := send(class("NSScreen"), "mainScreen"); scr != 0 {
		f := objc.Send[CGRect](scr, sel("visibleFrame"))
		x, y = f.X+f.W-w-24, f.Y+f.H-h-24
	}
	// titled | closable | resizable | utility | nonactivating, buffered
	style := uint(1<<0 | 1<<1 | 1<<3 | 1<<4 | 1<<7)
	panel := send(send(class("NSPanel"), "alloc"), "initWithContentRect:styleMask:backing:defer:", CGRect{x, y, w, h}, style, uint(2), false)
	send(panel, "setTitle:", nsString(p.title))
	send(panel, "setLevel:", 3) // NSFloatingWindowLevel: over the app beside it, not an ordinary window
	send(panel, "setFloatingPanel:", true)
	send(panel, "setBecomesKeyOnlyIfNeeded:", false) // a click in the page takes the keyboard
	send(panel, "setHidesOnDeactivate:", false)
	send(panel, "setReleasedWhenClosed:", false)
	send(panel, "setContentMinSize:", CGSize{280, 320})
	// canJoinAllSpaces | fullScreenAuxiliary
	send(panel, "setCollectionBehavior:", uint(1<<0|1<<8))

	content := send(panel, "contentView")
	bounds := objc.Send[CGRect](content, sel("bounds"))
	conf := send(send(send(class("WKWebViewConfiguration"), "alloc"), "init"), "autorelease")
	view := send(send(send(class("WKWebView"), "alloc"), "initWithFrame:configuration:", bounds, conf), "autorelease")
	send(view, "setAutoresizingMask:", uint(2|16)) // width and height sizable
	send(content, "addSubview:", view)
	editKeys()
	p.panel, p.view = panel, view
}

// editKeys gives the app a main menu holding the Edit commands, which an
// accessory app never shows: AppKit finds ⌘X ⌘C ⌘V ⌘A ⌘Z there, so they
// work in the panel's text.
func editKeys() {
	app := send(class("NSApplication"), "sharedApplication")
	if send(app, "mainMenu") != 0 {
		return
	}
	edit := send(send(send(class("NSMenu"), "alloc"), "initWithTitle:", nsString("Edit")), "autorelease")
	for _, c := range []struct{ title, action, key string }{
		{"Undo", "undo:", "z"}, {"Redo", "redo:", "Z"}, {"Cut", "cut:", "x"}, {"Copy", "copy:", "c"}, {"Paste", "paste:", "v"}, {"Select All", "selectAll:", "a"},
	} {
		send(edit, "addItemWithTitle:action:keyEquivalent:", nsString(c.title), sel(c.action), nsString(c.key))
	}
	item := send(send(send(class("NSMenuItem"), "alloc"), "init"), "autorelease")
	send(item, "setSubmenu:", edit)
	main := send(send(send(class("NSMenu"), "alloc"), "initWithTitle:", nsString("")), "autorelease")
	send(main, "addItem:", item)
	send(app, "setMainMenu:", main)
}

// CGSize is a flat CGSize/NSSize.
type CGSize struct{ W, H float64 }
