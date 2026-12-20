package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/caoer/mega-asr/internal/compare"
)

// Learn reads the label file and leaves tables the next take reads: the
// recheck list and the correction chain hold what the labels put right.
func TestLearnTeachesTheNextTake(t *testing.T) {
	dir := isolate(t)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// the user's own table puts 青合源 right already
	if err := os.WriteFile(filepath.Join(dir, "corrections.tsv"), []byte("青合源\t清和园\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := Default()
	c.Store.Data = t.TempDir()
	c.Store.Labels = filepath.Join(t.TempDir(), "labels.jsonl")
	f, err := os.Create(c.Store.Labels)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []compare.Row{
		{ID: "20260101-000001", Delivered: "订了卖记的位子", Ref: "订了麦记的位子", LabelSource: compare.ByTyping},
		{ID: "20260101-000002", Delivered: "卖记今天不开", Ref: "麦记今天不开", LabelSource: compare.ByTyping},
		{ID: "20260101-000003", Delivered: "打开 Mac Boys 看一下", Ref: "打开 Mega Voice 看一下", LabelSource: compare.ByTyping},
		{ID: "20260101-000004", Delivered: "去西贝面村", Ref: "去西北面村", LabelSource: compare.ByTyping},
		{ID: "20260101-000004", LabelSource: compare.ByClearing},                                   // cleared: it teaches nothing
		{ID: "20260101-000005", Delivered: "到青合源门口", Ref: "到清和园门口", LabelSource: compare.ByTyping}, // the user's table has it
	} {
		b, _ := json.Marshal(r)
		f.Write(append(b, '\n'))
	}
	f.Close()

	pairs, err := c.Learn()
	if err != nil || len(pairs) != 2 {
		t.Fatalf("Learn: %+v, %v; want the two mishearings of the labels that stand", pairs, err)
	}
	if got := c.Post().Apply("卖记的菜单"); got != "麦记的菜单" {
		t.Errorf("the correction chain gives %q, want the word put right in two takes replaced", got)
	}
	rs := rechecks()
	if len(rs) != 1 || rs[0].Trigger != "mac boys" || len(rs[0].Terms) != 1 || rs[0].Terms[0] != "Mega Voice" {
		t.Errorf("rechecks %+v, want mac boys heard again with Mega Voice", rs)
	}
}
