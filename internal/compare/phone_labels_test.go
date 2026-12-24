package compare

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A take the phone refined: its .txt is the model's text, and its refine
// line, as the phone writes it, carries the text before the step.
func TestLabelOnAPhoneRefinedTake(t *testing.T) {
	dir := t.TempDir()
	id := "20261223-090000"
	takes(t, dir, map[string]string{id: "Google 的 Neon"})
	lines := `{"v":1,"at":"2026-12-23T09:00:00.000-08:00","ev":"start","trigger":"tap"}` + "\n" +
		`{"v":1,"at":"2026-12-23T09:00:03.000-08:00","ev":"refine","text":"Google 的 Neon","raw":"Google 的 Leon","mode":"edits"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, id+".events.jsonl"), []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	l := &Labels{Path: filepath.Join(t.TempDir(), "labels.jsonl"), Now: func() time.Time { return time.Unix(0, 0).UTC() }}

	row, err := l.Save(dir, Label{ID: id, Correct: []string{"prerefine"}, Note: "模型改错了"})
	if err != nil {
		t.Fatal(err)
	}
	if row.Ref != "Google 的 Leon" || row.Prerefine != "Google 的 Leon" || row.Picked != "raw" ||
		len(row.Correct) != 1 || row.Correct[0] != "raw" || row.Note != "模型改错了" {
		t.Errorf("raw click: %+v", row)
	}
	row, err = l.Save(dir, Label{ID: id, Correct: []string{"delivered"}})
	if err != nil || row.Picked != "refined" || len(row.Correct) != 1 || row.Correct[0] != "delivered" {
		t.Errorf("refined click: %+v %v", row, err)
	}
	row, err = l.Save(dir, Label{ID: id, Ref: "Google 的 Neon 模型", Picked: "custom"})
	if err != nil || row.Picked != "custom" || len(row.Correct) != 0 {
		t.Errorf("custom: %+v %v", row, err)
	}

	// The phone's own row reads back with its new fields.
	phone := `{"id":"` + id + `","wav":"utterances/` + id + `.wav","ref":"Google 的 Leon","dur_s":1.5,"source":"megavoice-label","delivered":"Google 的 Neon","correct":["raw"],"prerefine":"Google 的 Leon","picked":"raw","label_source":"click","labeled_at":"2026-12-23T17:00:00Z"}`
	var back Row
	if err := json.Unmarshal([]byte(phone), &back); err != nil || back.Picked != "raw" || back.Prerefine != "Google 的 Leon" {
		t.Errorf("phone row: %+v %v", back, err)
	}
}

// Labels on a refined take match the phone's Labels.row: a click names one
// text, a typed ref names a text exactly or up to punctuation when only one
// matches, custom names neither, and a take without a .txt reads its
// delivered text from its lines.
func TestLabelParityWithThePhone(t *testing.T) {
	dir := t.TempDir()
	id, partial := "20261223-090000", "20261223-091000"
	takes(t, dir, map[string]string{id: "今天去公园。", partial: ""})
	write := func(id, lines string) {
		if err := os.WriteFile(filepath.Join(dir, id+".events.jsonl"), []byte(lines), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The step only added a full stop: the two texts are the same words.
	write(id, `{"v":1,"at":"2026-12-23T09:00:03.000-08:00","ev":"refine","text":"今天去公园。","raw":"今天去公园"}`+"\n")
	write(partial, `{"v":1,"at":"2026-12-23T09:10:00.000-08:00","ev":"refine","text":"今天去公园","raw":"今天去公司"}`+"\n"+
		`{"v":1,"at":"2026-12-23T09:10:01.000-08:00","ev":"deliver","n":1,"via":"auto","ok":true,"chars":5,"text":"今天去公园"}`+"\n")
	l := &Labels{Path: filepath.Join(t.TempDir(), "labels.jsonl")}
	for _, c := range []struct {
		name, id string
		in       Label
		picked   string
		correct  []string
	}{
		{"punctuation-only raw click", id, Label{ID: id, Correct: []string{"prerefine"}}, "raw", []string{"raw"}},
		{"refined click", id, Label{ID: id, Correct: []string{"refined"}}, "refined", []string{"delivered"}},
		{"typed exact", id, Label{ID: id, Ref: "今天去公园"}, "raw", []string{"raw"}},
		{"typed matching both", id, Label{ID: id, Ref: "今天去公园!"}, "custom", nil},
		{"custom", id, Label{ID: id, Ref: "今天去公园。", Picked: "custom"}, "custom", nil},
		{"note alone", id, Label{ID: id, Note: "听不清"}, "custom", nil},
		{"clear", id, Label{ID: id, Clear: true}, "", nil},
		{"partial take, refined click", partial, Label{ID: partial, Correct: []string{"refined"}}, "refined", []string{"delivered"}},
		{"partial take, typed fuzzy", partial, Label{ID: partial, Ref: "今天去公司!"}, "raw", []string{"raw"}},
		{"partial take, typed other", partial, Label{ID: partial, Ref: "明天去公园"}, "custom", nil},
	} {
		row, err := l.Save(dir, c.in)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if row.Picked != c.picked || !slices.Equal(row.Correct, c.correct) {
			t.Errorf("%s: picked %q correct %v", c.name, row.Picked, row.Correct)
		}
		if c.id == partial && row.Delivered != "今天去公园" {
			t.Errorf("%s: delivered %q", c.name, row.Delivered)
		}
	}
}
