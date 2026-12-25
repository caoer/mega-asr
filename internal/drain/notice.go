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
func failureWhy(err error, stage string, retries int) string {
	var ie *IngestError
	if errors.As(err, &ie) {
		switch ie.Reason {
		case "annex":
			if retries > 0 {
				return fmt.Sprintf("录音没能备份到存储，已经自动重试了 %d 次。", retries)
			}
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

// failedLine: the record failed and waits for a Retry on the page.
func (d *Drain) failedLine(v view, stage string, err error, retries int) string {
	act := "要重跑：在会议页面打开这场会议，点 Retry。"
	if d.Page != "" {
		act = fmt.Sprintf(`要重跑：打开 <a href="%s">会议页面上的这场会议</a>，点 Retry。`, html.EscapeString(d.Page+"#/m/"+v.ID))
	}
	return fmt.Sprintf("<b>%s没有处理完：停在「%s」这一步，不会自动重试。</b>\n%s\n原因：%s",
		v.name(), stageWords(stage), act, failureWhy(err, stage, retries))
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
