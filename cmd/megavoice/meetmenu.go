package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/caoer/mega-asr/internal/app"
	"github.com/caoer/mega-asr/internal/audio"
	"github.com/caoer/mega-asr/internal/l10n"
	"github.com/caoer/mega-asr/internal/refine"
)

// The meeting menu: MegaVoice's menu bar item drives megameet serve over
// its control socket, the same commands the megameet CLI sends. This file
// is the view — what the bar and the menu show for a state; meetmenu_darwin.go
// polls megameet and renders it.

// meetingsPage is the page where every meeting record is listed:
// meeting.page.url's /a/<meeting.page.slug>/; "" when the slug is unset.
func meetingsPage(p app.MeetingPageConfig) string {
	if p.Slug == "" {
		return ""
	}
	return strings.TrimSuffix(p.URL, "/") + "/a/" + p.Slug + "/"
}

// meetStatus is the part of megameet's `status` answer the menu reads.
type meetStatus struct {
	Recording bool `json:"recording"`
	Current   *struct {
		ID      string
		Title   string
		Started time.Time
	} `json:"current"`
	Seconds float64  `json:"seconds"`
	Mic     *meetMic `json:"mic"`
}

type meetMic struct {
	Device    string    `json:"device"`
	LevelDBFS float64   `json:"level_dbfs"`
	Silent    bool      `json:"silent"`
	Since     time.Time `json:"since"`
	Warning   string    `json:"warning"`
}

// meetLast is megameet's `last` answer.
type meetLast struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Started   time.Time `json:"started"`
	DurationS float64   `json:"duration_s"`
	Error     string    `json:"error"`
	Upload    string    `json:"upload"`
	State     string    `json:"state"`
	Stage     string    `json:"stage"`
	RecError  string    `json:"rec_error"`
	Wiki      *struct {
		Page string `json:"page"`
	} `json:"wiki"`
	WikiOpen  string `json:"wiki_open"`
	PageError string `json:"page_error"`
	Deleted   bool   `json:"deleted"`
}

// meetState is everything the menu shows.
type meetState struct {
	Down    string // megameet serve does not answer: why
	Status  meetStatus
	Last    *meetLast
	Inputs  []audio.Input
	MicPick string // meeting.capture.mic: a UID or "default"
	Page    string // the meetings page (meetingsPage); "" offers none
	Busy    string // a start or stop in flight
	Note    string // the last action's failure
	Voice   voiceState
}

// actKind is what a clickable row does.
type actKind int

const (
	actStart actKind = iota + 1
	actStop
	actMic // arg: the UID, or "default"
	actOpen
	actSet       // key = arg, a TOML value, through megavoice config set
	actRun       // run argv and show its output under the title arg
	actExec      // run argv, no output (open, restart)
	actLast      // transcribe the newest take again
	actCapture   // sets, in order, through megavoice config set: an Input pick
	actAddRemote // ask for a mic server's host, then pair: over ssh, else by PIN
	actForget    // arg: the remote mic to forget
	actPair      // pair a found box: arg its host:port, key its ssh Host ("" by PIN)
	actTake      // arg stop or cancel, key the take: the recording dictation take, from the menu
	actExit      // arg restart or quit, ending a recording take first as offered
	actEdit      // arg: a file to open in the text editor, written empty (a prompt: the built-in) when absent
	actModel     // ask for refine.model, arg its value now, then set it
	actKey       // Set API Key…: ask for the model step's key and keep it once a test call passes
	actWeChat    // open the side window
)

type act struct {
	kind actKind
	arg  string
	key  string
	argv []string    // argv[0] "megavoice" is this app's own binary
	sets [][2]string // actCapture: key, TOML value
}

type row struct {
	title                       string
	key                         string // ⌘ key equivalent
	color                       string // "", "red", "orange", "label"
	enabled, checked, mono, sep bool
	indent                      int
	act                         *act
	sub                         []row
}

type barLook struct{ symbol, tint, title string }

