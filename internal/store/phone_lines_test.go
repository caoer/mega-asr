package store

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// The phone's lines, as ios/MegaVoiceKit's StoreEvent writes them, read here.
func TestPhoneLines(t *testing.T) {
	base := t.TempDir() + "/20261223-090000"
	lines := `{"v":1,"at":"2026-12-23T09:00:00.000-08:00","ev":"start","trigger":"keyboard-bg","automatic":true}
{"v":1,"at":"2026-12-23T09:00:03.000-08:00","ev":"refine","text":"今天去公园","raw":"今天去公司","mode":"edits","provider":"anthropic","edits":[{"from":"公司","to":"公园"}]}
{"v":1,"at":"2026-12-23T09:01:00.000-08:00","ev":"choice","chars":5,"kind":"pick","via":"keyboard","source":"prerefine","text":"今天去公司"}
{"v":1,"at":"2026-12-23T09:02:00.000-08:00","ev":"label","kind":"raw","source":"click","text":"今天去公司","note":"模型改错了"}
`
	if err := os.WriteFile(base+eventsExt, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	evs, err := Read(base)
	if err != nil || len(evs) != 4 {
		t.Fatalf("read %d lines: %v", len(evs), err)
	}
	if evs[0].Automatic == nil || !*evs[0].Automatic {
		t.Errorf("start automatic = %v, want true", evs[0].Automatic)
	}
	if b, err := json.Marshal(evs[0]); err != nil || !strings.Contains(string(b), `"automatic":true`) {
		t.Errorf("start marshaled as %s (%v)", b, err)
	}
	if b, err := json.Marshal(Event{Ev: "start", Trigger: "tap"}); err != nil || strings.Contains(string(b), `"automatic"`) {
		t.Errorf("nil automatic should be omitted: %s (%v)", b, err)
	}
	manual := false
	if b, err := json.Marshal(Event{Ev: "start", Trigger: "keyboard-bg", Automatic: &manual}); err != nil || !strings.Contains(string(b), `"automatic":false`) {
		t.Errorf("manual start marshaled as %s (%v)", b, err)
	}
	if got := Prerefine(evs); got != "今天去公司" {
		t.Errorf("Prerefine = %q", got)
	}
	if c := evs[2]; c.Kind != "pick" || c.Source != "prerefine" || c.Text != "今天去公司" || c.Chars != 5 || c.Via != "keyboard" {
		t.Errorf("choice line %+v", c)
	}
	if l := evs[3]; l.Kind != "raw" || l.Note != "模型改错了" {
		t.Errorf("label line %+v", l)
	}
	// A recovery that decoded the take again starts it over; one that reused its saved text
	// keeps the text before the step. An unchanged answer has no second text.
	if got := Prerefine(append(evs, Event{Ev: "recover"})); got != "" {
		t.Errorf("after recover: %q", got)
	}
	if got := Prerefine(append(evs, Event{Ev: "recover", Kind: "saved"})); got != "今天去公司" {
		t.Errorf("after a saved-text recover: %q", got)
	}
	if got := Prerefine([]Event{{Ev: "refine", Raw: "同", Text: "同"}}); got != "" {
		t.Errorf("unchanged: %q", got)
	}
	// Written back, a choice line keeps its chars and a label line its note.
	for i, want := range map[int]string{2: `"chars":5`, 3: `"note":"模型改错了"`} {
		b, err := json.Marshal(evs[i])
		if err != nil || !strings.Contains(string(b), want) {
			t.Errorf("line %d written as %s (%v)", i, b, err)
		}
		var back Event
		if err := json.Unmarshal(b, &back); err != nil || back.Chars != evs[i].Chars || back.Note != evs[i].Note || back.Text != evs[i].Text {
			t.Errorf("line %d read back as %+v (%v)", i, back, err)
		}
	}
	if b, _ := json.Marshal(Event{Ev: "choice", Kind: "pick", Source: "delivered"}); !strings.Contains(string(b), `"chars":0`) {
		t.Errorf("an empty pick is written without chars: %s", b)
	}
}
