package drain

import (
	"errors"
	"testing"
)

// The post for a failure that reached the owner as raw log text: an ingest that failed its
// wiki gates. It names the meeting as he knows it, links its Retry, says why
// in plain words and carries none of the raw error.
func TestFailedLineIsPlainWords(t *testing.T) {
	d := &Drain{Page: "https://page.example/a/meetings-1"}
	v := view{ID: "20261225-020031-feishu-r9", Title: "新录音 <a&b>", Started: "2026-12-25T02:00:31Z"}
	err := &IngestError{Reason: "gates", Err: errors.New(`ingest: exit status 1: write: done in an earlier run {"state": "failed", "reason": "gates", "error": "notes: check: rc 1"}`)}
	want := "<b>会议「新录音 &lt;a&amp;b&gt;」（12月25日 10:00）没有处理完：停在「写进 wiki」这一步，不会自动重试。</b>\n" +
		`要重跑：打开 <a href="https://page.example/a/meetings-1#/m/20261225-020031-feishu-r9">会议页面上的这场会议</a>，点 Retry。` + "\n" +
		"原因：写进 wiki 前的检查没有通过。"
	if got := d.failedLine(v, "ingest", err, 0); got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
}
