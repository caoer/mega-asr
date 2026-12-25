package drain

import (
	"errors"
	"strings"
	"testing"
)

// The post for a failure that reached the owner as raw log text: an ingest
// that failed its wiki gates, here after its three tries again. It names the
// meeting as he knows it, says it is not tried again and why in plain words,
// where the details are and the Retry once it is fixed, and carries none of
// the raw error.
func TestFailedLineIsPlainWords(t *testing.T) {
	d := &Drain{Page: "https://page.example/a/meetings-1", By: "srv:12"}
	v := view{ID: "20261225-020031-feishu-r9", Title: "新录音 <a&b>", Started: "2026-12-25T02:00:31Z"}
	err := &IngestError{Reason: "gates", Err: errors.New(`ingest: exit status 1: write: done in an earlier run {"state": "failed", "reason": "gates", "error": "notes: check: rc 1"}`)}
	want := "<b>会议「新录音 &lt;a&amp;b&gt;」（12月25日 10:00）没有处理完：停在「写进 wiki」这一步，已经自动重试了 3 次，都没成功，不再重试。</b>\n" +
		"原因：写进 wiki 前的检查没有通过。\n" +
		`详情在 srv 的 megameet-drain 日志里，找 <code>rec.20261225-020031-feishu-r9</code>。修好后在<a href="https://page.example/a/meetings-1#/m/20261225-020031-feishu-r9">会议页面上的这场会议</a>点 Retry 重跑。`
	if got := d.failedLine(v, "ingest", err, 3); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}

// Several old meetings in one tick: their names, at most 30 and the count
// of the rest, and how many had questions.
func TestImportedLineListsTheMeetings(t *testing.T) {
	names := make([]string, 32)
	for i := range names {
		names[i] = "会议「m」"
	}
	got := importedLine(names, 2)
	if !strings.HasPrefix(got, "<b>32 场以前的会议重新写进了 wiki。</b>\n会议「m」\n") || strings.Count(got, "会议「m」") != 30 ||
		!strings.HasSuffix(got, "\n还有 2 场。\n其中 2 场有要你回答的问题，这次没有逐条发给你。") {
		t.Fatalf("%q", got)
	}
	if got := importedLine(names[:2], 0); got != "<b>2 场以前的会议重新写进了 wiki。</b>\n会议「m」\n会议「m」\n没有要问你的。" {
		t.Fatalf("%q", got)
	}
}