func clock(d time.Duration) string {
	s := int(d.Seconds())
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// bar is the menu bar look: a waveform when idle, beside it the count of
// undelivered dictation takes when there are any; a red light and the
// elapsed time while a meeting records, orange with a warning sign while the
// mic is digital silence.
func (st meetState) bar() barLook {
	s := st.Status
	idle := barLook{symbol: "waveform"}
	if n := st.Voice.Undelivered; n > 0 {
		idle.title = strconv.Itoa(n)
	}
	switch {
	case st.Down != "":
		return idle
	case !s.Recording:
		return idle
	case s.Mic != nil && s.Mic.Silent:
		return barLook{"exclamationmark.triangle.fill", "orange", clock(secs(s.Seconds))}
	}
	return barLook{"record.circle.fill", "red", clock(secs(s.Seconds))}
}

// span is a duration in words: "5 s", "12 min 36 s", "1 h 2 min".
func span(d time.Duration) string {
	s := int(d.Seconds())
	switch {
	case s >= 3600:
		return fmt.Sprintf("%d h %d min", s/3600, s/60%60)
	case s >= 60:
		return fmt.Sprintf("%d min %d s", s/60, s%60)
	}
	return fmt.Sprintf("%d s", s)
}

func secs(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

const meterCells = 20

// meter draws a level from -60 dBFS (no filled segment) to 0 (all filled).
func meter(db float64) string {
	n := int(math.Round((db + 60) / 60 * meterCells))
	n = min(max(n, 0), meterCells)
	txt := "no signal"
	if db > -119 {
		txt = fmt.Sprintf("%.0f dBFS", db)
	}
	return strings.Repeat("▰", n) + strings.Repeat("▱", meterCells-n) + "  " + txt
}

// rows are the whole menu: the meeting's, then dictation's. A staging build
// ships no MegaMeet, so its menu is dictation's alone.
func (st meetState) rows() []row {
	if st.Voice.Staging {
		return st.Voice.rows()
	}
	return append(append(st.meetRows(), row{sep: true}), st.Voice.rows()...)
}

func (st meetState) meetRows() []row {
	var rs []row
	info := func(t string, indent int) { rs = append(rs, row{title: t, indent: indent}) }
	sep := func() { rs = append(rs, row{sep: true}) }
	s := st.Status
	switch {
	case st.Down != "":
		info("MegaMeet is not running", 0)
		info(st.Down, 1)
	case s.Recording:
		title := "untitled"
		if s.Current != nil && s.Current.Title != "" {
			title = s.Current.Title
		}
		rs = append(rs, row{title: fmt.Sprintf("● Recording %s — %s", clock(secs(s.Seconds)), title), color: "red"})
		rs = append(rs, row{title: "Stop Meeting", enabled: st.Busy == "", act: &act{kind: actStop}})
	default:
		rs = append(rs, row{title: "Start Meeting…", enabled: st.Busy == "", act: &act{kind: actStart}})
	}
	if st.Busy != "" {
		info(st.Busy, 1)
	}
	if st.Note != "" {
		rs = append(rs, row{title: "⚠︎ " + st.Note, indent: 1, color: "orange"})
	}
	if st.Down == "" {
		sep()
		rs = append(rs, st.micRows()...)
	}
	sep()
	rs = append(rs, st.lastRows()...)
	if st.Page != "" {
		rs = append(rs, row{title: "Open Meetings Page", enabled: true, act: &act{kind: actOpen, arg: st.Page}})
	}
	return rs
}

// micRows: the mic in use and its level while recording, else the one the
// next start takes; and the picker.
func (st meetState) micRows() []row {
	var rs []row
	if m := st.Status.Mic; st.Status.Recording && m != nil {
		rs = append(rs, row{title: "Mic: " + m.Device})
		rs = append(rs, row{title: meter(m.LevelDBFS), mono: true, indent: 1, color: "label"})
		if m.Silent {
			rs = append(rs, row{title: fmt.Sprintf("⚠︎ No audio from this mic for %s", span(time.Since(m.Since))), indent: 1, color: "orange"})
			rs = append(rs, row{title: "Another mic takes effect at the next start", indent: 1, color: "orange"})
		}
	} else {
		rs = append(rs, row{title: "Mic: " + st.micName()})
	}
	sub := []row{}
	def := "System default"
	for _, in := range st.Inputs {
		if in.Default {
			def += " (" + in.Name + ")"
		}
	}
	sub = append(sub, row{title: def, enabled: true, checked: st.MicPick == "default", act: &act{kind: actMic, arg: "default"}})
	sub = append(sub, row{sep: true})
	found := st.MicPick == "default"
	for _, in := range st.Inputs {
		on := in.UID == st.MicPick
		found = found || on
		sub = append(sub, row{title: in.Name, enabled: true, checked: on, act: &act{kind: actMic, arg: in.UID}})
	}
	if !found {
		sub = append(sub, row{title: "(not connected) " + st.MicPick, checked: true})
	}
	if st.Status.Recording {
		sub = append(sub, row{sep: true}, row{title: "A new pick applies at the next start"})
	}
	rs = append(rs, row{title: "Microphone", enabled: true, sub: sub})
	return rs
}

// micName is the input the next start records.
func (st meetState) micName() string {
	for _, in := range st.Inputs {
		if in.UID == st.MicPick || (st.MicPick == "default" && in.Default) {
			return in.Name
		}
	}
	if st.MicPick == "default" {
		return "system default"
	}
	return st.MicPick + " (not connected)"
}

var stateText = map[string]string{
	"uploading":  "uploading",
	"uploaded":   "uploaded — waiting for the server",
	"processing": "processing",
	"aligned":    "transcribed — waiting for the wiki",
	"ingested":   "in the wiki",
	"failed":     "failed",
}

func (st meetState) lastRows() []row {
	l := st.Last
	if l == nil {
		return []row{{title: "No meeting recorded on this Mac yet"}}
	}
	name := l.Title
	if name == "" {
		name = l.ID
	}
	rs := []row{{title: fmt.Sprintf("Last: %s — %s, %s", name, l.Started.Local().Format("Jan 2 15:04"), clock(secs(l.DurationS)))}}
	add := func(t string) { rs = append(rs, row{title: t, indent: 1}) }
	if l.Error != "" {
		add("recording ended with: " + trim(l.Error, 70))
	}
	switch {
	case l.State != "":
		t := stateText[l.State]
		if t == "" {
			t = l.State
		}
		if l.State == "processing" && l.Stage != "" {
			t += " (" + l.Stage + ")"
		}
		if l.State == "failed" && l.RecError != "" {
			t += ": " + trim(l.RecError, 70)
		}
		add(t)
	case l.Upload != "":
		add("upload: " + trim(l.Upload, 70))
	case l.Deleted:
		add("deleted from the meetings page")
	case l.PageError != "":
		add("page: " + trim(l.PageError, 70))
	default:
		add("not on the meetings page")
	}
	if w := l.Wiki; w != nil && w.Page != "" {
		label := strings.TrimSuffix(w.Page[strings.LastIndex(w.Page, "/")+1:], ".md")
		r := row{title: "Wiki: " + label, indent: 1}
		if l.WikiOpen != "" {
			r.enabled, r.act = true, &act{kind: actOpen, arg: l.WikiOpen}
		}
		rs = append(rs, r)
	}
	return rs
}

// menuConfig is the config the menu shows and its pickers start from, and
// why the file does not load ("" when it does). flag is --config as given:
// with none, an absent default file is no problem — the defaults run, as
// they do for serve — while a named file must exist.
func menuConfig(flag string) (app.Loaded, string) {
	l, err := load(app.LoadOpts{Path: flag})
	if err != nil {
		return l, err.Error()
	}
	return l, ""
}

func trim(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// voiceState is dictation's settings and checks: the values serve runs
// with, the config file's (what a restart runs with), and what can be
// picked.
type voiceState struct {
	Running, File voiceSettings
	FileErr       string   // the config file does not load: why
	Models        []model  // fine-tune exports asr.funasr.llm can name
	Logs          []string // log files that exist
	Hotwords      string
	Corrections   string
	Store         string            // store.data: the takes
	Check         string            // the check in flight
	Note          string            // the last setting's or action's failure
	Compare       compareSettings   // the file's: read at every take
	Takes         string            // the Takes page's URL; "" while this process holds no listener
	TakesNote     string            // why its row is greyed
	Phone         string            // the iPhone pairing page's URL; "" while this process holds no listener
	Undelivered   int               // takes undelivered and not seen: the bar's count
	Capture       app.CaptureConfig // the file's: read at every take
	Inputs        []inputView       // this Mac's inputs
	Remotes       []remoteView      // the paired remote mics
	Found         []foundView       // the boxes Add Remote Mic… offers
	Scanning      bool              // a search for them is running
	FoundNote     string            // why the network was not searched
	Take          voiceTake         // the dictation take recording now
	Release       string            // a staging build's update or model-download line
	Staging       bool              // the build friends install: the menu offers 检查更新 and leaves out compare, hotwords, corrections and checks
	NoFeed        bool              // a channel build with no release feed (a test channel): no 检查更新
	Update        []string          // update.command: a dev build's 检查更新, its installer's command; empty offers none
	Refine        refineSettings    // the file's: read at every take
	WeChat        bool              // wechat.on, the file's: the menu's switch applies it at once
}

// refineSettings is the model step as the config file reads.
type refineSettings struct {
	On       bool
	Mode     string
	Model    string
	Effort   string
	Keyed    bool // refine.provider names a provider table: the step can be switched on
	Context  app.RefineContextConfig
	Modes    []string // the modes refine.mode can name: fix-words, then the text modes
	Prompt   string   // the mode's prompt file
	Glossary string   // glossary.txt
	Reach    string   // how much of the glossary a call carries (app.RefineConfig.GlossaryReach)
	ReachSet string   // refine.glossary as the file has it; "" goes by the mode
}

// named is a config value and its name in the menu.
type named struct {
	key   string
	label l10n.Pair
}

// modeLabel is how the menu names a mode in a title: fix-words alone, a
// text mode after the usage it is.
func modeLabel(mode string) string {
	if refine.OutputOf(mode) == refine.EditList {
		return refine.ModeName(mode)
	}
	return l10n.T("Model Writes", "模型写") + " · " + refine.ModeName(mode)
}

// refineReaches are refine.glossary's values as the menu names them.
var refineReaches = []named{
	{"all", l10n.Pair{"All", "全部"}},
	{"matching", l10n.Pair{"Near Ones Only", "只带读音相近的"}},
	{"none", l10n.Pair{"None (the About Me line still goes)", "不带（「关于我」照发）"}},
}

// refineModels are the models the menu offers; Other… takes any id.
var refineModels = []string{"claude-haiku-5-5", "claude-sonnet-5-5", "claude-opus-5-5"}

// refineEfforts are refine.effort's values as the menu names them.
var refineEfforts = []named{
	{"off", l10n.Pair{"Off (No Thinking)", "关（不思考）"}},
	{"low", l10n.Pair{"Low", "低"}},
	{"medium", l10n.Pair{"Medium", "中"}},
	{"high", l10n.Pair{"High", "高"}},
}

func pairLabel(ps []named, k string) string {
	for _, p := range ps {
		if p.key == k {
			return p.label.String()
		}
	}
	return k
}

// refineRow is the model step's submenu: each item writes its key, and the
// next take reads it.
func (v voiceState) refineRow() row {
	r, ok := v.Refine, v.FileErr == ""
	pick := func(title string, on bool, key, val string) row {
		return row{title: title, enabled: ok, checked: on, act: &act{kind: actSet, key: key, arg: val}}
	}
	toggle := func(title string, on bool, key string) row { return pick(title, on, key, strconv.FormatBool(!on)) }
	colon := l10n.T(": ", "：")

	modes := []row{pick(refine.ModeName(refine.FixWords), r.Mode == refine.FixWords, "refine.mode", strconv.Quote(refine.FixWords)),
		{title: l10n.T("the glossary is shown; only mis-heard words change", "把词表给模型看，只改听错的词")},
		{sep: true},
		{title: l10n.T("Model Writes: the model's text goes on screen", "模型写：模型写的字直接上屏")}}
	picked := func(m string) bool { return strings.EqualFold(m, r.Mode) } // one prompt file on the Mac's disk
	for _, m := range r.Modes {
		if m != refine.FixWords {
			modes = append(modes, pick(refine.ModeName(m), picked(m), "refine.mode", strconv.Quote(m)))
		}
	}
	if refine.OutputOf(r.Mode) == refine.FullText && !slices.ContainsFunc(r.Modes, picked) { // its prompt file is gone: a take is held until it is back
		modes = append(modes, row{title: r.Mode, checked: true})
	}
	modes = append(modes, row{sep: true},
		row{title: l10n.T("held only when the answer is blank", "回答是空白的才不上屏")},
		row{title: l10n.T("a file added to modes.d is one more mode", "在 modes.d 里加一份提示词，这里就多一个")},
		row{title: l10n.T("Translate's language is in its prompt", "翻译成哪种语言写在它的提示词里")})

	var models []row
	for _, m := range refineModels {
		models = append(models, pick(m, m == r.Model, "refine.model", strconv.Quote(m)))
	}
	if r.Model != "" && !slices.Contains(refineModels, r.Model) {
		models = append(models, row{title: r.Model, checked: true})
	}
	models = append(models, row{sep: true}, row{title: l10n.T("Other…", "其他…"), enabled: ok, act: &act{kind: actModel, arg: r.Model}})

	var efforts []row
	for _, e := range refineEfforts {
		efforts = append(efforts, pick(e.label.String(), e.key == r.Effort, "refine.effort", strconv.Quote(e.key)))
	}

	// the sources this build reads: the four text sources, then the screen
	c := r.Context
	ctx := []row{
		toggle(l10n.T("App and Window Title", "应用和窗口标题"), c.App, "refine.context.app"),
		toggle(l10n.T("Text of the Field", "输入框里的文字"), c.Field, "refine.context.field"),
		toggle(l10n.T("Terminal Pane (herdr)", "终端窗格（herdr）"), c.Pane, "refine.context.pane"),
		toggle(l10n.T("Clipboard", "剪贴板"), c.Clipboard, "refine.context.clipboard"),
		{sep: true},
		pick(l10n.T("Screen: Off", "屏幕：不发"), c.Screen == "off", "refine.context.screen", `"off"`),
		pick(l10n.T("Screen: Its Text (OCR)", "屏幕：识别出的文字"), c.Screen == "ocr", "refine.context.screen", `"ocr"`),
		pick(l10n.T("Screen: Image", "屏幕：截图"), c.Screen == "image", "refine.context.screen", `"image"`),
	}

	on := row{title: l10n.T("On", "开启"), enabled: ok && (r.Keyed || r.On), checked: r.On, act: &act{kind: actSet, key: "refine.on", arg: strconv.FormatBool(!r.On)}}
	sub := []row{on}
	if !r.Keyed {
		sub = append(sub, row{title: l10n.T("Set API Key… first", "先设置 API Key…"), indent: 1})
	}
	sub = append(sub, row{sep: true},
		row{title: l10n.T("Mode", "模式") + colon + modeLabel(r.Mode), enabled: true, sub: modes},
		row{title: l10n.T("Model", "模型") + colon + r.Model, enabled: true, sub: models},
		row{title: l10n.T("Effort", "思考") + colon + pairLabel(refineEfforts, r.Effort), enabled: true, sub: efforts},
		row{title: l10n.T("Context", "上下文"), enabled: true, sub: ctx},
		row{sep: true},
		// a path is "" when the config never loaded in this process: nothing to open
		row{title: l10n.T("Edit Prompt…", "编辑提示词…"), enabled: r.Prompt != "", act: &act{kind: actEdit, arg: r.Prompt}},
		row{title: l10n.T("Glossary", "词表") + colon + pairLabel(refineReaches, r.Reach), enabled: true, sub: r.glossaryRows(pick)},
		row{title: l10n.T("Set API Key…", "设置 API Key…"), enabled: ok, act: &act{kind: actKey}},
		row{sep: true},
		row{title: l10n.T("Applies at the next take", "下一条录音起生效")},
	)
	state := l10n.T("Off", "关")
	if r.On {
		state = modeLabel(r.Mode)
	}
	return row{title: l10n.T("Model Step", "模型纠错") + colon + state, enabled: true, sub: sub}
}

// glossaryRows are the Glossary submenu: how much of it a call carries,
// by the mode (refine.glossary unset) or fixed, then its file.
func (r refineSettings) glossaryRows(pick func(title string, on bool, key, val string) row) []row {
	rows := []row{pick(l10n.T("By Mode: All for Fix Mis-heard Words, Near Ones for the Others", "按模式：纠正听错的词带全部，其他模式只带读音相近的"),
		r.ReachSet == "", "refine.glossary", `""`), {sep: true}}
	for _, g := range refineReaches {
		rows = append(rows, pick(g.label.String(), g.key == r.ReachSet, "refine.glossary", strconv.Quote(g.key)))
	}
	return append(rows, row{sep: true},
		row{title: l10n.T("Edit Glossary…", "编辑词表…"), enabled: r.Glossary != "", act: &act{kind: actEdit, arg: r.Glossary}})
}

// refineOf is the menu's view of [refine], the mode's prompt and the
// glossary beside the config.
func refineOf(r app.RefineConfig) refineSettings {
	_, keyed := r.Providers[r.Provider]
	return refineSettings{On: r.On, Mode: r.Mode, Model: r.Model, Effort: r.Effort, Keyed: keyed, Context: r.Context,
		Modes: app.RefineModeNames(), Prompt: r.PromptPath(), Glossary: app.GlossaryPath(), Reach: r.GlossaryReach(), ReachSet: r.Glossary}
}

// voiceTake is the dictation take recording now, if one does.
type voiceTake struct {
	ID           string // its id, which the menu's stop and cancel name
	Recording    bool
	Elapsed      time.Duration
	Stream       bool   // an iPhone keyboard streams it: only the keyboard ends it
	Device       string // the recording take's main microphone
	BackupDevice string // the recording take's live backup microphone
	NoSignal     bool   // the main microphone is delivering digital silence
}

type voiceSettings struct {
	TapKey   string
	WholeMax time.Duration
	LLM      string // "" is the root's base model
	Engine   string // asr.engine
}

type compareSettings struct {
	On      bool
	Engines []string
}

// engines are asr.engine's values as the menu names them.
var engines = []struct {
	key   string
	label l10n.Pair
}{{"funasr", l10n.Pair{"Fun-ASR (local)", "Fun-ASR（本地）"}}, {"doubao", l10n.Pair{"Doubao 2.0 (cloud)", "豆包 2.0（云端）"}},
	{"openai", l10n.Pair{"OpenAI (cloud)", "OpenAI（云端）"}}}

func engineLabel(k string) string {
	for _, e := range engines {
		if e.key == k {
			return e.label.String()
		}
	}
	return k
}

// tomlList is a TOML array of strings.
func tomlList(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = strconv.Quote(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

type model struct{ Name, Path string }

// tapKeys are mac.LookupTapKey's names, with their menu label and their
// name in the resend hotkey's hint on a flash.
var tapKeys = []struct {
	key          string
	label, chord l10n.Pair
}{
	{"right_shift", l10n.Pair{"Right Shift", "右 Shift"}, l10n.Pair{"右Shift", "Right Shift"}},
	{"right_option", l10n.Pair{"Right Option", "右 Option"}, l10n.Pair{"右Option", "Right Option"}},
}

var wholeMaxes = []time.Duration{0, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute}

func afterRestart() string {
	return l10n.F("Applies after Restart %s", "重启 %s 后生效", app.Name())
}

func keyLabel(k string) string {
	for _, t := range tapKeys {
		if t.key == k {
			return t.label.String()
		}
	}
	return k
}

// chordKey is the tap key k's name in the hotkey's hint: 右Option for the
// default Right Option.
func chordKey(k string) string {
	for _, t := range tapKeys {
		if t.key == k {
			return t.chord.String()
		}
	}
	return ""
}

func wholeLabel(d time.Duration) string {
	if d == 0 {
		return l10n.T("none, every take streams", "不整段，每条都边说边识别")
	}
	s := strings.Replace(span(d), " 0 s", "", 1)
	return l10n.T("up to "+s, "最长 "+strings.NewReplacer(" min", " 分钟", " s", " 秒").Replace(s))
}

func (v voiceState) modelLabel(llm string) string {
	if llm == "" {
		return l10n.T("Base", "基础")
	}
	for _, m := range v.Models {
		if m.Path == llm {
			return m.Name
		}
	}
	return filepath.Base(filepath.Dir(llm)) + "/" + filepath.Base(llm)
}

// setting is one restart-scoped setting's submenu: its title names the
// file's value, and "(after restart)" while serve still runs another.
func setting(name, file, running string, sub []row) row {
	title := name + l10n.T(": ", "：") + file
	if file != running {
		title += l10n.T(" (after restart)", "（重启后）")
	}
	sub = append(sub, row{sep: true}, row{title: afterRestart()})
	return row{title: title, enabled: true, sub: sub}
}

func (v voiceState) rows() []row {
	rs := []row{{title: l10n.T("Dictation", "听写")}}
	switch {
	case v.Take.Recording && v.Take.Stream:
		rs = append(rs, row{title: l10n.T("● iPhone 键盘录音中 ", "● iPhone keyboard recording ") + clock(v.Take.Elapsed), color: "red"})
	case v.Take.Recording:
		recTitle := l10n.T("● 录音中 ", "● Recording ") + clock(v.Take.Elapsed)
		recColor := "red"
		switch {
		case v.Take.NoSignal && v.Take.BackupDevice != "":
			recTitle += l10n.F(" · 备用 %s", " · backup %s", v.Take.BackupDevice)
			recColor = "orange"
		case v.Take.NoSignal && v.Take.Device != "":
			recTitle += l10n.F(" · %s（无信号）", " · %s (no signal)", v.Take.Device)
			recColor = "orange"
		case v.Take.Device != "":
			recTitle += " · " + v.Take.Device
		}
		rs = append(rs,
			row{title: recTitle, color: recColor},
			row{title: l10n.T("停止并粘贴", "Stop and Paste"), enabled: true, act: &act{kind: actTake, arg: "stop", key: v.Take.ID}},
			row{title: l10n.T("取消录音", "Cancel Recording"), enabled: true, act: &act{kind: actTake, arg: "cancel", key: v.Take.ID}},
		)
	}
	if v.Release != "" {
		rs = append(rs, row{title: v.Release, color: "label"})
	}
	rs = append(rs, v.takesRow())
	if v.TakesNote != "" {
		rs = append(rs, row{title: "⚠︎ " + trim(v.TakesNote, 90), indent: 1, color: "orange"})
	}
	rs = append(rs, row{title: l10n.T("iPhone 遥控…", "iPhone Remote…"), enabled: v.Phone != "", act: &act{kind: actOpen, arg: v.Phone}})
	f, r := v.File, v.Running
	if v.FileErr != "" {
		rs = append(rs, row{title: "⚠︎ " + trim(v.FileErr, 90), indent: 1, color: "orange"})
		f = r
	}
	rs = append(rs, v.inputRows())
	pick := func(title string, on bool, key, val string) row {
		return row{title: title, enabled: v.FileErr == "", checked: on, act: &act{kind: actSet, key: key, arg: val}}
	}

	var keys []row
	for _, t := range tapKeys {
		keys = append(keys, pick(keyLabel(t.key), t.key == f.TapKey, "tap.key", strconv.Quote(t.key)))
	}
	rs = append(rs, setting(l10n.T("Key", "按键"), keyLabel(f.TapKey), keyLabel(r.TapKey), keys))

	var whole []row
	found := false
	for _, d := range wholeMaxes {
		found = found || d == f.WholeMax
		whole = append(whole, pick(capital(wholeLabel(d)), d == f.WholeMax, "take.whole_max", strconv.Quote(app.Duration(d).String())))
	}
	if !found {
		whole = append(whole, row{title: capital(wholeLabel(f.WholeMax)), checked: true})
	}
	whole = append(whole, row{sep: true}, row{title: l10n.T("A take this long or shorter is decoded whole at stop;", "不超过这个长度的录音，结束时整段识别；")}, row{title: l10n.T("a longer one streams in chunks while you speak", "更长的边说边分段识别")})
	rs = append(rs, setting(l10n.T("Decode whole", "整段识别"), wholeLabel(f.WholeMax), wholeLabel(r.WholeMax), whole))

	var models []row
	found = f.LLM == ""
	for _, m := range v.Models {
		found = found || m.Path == f.LLM
		models = append(models, pick(m.Name, m.Path == f.LLM, "asr.funasr.llm", strconv.Quote(m.Path)))
	}
	if !found {
		models = append(models, pick(v.modelLabel(f.LLM), true, "asr.funasr.llm", strconv.Quote(f.LLM)))
	}
	if len(models) > 0 {
		models = append([]row{{sep: true}}, models...)
	}
	models = append([]row{pick(l10n.T("Base", "基础"), f.LLM == "", "asr.funasr.llm", `""`)}, models...)
	if !v.Staging {
		models = append(models, row{sep: true}, row{title: "Checks › Transcribe and Script Check use it at once"})
	}
	rs = append(rs, setting(l10n.T("Model", "模型"), v.modelLabel(f.LLM), v.modelLabel(r.LLM), models))

	var engs []row
	for _, e := range engines {
		engs = append(engs, pick(engineLabel(e.key), e.key == f.Engine, "asr.engine", strconv.Quote(e.key)))
	}
	engs = append(engs, row{sep: true}, row{title: l10n.T("Doubao streams each take as you speak; OpenAI hears it at the stop;", "豆包边说边识别，OpenAI 停下后识别；")}, row{title: l10n.T("Fun-ASR stands in when they fail (offline)", "它们出错时（离线）由 Fun-ASR 接替")})
	rs = append(rs, setting(l10n.T("Engine", "引擎"), engineLabel(f.Engine), engineLabel(r.Engine), engs))
	rs = append(rs, v.refineRow())
	rs = append(rs,
		row{title: l10n.T("WeChat Recognition", "微信识别"), enabled: v.FileErr == "", checked: v.WeChat, act: &act{kind: actSet, key: "wechat.on", arg: strconv.FormatBool(!v.WeChat)}},
		row{title: l10n.T("WeChat Recognition Window…", "微信识别窗口…"), enabled: true, act: &act{kind: actWeChat}},
	)
	if !v.Staging {
		rs = append(rs, v.compareRows(r.Engine)...)
		rs = append(rs,
			row{title: "Edit Hotwords…", enabled: true, act: &act{kind: actExec, argv: []string{"open", "-t", v.Hotwords}}},
			row{title: "Edit Corrections…", enabled: true, act: &act{kind: actExec, argv: []string{"open", "-t", v.Corrections}}},
			row{title: "Edits apply at the next take", indent: 1},
		)
	}
	restart := l10n.F("Restart %s", "重启 %s", app.Name())
	if f != r {
		restart = l10n.F("Restart %s to Apply the Changes", "重启 %s 以应用更改", app.Name())
	}
	rs = append(rs, row{title: restart, enabled: true, act: &act{kind: actExit, arg: "restart"}})
	if !v.Staging {
		rs = append(rs, row{sep: true}, v.checks())
	}
	if v.Check != "" {
		rs = append(rs, row{title: v.Check + "…", indent: 1})
	}
	if v.Note != "" {
		rs = append(rs, row{title: "⚠︎ " + v.Note, indent: 1, color: "orange"})
	}
	if update := v.updateArgv(); update != nil {
		rs = append(rs, row{sep: true}, row{title: l10n.T("检查更新…", "Check for Updates…"), enabled: true, act: &act{kind: actExec, argv: update}})
	}
	rs = append(rs, row{sep: true}, row{title: l10n.F("Quit %s", "退出 %s", app.Name()), key: "q", enabled: true, act: &act{kind: actExit, arg: "quit"}})
	return rs
}

// updateArgv is what 检查更新… runs: a staging build checks its release feed,
// a dev build runs the update.command its installer set; nil offers no row.
func (v voiceState) updateArgv() []string {
	if v.Staging && !v.NoFeed {
		return []string{"megavoice", "update"}
	}
	if len(v.Update) > 0 {
		return v.Update
	}
	return nil
}

// takesRow opens the Takes page and names the takes undelivered and not
// seen: 打开录音历史 · 2 条未送达.
func (v voiceState) takesRow() row {
	title := l10n.T("打开录音历史", "Open Recordings")
	if v.Undelivered > 0 {
		title += l10n.F(" · %d 条未送达", " · %d not delivered", v.Undelivered)
	}
	return row{title: title, enabled: v.Takes != "", act: &act{kind: actOpen, arg: v.Takes}}
}

// drainMax bounds how long a restart or quit chosen from the menu waits for
// what is in flight. A take's text normally arrives within seconds of its
// stop (Doubao's final answer within 10 s plus the queued audio at 8×; a
// whole decode of a one-minute take in a few seconds), so 30 s covers it with
// room; the ASR's own deadlines (60 s plus twice the clip) are what a hang
// looks like, and the person at the menu does not wait for those. Past it
// megavoice exits: the take's WAV and record are on disk, and the next start
// recovers a take without text.
const drainMax = 30 * time.Second

// offer is what Restart or Quit asks while a take records: each choice's
// button and how it ends the take ("" keeps it recording, and nothing exits).
type offer struct {
	title, info string
	choices     []offerChoice
}

type offerChoice struct{ label, end string }

// exitOffer is the offer for cmd while a take has recorded for elapsed;
// stream: an iPhone keyboard streams it, so the exit can only end it and
// send its text back to the phone (session.ViaExit stops, never cancels).
func exitOffer(cmd string, elapsed time.Duration, stream bool) offer {
	verb, ens := l10n.Pair{"重启", "Restart"}, "restarts"
	if cmd == "quit" {
		verb, ens = l10n.Pair{"退出", "Quit"}, "quits"
	}
	secs := int(drainMax.Seconds())
	o := offer{
		title: l10n.F("正在录音 %s", "Recording %s", clock(elapsed)),
		info: l10n.T(fmt.Sprintf("%[1]s前先结束这条录音。结束后最多再等 %[2]d 秒识别和送达，然后%[1]s；没送达的录音留在录音历史里。", verb[0], secs),
			fmt.Sprintf("End this recording first. %[3]s then waits up to %[2]d s for it to be transcribed and delivered, and %[1]s; a recording that isn't delivered stays in Recordings.", ens, secs, app.Name())),
		choices: []offerChoice{
			{l10n.T("停止并粘贴，然后"+verb[0], "Stop and Paste, then "+verb[1]), "paste"},
			{l10n.T("取消录音，然后"+verb[0], "Cancel Recording, then "+verb[1]), "cancel"},
			{l10n.T("继续录音", "Keep Recording"), ""},
		},
	}
	if stream {
		o.title = l10n.F("iPhone 键盘正在录音 %s", "iPhone keyboard recording %s", clock(elapsed))
		o.choices = []offerChoice{
			{l10n.T("结束 iPhone 键盘录音（文字送回手机），然后"+verb[0], "End the iPhone Keyboard Recording (Text Goes to the Phone), then "+verb[1]), "paste"},
			{l10n.T("继续录音", "Keep Recording"), ""},
		}
	}
	return o
}

// takeArgs are the control socket's args for a take row's stop or cancel:
// from the menu, for the take the row was drawn for.
func takeArgs(a act) map[string]string { return map[string]string{"via": "menu", "take": a.key} }

// exitArgs are the control socket's args for restart or quit from the menu,
// with the offer's choice and the take it was shown for when a take records;
// nil when the choice keeps the take recording. A menu exit never meets
// the refusal: with nothing recording it still ends in an exit once what is
// in flight is done.
func exitArgs(tk voiceTake, o offer, choice int) map[string]string {
	if !tk.Recording {
		return map[string]string{"end": "paste"}
	}
	if choice < 0 || choice >= len(o.choices) || o.choices[choice].end == "" {
		return nil
	}
	return map[string]string{"end": o.choices[choice].end, "take": tk.ID}
}

// compareRows: compare mode and its engines apply at the next take; the
// primary is the running engine, never run twice.
func (v voiceState) compareRows(primary string) []row {
	c, ok := v.Compare, v.FileErr == ""
	rs := []row{{title: "Compare Mode", enabled: ok, checked: c.On, act: &act{kind: actSet, key: "compare.on", arg: strconv.FormatBool(!c.On)}}}
	var sub []row
	for _, e := range engines {
		if e.key == primary {
			sub = append(sub, row{title: e.label.String() + " — primary", checked: true})
			continue
		}
		on := slices.Contains(c.Engines, e.key)
		var next []string
		for _, x := range engines {
			if x.key == e.key && !on || x.key != e.key && slices.Contains(c.Engines, x.key) {
				next = append(next, x.key)
			}
		}
		sub = append(sub, row{title: e.label.String(), enabled: ok, checked: on, act: &act{kind: actSet, key: "compare.engines", arg: tomlList(next)}})
	}
	sub = append(sub, row{sep: true}, row{title: "Each take also goes to the checked engines;"}, row{title: "the primary delivers as always"})
	return append(rs, row{title: "Compare Engines", enabled: true, sub: sub})
}

// checks runs the commands an agent would, and shows what they print.
func (v voiceState) checks() row {
	idle := v.Check == ""
	run := func(title string, argv ...string) row {
		return row{title: title, enabled: idle, act: &act{kind: actRun, arg: title, argv: argv}}
	}
	sub := []row{
		{title: "Transcribe Last Take Again", enabled: idle, act: &act{kind: actLast, arg: "Transcribe Last Take Again"}},
		run("Script Check", "megavoice", "script"),
		{sep: true},
		run(app.Name()+" Status", "megavoice", "status"),
		run("MegaMeet Status", "megameet", "status"),
	}
	if len(v.Logs) > 0 {
		sub = append(sub, row{sep: true})
	}
	for _, l := range v.Logs {
		sub = append(sub, row{title: "Open " + filepath.Base(l), enabled: true, act: &act{kind: actExec, argv: []string{"open", "-a", "Console", l}}})
	}
	return row{title: "Checks", enabled: true, sub: sub}
}

func capital(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[n:]
}

// touch makes path an empty file when it is absent, for Edit Glossary…
// to open; an existing file is left as it is.
func touch(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	return f.Close()
}

// lastTake is the newest finished take in dir: a WAV with its text beside
// it (a take still recording has none yet).
func lastTake(dir string) (string, error) {
	wavs, err := filepath.Glob(filepath.Join(dir, "*.wav"))
	if err != nil {
		return "", err
	}
	slices.Sort(wavs)
	for i := len(wavs) - 1; i >= 0; i-- {
		if _, err := os.Stat(strings.TrimSuffix(wavs[i], ".wav") + ".txt"); err == nil {
			return wavs[i], nil
		}
	}
	return "", fmt.Errorf("no take in %s", dir)
}
