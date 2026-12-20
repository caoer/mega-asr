package session

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caoer/mega-asr/internal/audio"
	"github.com/caoer/mega-asr/internal/store"
)

// refineWhy is the why of the take's refine line, or "none" without one.
func refineWhy(t *testing.T, base string) string {
	t.Helper()
	evs, err := store.Read(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Ev == "refine" {
			return e.Why
		}
	}
	return "none"
}

// waitRefining waits until Refining lists want, nil for none.
func (r *rig) waitRefining(t *testing.T, want ...string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if slices.Equal(r.c.Refining(), want) {
			return
		}
	}
	t.Fatalf("refining %v, want %v", r.c.Refining(), want)
}

// A skip of a take waiting on the model step drops the call and delivers
// the take's text as recognised to its target, as if the step were off: a
// take of the Mac's own pastes it at the Mac, a take a phone streams sends
// it to the phone. Its refine line says it was skipped. A phone's take is
// skipped only from the keyboard.
func TestSkipDeliversHeard(t *testing.T) {
	r := newRig(t, &fakeSource{n: audio.Rate})
	r.asr.byTake = map[string]string{"20200417-104200": "mac", "20200417-104200-2": "phone"}
	w := &waiters{}
	r.c.Refine = step(w.run)
	r.c.Toggle()
	r.c.Toggle()
	<-w.asked("mac")
	sink := &fakeDeliverer{front: "iPhone 键盘"}
	if _, err := r.c.StartStream(&fakeSource{n: audio.Rate}, sink, "keyboard"); err != nil {
		t.Fatal(err)
	}
	if !r.c.StopFrom("keyboard", "") {
		t.Fatal("the keyboard stopped nothing")
	}
	<-w.asked("phone")
	r.waitRefining(t, "20200417-104200", "20200417-104200-2")
	if r.c.SkipFrom("iphone", "20200417-104200-2") {
		t.Fatal("the iPhone app skipped a take a phone keyboard streams")
	}
	if !r.c.SkipFrom("keyboard", "20200417-104200") || !r.c.SkipFrom("keyboard", "20200417-104200-2") {
		t.Fatal("a skip ended nothing")
	}
	r.wait(t)
	r.waitRefining(t)
	mac, phone := r.dir+"/20200417-104200", r.dir+"/20200417-104200-2"
	if state(mac) != "pasted/" || !strings.HasSuffix(r.del.got(), "|mac") || state(phone) != "pasted/" || !strings.HasSuffix(sink.got(), "|phone") {
		t.Fatalf("states %s, %s; Mac got %q, phone got %q", state(mac), state(phone), r.del.got(), sink.got())
	}
	if refineWhy(t, mac) != "skipped" || refineWhy(t, phone) != "skipped" {
		t.Fatalf("refine whys %q, %q", refineWhy(t, mac), refineWhy(t, phone))
	}
	if !strings.Contains(r.ui.String(), MsgRefineSkipped()) {
		t.Fatalf("no skip flash: %s", r.ui)
	}
}

// A skip after the step answered changes nothing: the take goes out as the
// model answered. That holds for a skip once the take is delivered, and for
// one that crosses the answer — made while the call returns it.
func TestSkipAfterAnswerIsNoOp(t *testing.T) {
	for _, when := range []string{"after", "crossing"} {
		r, base := rig2020(t, &fakeSource{n: audio.Rate}, "heard")
		var skipped bool
		r.c.Refine = step(func(_ context.Context, in RefineInput) (string, *store.Event) {
			if when == "crossing" {
				skipped = r.c.SkipFrom("keyboard", "20200417-104200")
			}
			return "answered", &store.Event{Ev: "refine", Model: "m"}
		})
		r.c.Toggle()
		r.c.Toggle()
		r.wait(t)
		if when == "after" {
			skipped = r.c.SkipFrom("keyboard", "20200417-104200")
			if skipped {
				t.Fatal("a skip after delivery reported it ended the wait")
			}
		} else if !skipped {
			t.Fatal("the crossing skip found no wait")
		}
		if state(base) != "pasted/" || !strings.HasSuffix(r.del.got(), "|answered") || refineWhy(t, base) != "" {
			t.Fatalf("%s: state %s, got %q, refine why %q", when, state(base), r.del.got(), refineWhy(t, base))
		}
	}
}
