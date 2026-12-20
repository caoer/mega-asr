package learn

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caoer/mega-asr/internal/asr"
	"github.com/caoer/mega-asr/internal/post"
)

func pairsOf(t *testing.T, labels []Label, corpus []string) map[string]Pair {
	t.Helper()
	out := map[string]Pair{}
	for _, p := range Pairs(labels, corpus) {
		out[p.From+" → "+p.To] = p
	}
	return out
}

// A word put right is learned; text added, a sentence said another way, a
// number, a word that sounds nothing like the one put in its place and an
// everyday word are not.
func TestPairsKeepTheWordsPutRight(t *testing.T) {
	labels := []Label{
		{ID: "20260101-000001", Delivered: "明天去青合源吃米线", Ref: "明天去清和园吃米线"},
		{ID: "20260101-000002", Delivered: "打开 Mac Boys 看一下", Ref: "打开 Mega Voice 看一下"},
		{ID: "20260101-000003", Delivered: "这个B卷怎么配置", Ref: "这个Beacon怎么配置"},
		{ID: "20260101-000004", Delivered: "好的，我知道了", Ref: "好的，我知道了，另外明天下午三点我们再开一次会讨论细节"},
		{ID: "20260101-000005", Delivered: "把那个方案发给老王看看有没有问题", Ref: "方案我自己先改一版，回头直接上会"},
		{ID: "20260101-000006", Delivered: "先订100箱", Ref: "先订一百几十箱"},
		{ID: "20260101-000007", Delivered: "这个交给老王处理", Ref: "这个交给小李处理"},
		{ID: "20260101-000008", Delivered: "他们有权利决定", Ref: "他们有权力决定"},
		{ID: "20260101-000009", Delivered: "发到 example.com 上", Ref: "发到 example.cloud 上"},
	}
	corpus := []string{"明天去青合源吃米线"}
	for range 20 {
		corpus = append(corpus, "这是我们的权利")
	}
	got := pairsOf(t, labels, corpus)
	for _, want := range []string{"青合源 → 清和园", "mac boys → Mega Voice", "b卷 → Beacon"} {
		if p, ok := got[want]; !ok || p.Fixed {
			t.Errorf("%s: learned %v, as a correction %v; want a recheck", want, ok, p.Fixed)
		}
	}
	if len(got) != 3 {
		t.Errorf("learned %v, want the three mishearings alone", got)
	}
}

// One character put right is learned with the neighbour every instance
// shares, and not at all without one.
func TestOneCharacterNeedsItsNeighbour(t *testing.T) {
	labels := []Label{
		{ID: "20260101-000001", Delivered: "全部餐条一个人做，那餐条跟加盟分开", Ref: "全部餐调一个人做，那餐调跟加盟分开"},
		{ID: "20260101-000002", Delivered: "键数后面不写，多少键起就多少", Ref: "件数后面不写，多少件起就多少"},
		{ID: "20260101-000003", Delivered: "让他去排一下", Ref: "让他去拍一下"},
	}
	got := pairsOf(t, labels, nil)
	if _, ok := got["餐条 → 餐调"]; !ok || len(got) != 1 {
		t.Errorf("learned %v, want 餐条 → 餐调 alone", got)
	}
}

// The same word put right in two takes is a correction; in one take, or a
// word the user left standing in a corrected text, a recheck.
func TestTwoTakesMakeACorrection(t *testing.T) {
	labels := []Label{
		{ID: "20260101-000001", Delivered: "去青合源，青合源人多", Ref: "去清和园，清和园人多"},
		{ID: "20260101-000002", Delivered: "订了卖记的位子", Ref: "订了麦记的位子"},
		{ID: "20260101-000003", Delivered: "卖记今天不开", Ref: "麦记今天不开"},
		{ID: "20260101-000004", Delivered: "写一篇 essay 的提纲", Ref: "写一篇 asset 的提纲"},
		{ID: "20260101-000005", Delivered: "essay 放哪个目录", Ref: "asset 放哪个目录"},
		{ID: "20260101-000006", Delivered: "他的 essay 写完了，asset 还没传", Ref: "他的 essay 写完了，asset 还没上传"},
	}
	got := pairsOf(t, labels, nil)
	if p := got["卖记 → 麦记"]; !p.Fixed || len(p.Takes) != 2 {
		t.Errorf("卖记 → 麦记: %+v, want a correction from two takes", p)
	}
	if p, ok := got["青合源 → 清和园"]; !ok || p.Fixed {
		t.Errorf("青合源 → 清和园: learned %v, as a correction %v; want a recheck: one take", ok, p.Fixed)
	}
	if p, ok := got["essay → asset"]; !ok || p.Fixed {
		t.Errorf("essay → asset: learned %v, as a correction %v; want a recheck: essay stands in a corrected text", ok, p.Fixed)
	}
}

// The tables Write leaves are the ones megavoice reads at a take.
func TestWriteLeavesTablesMegavoiceReads(t *testing.T) {
	dir := t.TempDir()
	pairs := []Pair{
		{From: "essay", To: "asset"},
		{From: "tablets", To: "Typeless"},
		{From: "tablets", To: "Tabless"},
		{From: "卖记", To: "麦记", Fixed: true},
	}
	if err := Write(dir, pairs); err != nil {
		t.Fatal(err)
	}
	rules := post.ReadRules(filepath.Join(dir, "corrections.d", File))
	if len(rules) != 1 || rules[0].From != "卖记" || rules[0].To != "麦记" {
		t.Errorf("corrections: %+v", rules)
	}
	checks := asr.ReadRechecks(filepath.Join(dir, "rechecks.d", File))
	if len(checks) != 2 || checks[0].Trigger != "essay" || strings.Join(checks[1].Terms, "|") != "Typeless|Tabless" {
		t.Errorf("rechecks: %+v", checks)
	}
	// a correction cleared takes its rule with it
	if err := Write(dir, nil); err != nil {
		t.Fatal(err)
	}
	if rules := post.ReadRules(filepath.Join(dir, "corrections.d", File)); len(rules) != 0 {
		t.Errorf("corrections after the labels were cleared: %+v", rules)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*", ".learned-*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
	if _, err := os.Stat(filepath.Join(dir, "rechecks.d", File)); err != nil {
		t.Error(err)
	}
}

// Corpus reads the newest takes' delivered texts, not their raw texts or
// records.
func TestCorpusReadsTheNewestTakes(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"20260101-000001.txt": "old", "20260102-000001.txt": "new", "20260103-000001.txt": "newest",
		"20260103-000001.raw.txt": "raw", "20260103-000001.events.jsonl": "{}",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(Corpus(dir, 2), "|"); got != "new|newest" {
		t.Errorf("Corpus = %q, want new|newest", got)
	}
}
