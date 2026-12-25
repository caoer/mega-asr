package drain

import (
	"errors"
	"fmt"
	"html"
	"strings"
	"time"
	_ "time/tzdata" // the meeting's time reads in the owner's zone on any host
)

// The lines the drain posts to the owner (meeting.drain.notify, Telegram HTML).
// Each says which meeting, in its name and its start time as he knows them;
// what did not happen; whether the drain tries again by itself; and what he
// does, when there is anything. The raw error goes to the journal (logf),
// never into the post.

// zone is where the owner reads a meeting's time.
var zone = func() *time.Location {
	if l, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return l
	}
	return time.FixedZone("CST", 8*3600)
}()

// meetingName is the meeting as the owner knows it, HTML-escaped:
// 会议「title」（12月25日 10:00）, or the part of it the record has.
func meetingName(display, title, started string) string {
	name := strings.TrimSpace(display)
	if name == "" {
		name = strings.TrimSpace(title)
	}
	when := ""
	if t, err := time.Parse(time.RFC3339Nano, started); err == nil {
		when = t.In(zone).Format("1月2日 15:04")
	}
	switch {
	case name != "" && when != "":
		return fmt.Sprintf("会议「%s」（%s）", html.EscapeString(name), when)
	case name != "":
		return fmt.Sprintf("会议「%s」", html.EscapeString(name))
	case when != "":
		return when + " 开始的会议"
	}
	return "一场会议（没有标题和时间）"
}

func recName(rec map[string]any) string {
	s := func(k string) string { v, _ := rec[k].(string); return v }
	return meetingName(s("display_title"), s("title"), s("started"))
}

func (v view) name() string { return meetingName(v.DisplayTitle, v.Title, v.Started) }

// stageWords is a stage as the step it does.
func stageWords(stage string) string {
	switch stage {
	case "pull":
		return "取回录音文件"
	case "asr":
		return "转写"
	case "names":
		return "校正人名"
	case "align":
		return "对齐飞书妙记"
	case "ingest":
		return "写进 wiki"
	}
	return stage
}

// failureWhy is the failure in plain words: the ingest's own reason when it
// gave one, else that the step went wrong.
func failureWhy(err error, stage string) string {
	var ie *IngestError
	if errors.As(err, &ie) {
		switch ie.Reason {
		case "annex":
			return "录音没能备份到存储。"
		case "gates":
			return "写进 wiki 前的检查没有通过。"
		case "budget":
			return "整理这场会议的模型用量超过了一次运行的上限。"
		case "claude":
			return "整理这场会议的模型没有给出结果。"
		case "git", "push", "merge", "commit":
			return "把整理好的页面提交到 wiki 时 git 出错了。"
		}
		return "整理这场会议的程序出错了。"
	}
	return fmt.Sprintf("「%s」这一步出错了。", stageWords(stage))
}

// failedLine: the record failed for good, after retries tries again on its
// own (none when Backoff is empty). It goes to whoever repairs the drain
// (Alert): where the details are, and the page's Retry once it is fixed.
func (d *Drain) failedLine(v view, stage string, err error, retries int) string {
	head := "不会自动重试。"
	if retries > 0 {
		head = fmt.Sprintf("已经自动重试了 %d 次，都没成功，不再重试。", retries)
	}
	host, _, _ := strings.Cut(d.By, ":")
	where := "这场会议"
	if d.Page != "" {
		where = fmt.Sprintf(`<a href="%s">会议页面上的这场会议</a>`, html.EscapeString(d.Page+"#/m/"+v.ID))
	}
	return fmt.Sprintf("<b>%s没有处理完：停在「%s」这一步，%s</b>\n原因：%s\n详情在 %s 的 megameet-drain 日志里，找 <code>rec.%s</code>。修好后在%s点 Retry 重跑。",
		v.name(), stageWords(stage), head, failureWhy(err, stage), html.EscapeString(host), html.EscapeString(v.ID), where)
}

// importedLine: several old meetings went into the wiki in one tick (a
// re-import), one post for all of them; asks of them had questions for him.
func importedLine(names []string, asks int) string {
	const most = 30
	var b strings.Builder
	fmt.Fprintf(&b, "<b>%d 场以前的会议重新写进了 wiki。</b>", len(names))
	for i, n := range names {
		if i == most {
			fmt.Fprintf(&b, "\n还有 %d 场。", len(names)-most)
			break
		}
		b.WriteString("\n" + n)
	}
	if asks > 0 {
		fmt.Fprintf(&b, "\n其中 %d 场有要你回答的问题，这次没有逐条发给你。", asks)
	} else {
		b.WriteString("\n没有要问你的。")
	}
	return b.String()
}

func namesLine(name string) string {
	return fmt.Sprintf("<b>%s的人名这次没有校正</b>，文字保持原样，其余照常处理。不会马上重试：这场会议下次再被处理时（比如在会议页面点 Re-ingest）会再校正。", name)
}

func summaryLine(name string) string {
	return fmt.Sprintf("<b>%s没有生成标题和摘要</b>，其余照常处理。不会自动补上。", name)
}

func stuckLine(name, stage string, for_ time.Duration) string {
	return fmt.Sprintf("<b>%s在「%s」这一步已经 %s没有进展。</b>它还在跑，程序不会自己停下它；你不用做什么，这一步失败时会另发一条。",
		name, stageWords(stage), minutesWords(for_))
}

func peopleLine(name string, after time.Duration) string {
	return fmt.Sprintf("<b>%s里叫出名字的发言人，这次没能对应到人物页。</b>%s后自动再试，你不用做什么。", name, minutesWords(after))
}

func backupLine(name, assets string) string {
	return fmt.Sprintf("<b>%s已经写进 wiki，但它的记录备份没有存进 %s。</b>会议本身不受影响；备份不会自动补上。", name, html.EscapeString(assets))
}

// minutesWords is a duration as 20 分钟 or 1 小时.
func minutesWords(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%d 秒", int(d/time.Second))
	}
	if d >= time.Hour && d%time.Hour == 0 {
		return fmt.Sprintf("%d 小时", int(d/time.Hour))
	}
	return fmt.Sprintf("%d 分钟", int(d.Round(time.Minute)/time.Minute))
}
