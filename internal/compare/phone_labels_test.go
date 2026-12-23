package compare

import (
	"encoding/json"
	"os"
	"path/filepath"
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
