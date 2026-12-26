//go:build darwin

package mac

import (
	"testing"

	"github.com/ebitengine/purego/objc"
)

// A message alone on the panel takes two lines when one does not hold it, and
// goes back to one: its end, what became of the take, is never cut off.
func TestOverlayLongMessageTakesTwoLines(t *testing.T) {
	o := NewOverlay()
	defer o.Hide()
	const long = "已改用 Podium Condenser Microphone（Boom Microphone RX 无信号） · 没连上模型 · 已按识别原文发出"
	for _, c := range []struct {
		label string
		h     float64
	}{{"无语音", labelH}, {long, 2 * labelH}, {long + "。", 2 * labelH}, {"已取消", labelH}} {
		o.Show(c.label, Wave{})
		var f CGRect
		var w CGSize
		DoSync(func() {
			f = objc.Send[CGRect](o.text, sel("frame"))
			w = objc.Send[CGSize](o.text, sel("preferredFrameSize"))
		})
		t.Logf("%q: text %.0fx%.0f in %.0fx%.0f", c.label, w.W, w.H, f.W, f.H)
		if f.H != c.h || f.Y != (ovH-c.h)/2 {
			t.Errorf("%q: frame %+v, want %v high and centred", c.label, f, c.h)
		}
	}
}
