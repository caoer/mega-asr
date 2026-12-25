// Package app is the configuration megavoice and megameet share: one TOML
// file, its defaults, and the parts built from it. It builds on Linux; what
// only the Mac can check (the tap key) the caller passes in as a Check.
package app

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/caoer/mega-asr/internal/audio"
	"github.com/caoer/mega-asr/internal/names"
	"github.com/caoer/mega-asr/internal/refine"
	"github.com/caoer/mega-asr/internal/relay/auth"
)

// Config is every setting. Default holds the defaults; the config file,
// then --set flags, override them key by key.
type Config struct {
	Tap     TapConfig     `toml:"tap"`
	Capture CaptureConfig `toml:"capture"`
	Take    TakeConfig    `toml:"take"`
	ASR     ASRConfig     `toml:"asr"`
	// Postprocess is [post]; Post() builds its chain.
	Postprocess PostConfig    `toml:"post"`
	Deliver     DeliverConfig `toml:"deliver"`
	Keypad      KeypadConfig  `toml:"keypad"`
	Update      UpdateConfig  `toml:"update"`
	Store       StoreConfig   `toml:"store"`
	Compare     CompareConfig `toml:"compare"`
	Meeting     MeetingConfig `toml:"meeting"`
	Names       NamesConfig   `toml:"names"`
	Refine      RefineConfig  `toml:"refine"`
	// MicServer is the Linux build's `mic serve`: this host's input, served
	// to paired Macs.
	MicServer MicServerConfig `toml:"mic_server"`
	// Remote lets a paired iPhone (and the watch through it) start and stop
	// this Mac's takes.
	Remote RemoteConfig `toml:"remote"`
	// WeChat is WeChat recognition: while on, the WeChat window in front is
	// read about once a second for whom the chat is with and the user's own
	// lines in it.
	WeChat WeChatConfig `toml:"wechat"`
}

// WeChatConfig is [wechat]: chat recognition. Of WeChat's window in front
// it reads whom the chat is with and the messages; of another chat app's
// in wechat.AppOf's list, whom the chat is with and no message. What is
// read stays on this Mac, in the chat records, the takes' records and the
// side window: it never goes to the model step, a speech engine, the
// network or the logs.
type WeChatConfig struct {
	On bool `toml:"on"` // read the chat app's window in front; the menu's 微信识别 switch
	// KeepPartner keeps the partner's lines in the chat records beside the
	// user's own, as their context; off, they are dropped before anything
	// is written
	KeepPartner bool `toml:"keep_partner"`
}

// RemoteConfig is the phones' listener (internal/remote): off unless
// enabled, then TLS on listen, registered over Bonjour as
// _megavoice-ctl._tcp; a phone pairs by the QR code of menu › iPhone 遥控….
type RemoteConfig struct {
	Enabled bool        `toml:"enabled"`
	Listen  string      `toml:"listen"` // host:port; ":7867" is every interface
	State   string      `toml:"state"`  // the TLS key and the paired phones, in a 0700 directory
	Relay   RelayConfig `toml:"relay"`
}

// RelayConfig also reaches this Mac through the Mega Voice relay
// (relay/PROTOCOL.md), from any network: off unless enabled, then the Mac
// holds one link to its room at url. The two files hold the relay's
// provision and room-tag keys, 64 hex characters each, readable by this
// user alone.
type RelayConfig struct {
	Enabled      bool   `toml:"enabled"`
	URL          string `toml:"url"`           // https://host; no default
	ProvisionKey string `toml:"provision_key"` // the provision key's file
	RoomTagKey   string `toml:"room_tag_key"`  // the room-tag key's file
}

// Keys reads the relay's provision and room-tag keys from their files,
// refusing a file another user can read and anything but 64 hex
// characters.
func (r RelayConfig) Keys() (provision, roomTag []byte, err error) {
	if provision, err = relayKey(r.ProvisionKey); err != nil {
		return nil, nil, fmt.Errorf("provision_key: %w", err)
	}
	if roomTag, err = relayKey(r.RoomTagKey); err != nil {
		return nil, nil, fmt.Errorf("room_tag_key: %w", err)
	}
	return provision, roomTag, nil
}

func relayKey(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("empty")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is not a file of mode 0600", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k := auth.ParseSecret(string(b))
	if k == nil {
		return nil, fmt.Errorf("%s does not hold 64 lowercase hex characters", path)
	}
	return k, nil
}

// VoiceTables are megavoice's own tables, the ones its `config show` prints.
var VoiceTables = []string{"tap", "capture", "take", "asr", "post", "names", "refine", "deliver", "keypad", "update", "store", "compare", "remote"}

type TapConfig struct {
	Key    string   `toml:"key"`    // the modifier whose lone tap starts and stops a take
	Window Duration `toml:"window"` // longest press that is a tap
	Quiet  Duration `toml:"quiet"`  // no start this soon after another key press
}

// CaptureConfig is where dictation records from. local is an input device
// of this machine — on a Mac a Core Audio input, on Linux an ALSA PCM read
// by arecord; ssh is an ALSA device on another host, read by arecord over
// ssh; remote is a mic server paired with this Mac (`megavoice mic serve`
// on the other machine). Each source's keys are checked only while it is
// the source, so a file keeps the other's settings across a switch.
type CaptureConfig struct {
	Source     string `toml:"source"`      // local, ssh or remote
	Mic        string `toml:"mic"`         // local: an input's UID; "default" follows the system's input
	MicName    string `toml:"mic_name"`    // local: the pinned input's name, for when it is not connected; "" shows the UID
	MicChannel int    `toml:"mic_channel"` // local: 0 mixes every channel, n records channel n (Linux: of a six-channel USB array)
	// BluetoothWarm is how long a Mac's Bluetooth input stays open after a
	// take (local): a Bluetooth headset opened cold records silence for a
	// few seconds while it switches into call mode. 0 closes it at stop.
	BluetoothWarm Duration `toml:"bluetooth_warm"`
	// Backup is a Mac's second input, recorded beside the local one. A
	// stretch of 2 s or more in which the main input is all zero samples
	// while the backup carries a voice is decoded from the backup instead.
	// "auto" takes a wired input other than the main one, a display's or
	// camera's microphone before the built-in; an input's UID pins one; ""
	// or "off" records none. It is never a Bluetooth or wireless input.
	Backup  string `toml:"backup"`
	Host    string `toml:"host"`    // ssh: destination with the device
	Device  string `toml:"device"`  // ssh: ALSA PCM on that host
	Channel int    `toml:"channel"` // ssh: 1-based; on a six-channel USB array (e.g. XVF3800) 2 is the ASR beam
	Remote  string `toml:"remote"`  // remote: a paired mic server's name

	// KeepBackup keeps every take's backup track, backup/<name>.wav beside
	// the take, with backup/<name>.input.json naming the input it came
	// from, whether or not the main input went silent: the two inputs can
	// then be compared. The take is decoded and delivered as without it.
	KeepBackup bool `toml:"keep_backup"`
}

// MicServerConfig is `megavoice mic serve` on Linux: it records
// capture.source and serves it to the Macs paired with it.
type MicServerConfig struct {
	Listen string `toml:"listen"` // host:port; ":7866" is every interface
	Name   string `toml:"name"`   // the name a pairing Mac sees; "" is this host's name
	State  string `toml:"state"`  // the TLS key and the paired clients; the control socket unless socket names one
	// Socket is the control socket `mic pair|token|status|clients|revoke`
	// reach the server on; "" is ctl.sock in the state directory. A system
	// service puts it where its admin group can reach it (the state
	// directory is 0700).
	Socket string `toml:"socket"`
	// AdminGroup is the group whose members, with root and the server's own
	// user, may use the control socket; the server checks the caller's
	// credentials from the socket.
	AdminGroup string `toml:"admin_group"`
}

// HostName is the name the server gives itself: name, else the hostname.
func (m MicServerConfig) HostName() string {
	if m.Name != "" {
		return m.Name
	}
	h, _ := os.Hostname()
	return h
}

// CtlPath is the control socket: socket, else ctl.sock in the state
// directory. Either comes from the server's config file, so a caller who
// reads that file (root under sudo or over ssh) finds it.
func (m MicServerConfig) CtlPath() string {
	if m.Socket != "" {
		return m.Socket
	}
	return filepath.Join(m.State, "ctl.sock")
}

// CaptureSources are the values capture.source takes.
var CaptureSources = []string{"local", "ssh", "remote"}

type TakeConfig struct {
	MaxDuration Duration `toml:"max_duration"` // a take stops on its own after this
	ChunkPause  Duration `toml:"chunk_pause"`  // a pause this long ends a chunk
	ChunkMax    Duration `toml:"chunk_max"`    // a chunk is cut at its quietest block by this length
	WholeMax    Duration `toml:"whole_max"`    // a take this long or shorter is decoded whole at stop; 0s streams every take
}

// ASRConfig selects the engine; each engine has its own table under [asr].
type ASRConfig struct {
	Engine string       `toml:"engine"` // funasr (local), doubao or openai (cloud)
	FunASR FunASRConfig `toml:"funasr"`
	Doubao DoubaoConfig `toml:"doubao"`
	OpenAI OpenAIConfig `toml:"openai"`
}

// Engines are the engines asr.engine and compare.engines can name.
var Engines = []string{"funasr", "doubao", "openai"}

// OpenAIConfig is OpenAI's transcription endpoint: the take is sent when it
// ends. The key stays in its own file: the config names the file, never the key.
type OpenAIConfig struct {
	BaseURL  string `toml:"base_url"` // https://api.openai.com, or a gateway's route for that API
	Model    string `toml:"model"`    // gpt-transcribe
	Language string `toml:"language"` // zh; "" lets the model tell
	KeyFile  string `toml:"key_file"` // the file holding the key
	KeyVar   string `toml:"key_var"`  // the KEY=value line in key_file that holds it; "" when the file is the key alone
	Hotwords bool   `toml:"hotwords"` // send hotwords.txt as the prompt
}

// DoubaoConfig is Doubao streaming ASR 2.0 on the Volcengine Agent Plan.
// The key stays in its own file: the config names the file, never the key.
type DoubaoConfig struct {
	URL        string `toml:"url"`         // a plan endpoint: wss://openspeech.bytedance.com/api/v3/plan/sauc/…
	ResourceID string `toml:"resource_id"` // volc.seedasr.sauc.duration: ASR 2.0 on the plan
	KeyFile    string `toml:"key_file"`    // the file holding the plan key
	KeyVar     string `toml:"key_var"`     // the KEY=value line in key_file that holds it; "" when the file is the key alone
	TwoPass    bool   `toml:"two_pass"`    // enable_nonstream: each closed sentence re-decoded by the nostream model
	DDC        bool   `toml:"ddc"`         // enable_ddc: fillers and disfluencies dropped by the server
	Hotwords   bool   `toml:"hotwords"`    // send hotwords.txt as request.corpus.context
}

// CompareConfig is compare mode, read from the file at every take: while
// on, each take also goes to the engines listed, beside the primary.
type CompareConfig struct {
	On      bool     `toml:"on"`
	Engines []string `toml:"engines"` // run beside asr.engine, which is never run twice
	Addr    string   `toml:"addr"`    // the Takes page's listener, on the loopback
}

type FunASRConfig struct {
	Root       string `toml:"root"`        // directory with bin/llama-funasr-cli and models/
	LLM        string `toml:"llm"`         // a Qwen3 GGUF (a fine-tune's export) in place of root's models/qwen3-0.6b-q8_0.gguf; "" keeps root's
	Mode       string `toml:"mode"`        // resident (one --serve process) or exec (one CLI run per chunk)
	GPULayers  int    `toml:"gpu_layers"`  // Qwen3 layers on Metal; 0 decodes on the CPU
	Encoder    string `toml:"encoder"`     // gpu (SAN-M on Metal) or cpu
	VAD        string `toml:"vad"`         // gpu (FSMN-VAD on Metal) or cpu
	Threads    int    `toml:"threads"`     // encoder threads when it runs on the CPU
	LLMThreads int    `toml:"llm_threads"` // Qwen3 threads on the CPU; 0 keeps the CLI's 4
}

// PostConfig is the chain applied to a transcript after ASR.
type PostConfig struct {
	// JoinWords add to the filler stage's built-in clause-final words
	// (post.JoinWords): a full stop right after one, before more Chinese
	// text, is a VAD break inside a sentence and becomes a comma.
	JoinWords []string `toml:"join_words"`
}

// NamesConfig is the dictation names gate: after the post chain, a take
// whose text holds a span that sounds the same as a listed person's name is
// judged by Jev, and the delivered text carries the names it accepts.
type NamesConfig struct {
	On        bool     `toml:"on"`
	URL       string   `toml:"url"`       // System One endpoint (default https://api.typesafe.ai/v1/systemone)
	Model     string   `toml:"model"`     // Jev model id (default jev-1.13.0)
	People    string   `toml:"people"`    // people.json, the names pull's index snapshot; read at each take
	KeyFile   string   `toml:"key_file"`  // the file holding the TypeSafe key
	KeyVar    string   `toml:"key_var"`   // the KEY=value line in key_file that holds it; "" when the file is the key alone
	Threshold float64  `toml:"threshold"` // an option Jev gives this probability or more is applied
	Timeout   Duration `toml:"timeout"`   // past this the take is delivered as decoded
}

// RefineConfig is dictation's model step, read from the file at every take:
// after the post chain, one call to the model of a provider returns the
// mis-heard words to put right, and the delivered text carries them. It is
// the take's one model call: the names gate asks nothing about a take the
// step runs on. The take waits for the answer with no time limit, shown on
// the overlay, until Esc cancels it. A call that fails or is refused, or an
// answer past the mode's guards, holds the take: it is not delivered and
// stays in Recordings.
type RefineConfig struct {
	On        bool   `toml:"on"`
	Mode      string `toml:"mode"`       // fix-words (an edit list), or a text mode: tidy, concise, translate or any modes.d/<name>.md
	Provider  string `toml:"provider"`   // the [refine.providers.<name>] table the call goes to
	Model     string `toml:"model"`      // the provider's model id
	Effort    string `toml:"effort"`     // off, low, medium or high: how much the model thinks
	AgentCopy string `toml:"agent_copy"` // refined, both (every target) or raw (an agent pane or chat)
	// Glossary is how much of the glossary a call carries: all, matching
	// (the entries that sound like a span of the dictation) or none; ""
	// is refine.DefaultReach of the mode (GlossaryReach).
	Glossary  string                          `toml:"glossary"`
	Context   RefineContextConfig             `toml:"context"`
	Providers map[string]RefineProviderConfig `toml:"providers"`

	people string // [names]'s people.json while names.on is on (Config.RefineTake); "" scans no names
}

// GlossaryReach is refine.glossary, or the mode's default when it is unset.
func (r RefineConfig) GlossaryReach() string {
	if r.Glossary != "" {
		return r.Glossary
	}
	return refine.DefaultReach(r.Mode)
}

// RefineTake is [refine] as a take runs it: with the people of [names]
// while names.on is on, so the call carries the spans the names scan finds.
func (c Config) RefineTake() RefineConfig {
	r := c.Refine
	if c.Names.On {
		r.people = c.Names.People
	}
	return r
}

// RefineContextConfig is what travels with the dictation, as what was in
// front of the speaker.
type RefineContextConfig struct {
	App       bool   `toml:"app"`       // the application and its window's title
	Field     bool   `toml:"field"`     // the text before the cursor in the field dictated into
	Pane      bool   `toml:"pane"`      // the last lines of the herdr pane dictated into
	Clipboard bool   `toml:"clipboard"` // what was copied just before the take or during it
	Screen    string `toml:"screen"`    // the front window: off, ocr (its text) or image
	// Exclude lists applications by bundle id from which nothing is sent:
	// their windows are never captured and their fields never read.
	Exclude []string `toml:"exclude"`
}

// TextSources is c's text sources for one take, the clipboard read through
// clip (nil: no clipboard).
func (c RefineContextConfig) TextSources(clip *refine.ClipWatch) refine.TextSources {
	return refine.TextSources{App: c.App, Field: c.Field, Pane: c.Pane, Clipboard: c.Clipboard, Exclude: c.Exclude, Clip: clip}
}

// ScreenExclude is refine.context.exclude's default: the password managers.
var ScreenExclude = []string{"com.1password.1password", "com.agilebits.onepassword7", "com.apple.Passwords",
	"com.apple.keychainaccess", "com.bitwarden.desktop", "com.lastpass.LastPass", "org.keepassxc.keepassxc"}

// RefineProviderConfig is one provider: a kind of API, where it answers and
// the file that holds its key. The key stays in its own file.
type RefineProviderConfig struct {
	Kind    string `toml:"kind"`     // anthropic (the Messages API) or openai (chat completions)
	BaseURL string `toml:"base_url"` // https://api.anthropic.com, or a gateway's route for that API
	KeyFile string `toml:"key_file"` // the file holding the key
}

// RefineModes are the modes the app comes with, each with a built-in prompt
// that modes.d/<mode>.md replaces once the user keeps one (SeedPrompt).
// refine.mode also names any other prompt file there (RefineModeNames).
var RefineModes = refine.Modes

// RefineModeNames are the modes refine.mode can name now: RefineModes, then
// each other modes.d/<name>.md beside the config in name order, a text mode.
// Names differing only in case are one file on the Mac's disk, so a file
// whose name differs only in case from one already listed is left out.
func RefineModeNames() []string {
	names := slices.Clone(RefineModes)
	files, _ := os.ReadDir(filepath.Join(ConfigDir(), "modes.d")) // sorted by name
	for _, f := range files {
		n, ok := strings.CutSuffix(f.Name(), ".md")
		if ok && !f.IsDir() && validMode(n) && !slices.ContainsFunc(names, func(m string) bool { return strings.EqualFold(m, n) }) {
			names = append(names, n)
		}
	}
	return names
}

// validMode reports whether a mode's name can be its prompt file's name in
// modes.d: not empty, not hidden, no path separator or control character,
// and not a mode the app comes with in another case (seededCase).
func validMode(name string) bool {
	_, variant := seededCase(name)
	return name != "" && name[0] != '.' && !strings.ContainsAny(name, `/\`) &&
		!strings.ContainsFunc(name, unicode.IsControl) && !variant
}

// seededCase is the mode the app comes with that name spells in another
// case. Such a name would open that mode's prompt file on the Mac's disk
// while being a different mode, so no mode is named that way: Fix-Words
// would send fix-words' edit-list prompt as a text mode.
func seededCase(name string) (string, bool) {
	for _, m := range RefineModes {
		if m != name && strings.EqualFold(m, name) {
			return m, true
		}
	}
	return "", false
}

type DeliverConfig struct {
	HerdrApps []string `toml:"herdr_apps"` // bundle ids of herdr's host terminals
}

// KeypadConfig is the desk keypad's Telegram targets: a take started while
// the keypad is locked is sent to the locked group and topic by ccc-telegram
// on Via, as the account it is logged in to (sender user) or the bot; with
// neither Via nor Send set a locked take fails, its text on the clipboard.
// Send, when set,
// replaces that command with an argv of its own ({chat} {topic} {text}, the
// text also on stdin; {text} only as a whole element of a program taking it
// as data, never inside a shell's line: ssh and sh -c read stdin). State holds the targets, the pick and the lock.
type KeypadConfig struct {
	Sender string   `toml:"sender"` // user or bot
	Via    string   `toml:"via"`    // the host whose ccc-telegram holds the live session
	State  string   `toml:"state"`  // keypad.json
	Send   []string `toml:"send"`
}

// UpdateConfig is how a build with no release channel updates itself: its
// installer's command, run by the menu's 检查更新… with no arguments. It
// checks for a newer build, installs it and says what it found; it outlives
// the restart an install brings. Unset, the menu offers no 检查更新. A
// staging build updates from its release feed and ignores it.
type UpdateConfig struct {
	Command []string `toml:"command"`
}

type StoreConfig struct {
	Data   string `toml:"data"`   // where takes and their texts are kept
	Labels string `toml:"labels"` // the labels saved from the Takes page, one JSON row each
}

// MeetingConfig is megameet's: recording a meeting, sending it to the
// meetings page, and processing it on the server.
type MeetingConfig struct {
	Data    string               `toml:"data"` // recordings and the pending-upload ledger
	Capture MeetingCaptureConfig `toml:"capture"`
	Process MeetingProcessConfig `toml:"process"`
	Align   MeetingAlignConfig   `toml:"align"`
	Ingest  MeetingIngestConfig  `toml:"ingest"`
	Summary MeetingSummaryConfig `toml:"summary"`
	Names   MeetingNamesConfig   `toml:"names"`
	Page    MeetingPageConfig    `toml:"page"`
	Upload  MeetingUploadConfig  `toml:"upload"`
	Drain   MeetingDrainConfig   `toml:"drain"`
}

type MeetingCaptureConfig struct {
	Apps []string `toml:"apps"` // bundle ids of the processes that play the meeting's audio (a helper, not the app: com.electron.lark.helper); `start` taps these when --app names none
	Mic  string   `toml:"mic"`  // input device; "default" is the system's
}

type MeetingProcessConfig struct {
	Diarizer string `toml:"diarizer"` // none: each track is one speaker
	Speakers int    `toml:"speakers"` // speakers the diarizer expects; 0 lets it estimate; `start --speakers` overrides
}

type MeetingAlignConfig struct {
	FeishuArchive string `toml:"feishu_archive"` // scripts/feishu-minutes' archive; "" aligns nothing
}

type MeetingIngestConfig struct {
	Auto    bool     `toml:"auto"`    // run the ingest when a record reaches aligned
	Wiki    string   `toml:"wiki"`    // the wiki checkout meetings are filed into; register-feishu reads which minutes it holds, and its directory name is the wiki's name in the ingest's `commit:` lines
	Command []string `toml:"command"` // the ingest program; the drain appends `run <record.json> --out <dir> --commit [--replace]`
	Repos   string   `toml:"repos"`   // REPOS_ROOT for the ingest: where it finds its wiki checkouts; "" is the ingest's own default
	// Assets is the git-annex checkout an ingested meeting's registry
	// record is backed up into, beside its audio; "" backs up nothing.
	Assets            string   `toml:"assets"`
	AssetsRemote      string   `toml:"assets_remote"`       // the assets checkout's git remote: fetched, and its main pushed
	AssetsAnnexRemote string   `toml:"assets_annex_remote"` // the annex remote the backup's content is copied to; "" keeps it in git-annex only
	Sources           []string `toml:"sources"`             // the record sources auto ingests; feishu minutes are the backfill's (a page reingest still ingests any)
	// FeishuSince: with feishu in sources, a minute Feishu created at or
	// after it is ingested when eligible (5 min or more, a transcript, two
	// speakers or more); the minutes before it are the backfill's.
	FeishuSince string `toml:"feishu_since"` // RFC 3339
	// MinDuration: a mac, room, phone or file record shorter than it rests
	// at aligned with ingest_skipped; a page reingest still ingests it.
	// Feishu minutes keep their own 5-minute rule.
	MinDuration Duration `toml:"min_duration"`
	// PeopleResolve: a speaker named by hand on the page is resolved to a
	// wiki person page by `<command> people resolve`, written back onto the
	// record, and an ingested meeting re-ingested. Needs a command that has
	// the verb.
	PeopleResolve bool `toml:"people_resolve"`
}

// Since is feishu_since as a time; zero when unset.
func (c MeetingIngestConfig) Since() (time.Time, error) {
	if c.FeishuSince == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339, c.FeishuSince)
}

// MeetingSummaryConfig is the model that writes a meeting's display title,
// labels and summary (not a Feishu minute's summary: Feishu's comes with
// it) — the drain's Summarize stage and `megameet titles`.
type MeetingSummaryConfig struct {
	Command  []string `toml:"command"`   // the claude CLI (on the server, the one the ingest uses); empty writes no summaries
	Model    string   `toml:"model"`     // a cheap model: a meeting costs well under $0.05
	MaxChars int      `toml:"max_chars"` // transcript characters sent at most; a longer meeting sends its head and tail
}

// MeetingNamesConfig is the drain's names pass: after Process, and for the
// people a speaker is resolved to, a model repairs person names in the
// transcripts, one headless call per window, against the people.index
// record.
type MeetingNamesConfig struct {
	Command     []string `toml:"command"`      // the headless model CLI (a Claude Code launcher: -p and its flags are appended); empty runs no pass
	Effort      string   `toml:"effort"`       // --effort of each call; "" passes none
	Concurrency int      `toml:"concurrency"`  // calls at once
	WindowChars int      `toml:"window_chars"` // characters of consecutive segments one call reads
}

// MeetingDrainConfig is the server's: how it reports a failed record and runs
// concurrent jobs.
type MeetingDrainConfig struct {
	Notify      []string `toml:"notify"`      // a program each post to the owner is appended to as its last argument (["ccc-telegram", "sendAsBot"]); empty logs only
	Alert       []string `toml:"alert"`       // a program the post for a record that failed after its retries is appended to (["ccc-telegram", "sendAsBot", "--topic", "<alert topic>"]); empty sends it through notify
	Concurrency int      `toml:"concurrency"` // records processed in parallel (default 2; CAS claim and the ingest's lock keep it safe)
	StageAlert  Duration `toml:"stage_alert"` // alert once when a stage makes no progress for this long (default 20m; 0 disables)
}

// MeetingPageConfig names the ccc-pages page that holds the registry and
// the files, and the credential for it: a device's token_file, or the
// owner's ucc identity (the server's).
type MeetingPageConfig struct {
	URL       string `toml:"url"`        // the ccc-pages service
	Slug      string `toml:"slug"`       // the meetings page; "" is no page
	TokenFile string `toml:"token_file"` // a contributor or editor secret for this device
	Identity  string `toml:"identity"`   // ucc: the owner Bearer from $UCC_HOME/user-env.sh
}

type MeetingUploadConfig struct {
	PartMiB       int `toml:"part_mib"`       // multipart part size for files above the single-request limit
	RetentionDays int `toml:"retention_days"` // the local copy stays this long after upload
}

// DefaultASRRoot is the FunASR root when the config names none. A packaged
// build sets it with -ldflags -X (package.nix asrRoot), so the service and
// the shell CLI of one install resolve the same root; unset, it is
// $XDG_DATA_HOME/mega-asr/funasr-root, where runtime/funasr-root.nix builds one.
var DefaultASRRoot string

func defaultASRRoot() string {
	if DefaultASRRoot != "" {
		return DefaultASRRoot
	}
	return filepath.Join(dataHome(), "mega-asr", "funasr-root")
}

func Default() Config {
	return Config{
		Tap:     TapConfig{Key: "right_option", Window: MS(400), Quiet: MS(500)},
		Capture: CaptureConfig{Source: "local", Mic: "default", Channel: 2, BluetoothWarm: Duration(2 * time.Minute), Backup: "auto"},
		Take:    TakeConfig{MaxDuration: Duration(30 * time.Minute), ChunkPause: MS(1900), ChunkMax: Duration(30 * time.Second), WholeMax: Duration(time.Minute)},
		ASR: ASRConfig{Engine: "funasr", FunASR: FunASRConfig{
			Root: defaultASRRoot(), Mode: "resident", GPULayers: 99, Encoder: "gpu", VAD: "gpu", Threads: 8,
		}, Doubao: DoubaoConfig{
			URL: "wss://openspeech.bytedance.com/api/v3/plan/sauc/bigmodel_async", ResourceID: "volc.seedasr.sauc.duration",
			KeyFile: filepath.Join(ConfigDir(), "doubao.key"), TwoPass: true, Hotwords: true,
		}, OpenAI: OpenAIConfig{BaseURL: "https://api.openai.com", Model: "gpt-transcribe", Language: "zh",
			KeyFile: filepath.Join(ConfigDir(), "openai.key"), Hotwords: true}},
		Postprocess: PostConfig{JoinWords: []string{}},
		Names: NamesConfig{On: true, URL: names.URL, Model: names.Model, People: filepath.Join(ConfigDir(), "people.json"),
			KeyFile: filepath.Join(ConfigDir(), "typesafe.key"), Threshold: 0.5, Timeout: MS(4000)},
		Refine: RefineConfig{Mode: "fix-words", Model: "claude-haiku-5-5", Effort: "low",
			AgentCopy: "refined", Context: RefineContextConfig{Screen: "off", Exclude: slices.Clone(ScreenExclude)}, Providers: map[string]RefineProviderConfig{}},
		Deliver: DeliverConfig{HerdrApps: []string{"com.github.wez.wezterm"}},
		Keypad:  KeypadConfig{Sender: "user", State: filepath.Join(stateHome(), "megavoice", "keypad.json"), Send: []string{}},
		Update:  UpdateConfig{Command: []string{}},
		Store:   StoreConfig{Data: DataDir(), Labels: filepath.Join(dataHome(), "megavoice", "labels.jsonl")},
		Compare: CompareConfig{Engines: []string{"funasr", "doubao"}, Addr: "127.0.0.1:7865"},
		WeChat:  WeChatConfig{KeepPartner: true},
		Meeting: MeetingConfig{
			Data:    meetingDir(),
			Capture: MeetingCaptureConfig{Apps: []string{"com.electron.lark.helper", "us.zoom.xos"}, Mic: "default"},
			Process: MeetingProcessConfig{Diarizer: "none"},
			Align:   MeetingAlignConfig{FeishuArchive: feishuArchive()},
			Page:    MeetingPageConfig{},
			Upload:  MeetingUploadConfig{PartMiB: 16, RetentionDays: 30},
			Ingest:  MeetingIngestConfig{Command: []string{}, Sources: []string{"mac", "room", "phone", "file"}, MinDuration: Duration(2 * time.Minute), AssetsRemote: "origin"},
			Summary: MeetingSummaryConfig{Command: []string{}, Model: "claude-haiku-4-5", MaxChars: 40000},
			Names:   MeetingNamesConfig{Command: []string{}, Effort: "medium", Concurrency: 4, WindowChars: 200},
			Drain:   MeetingDrainConfig{Notify: []string{}, Alert: []string{}, Concurrency: 2, StageAlert: Duration(20 * time.Minute)},
		},
		MicServer: MicServerConfig{Listen: ":7866", State: filepath.Join(stateHome(), "megavoice", "mic"), AdminGroup: "megavoice-mic"},
		Remote:    RemoteConfig{Listen: ":7867", State: filepath.Join(stateHome(), "megavoice", "remote")},
	}
}

// Duration is a TOML string with a unit ("400ms", "30s", "30m"); a bare
// number is refused, so 400 can never mean 400 ns.
type Duration time.Duration

func MS(n int) Duration { return Duration(time.Duration(n) * time.Millisecond) }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return fmt.Errorf("duration %q: want a number with a unit, such as \"400ms\", \"30s\", \"30m\"", b)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

func (d Duration) String() string {
	v := time.Duration(d)
	switch {
	case v != 0 && v%time.Minute == 0:
		return strconv.FormatInt(int64(v/time.Minute), 10) + "m"
	case v%time.Second == 0:
		return strconv.FormatInt(int64(v/time.Second), 10) + "s"
	case v%time.Millisecond == 0:
		return strconv.FormatInt(int64(v/time.Millisecond), 10) + "ms"
	}
	return v.String()
}

// LoadOpts are the global flags that choose the settings, and the checks
// only the caller can make.
type LoadOpts struct {
	Path  string                // --config: the file; "" resolves the default
	Sets  []string              // --set section.key=value, applied after the file
	Check func(Config) []string // more problems, each "key: what is wrong"
}

// Loaded is a resolved Config and where each value came from.
type Loaded struct {
	Config
	Path    string            // the file read; "" when none was
	Sources map[string]string // dotted key → "file" or "flag"; absent means default
}

func (l Loaded) SourceOf(key string) string {
	if s, ok := l.Sources[key]; ok {
		return s
	}
	return "default"
}

// Path is the file to read: --config, else MEGAVOICE_CONFIG, else
// config.toml beside hotwords.txt. explicit reports a named file, which
// must exist; the default one may be absent.
func Path(flag string) (path string, explicit bool) {
	if flag != "" {
		return flag, true
	}
	if p := os.Getenv("MEGAVOICE_CONFIG"); p != "" {
		return p, true
	}
	return filepath.Join(ConfigDir(), "config.toml"), false
}

// Load resolves the settings: defaults, then the file, then --set flags.
func Load(o LoadOpts) (Loaded, error) {
	for _, w := range legacyEnv() {
		log.Printf("config: %s", w)
	}
	l := Loaded{Config: Default(), Sources: map[string]string{}}
	path, explicit := Path(o.Path)
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := l.decode(string(b), path, "file"); err != nil {
			return l, err
		}
		l.Path = path
	case errors.Is(err, fs.ErrNotExist) && !explicit:
	default:
		return l, fmt.Errorf("config: %w", err)
	}
	for _, s := range o.Sets {
		key, val, ok := strings.Cut(s, "=")
		if !ok {
			return l, fmt.Errorf("--set %q: want section.key=value", s)
		}
		doc := key + " = " + val
		if _, err := toml.Decode(doc, new(map[string]any)); err != nil {
			doc = key + " = " + strconv.Quote(val) // a bare word is a string
		}
		if err := l.decode(doc, "--set "+s, "flag"); err != nil {
			return l, err
		}
	}
	for _, p := range []*string{&l.Store.Data, &l.Store.Labels, &l.ASR.Doubao.KeyFile, &l.ASR.OpenAI.KeyFile, &l.Names.People, &l.Names.KeyFile, &l.ASR.FunASR.Root, &l.ASR.FunASR.LLM, &l.Meeting.Data, &l.Meeting.Align.FeishuArchive, &l.Meeting.Ingest.Wiki, &l.Meeting.Page.TokenFile, &l.Meeting.Ingest.Repos, &l.Meeting.Ingest.Assets, &l.MicServer.State, &l.MicServer.Socket, &l.Remote.State, &l.Remote.Relay.ProvisionKey, &l.Remote.Relay.RoomTagKey, &l.Keypad.State} {
		*p = expandHome(*p)
	}
	for name, p := range l.Refine.Providers {
		p.KeyFile = expandHome(p.KeyFile)
		l.Refine.Providers[name] = p
	}
	errs := l.validate()
	if o.Check != nil {
		errs = append(errs, o.Check(l.Config)...)
	}
	if len(errs) > 0 {
		slices.Sort(errs)
		from := "defaults and flags"
		if l.Path != "" {
			from = l.Path
		}
		return l, fmt.Errorf("%s: %s", from, strings.Join(errs, "; "))
	}
	return l, nil
}

// decode applies one TOML document over the config. A key the Config does
// not have is an error that names it.
func (l *Loaded) decode(doc, from, src string) error {
	md, err := toml.Decode(doc, &l.Config)
	if err != nil {
		return fmt.Errorf("%s: %w", from, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		keys := make([]string, len(u))
		for i, k := range u {
			keys[i] = k.String()
		}
		return fmt.Errorf("%s: unknown key %s", from, strings.Join(keys, ", "))
	}
	for _, k := range md.Keys() {
		l.Sources[k.String()] = src
	}
	return nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[1:])
	}
	return p
}

var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

var lowerWordRE = regexp.MustCompile(`^[a-z]+$`)

// validate reports every invalid value, each by its key.
func (c Config) validate() []string {
	var errs []string
	bad := func(key, format string, a ...any) { errs = append(errs, key+": "+fmt.Sprintf(format, a...)) }
	oneOf := func(key, v string, allowed ...string) {
		if !slices.Contains(allowed, v) {
			bad(key, "%q is not one of %s", v, strings.Join(allowed, ", "))
		}
	}
	if c.Tap.Window <= 0 {
		bad("tap.window", "must be above 0")
	}
	oneOf("keypad.sender", c.Keypad.Sender, "user", "bot")
	if c.Keypad.State == "" {
		bad("keypad.state", "empty")
	}
	if c.Tap.Quiet < 0 {
		bad("tap.quiet", "must not be negative")
	}
	oneOf("capture.source", c.Capture.Source, CaptureSources...)
	switch c.Capture.Source {
	case "local":
		if c.Capture.Mic == "" {
			bad("capture.mic", "empty; \"default\" is the system's input")
		}
		if c.Capture.MicChannel < 0 {
			bad("capture.mic_channel", "must not be negative")
		}
		if c.Capture.BluetoothWarm < 0 {
			bad("capture.bluetooth_warm", "must not be negative")
		}
	case "ssh":
		if c.Capture.Host == "" {
			bad("capture.host", "empty")
		}
		if c.Capture.Device == "" {
			bad("capture.device", "empty")
		}
		if c.Capture.Channel < 1 || c.Capture.Channel > audio.Channels {
			bad("capture.channel", "%d is outside 1..%d", c.Capture.Channel, audio.Channels)
		}
	case "remote":
		if c.Capture.Remote == "" {
			bad("capture.remote", "empty; pair one with megavoice mic add")
		}
	}
	// An input's UID holds a capital, a digit or punctuation: a bare
	// lowercase word, or auto or off in another case, is a misspelt keyword.
	if b := c.Capture.Backup; b != audio.BackupAuto && b != "off" && (lowerWordRE.MatchString(b) || strings.EqualFold(b, audio.BackupAuto) || strings.EqualFold(b, "off")) {
		bad("capture.backup", "%q is not auto, off, \"\" or an input's UID (megavoice mics)", b)
	}
	for key, d := range map[string]Duration{
		"take.max_duration": c.Take.MaxDuration, "take.chunk_pause": c.Take.ChunkPause, "take.chunk_max": c.Take.ChunkMax,
	} {
		if d <= 0 {
			bad(key, "must be above 0")
		}
	}
	if c.Take.WholeMax < 0 {
		bad("take.whole_max", "must not be negative")
	}
	oneOf("asr.engine", c.ASR.Engine, Engines...)
	d := c.ASR.Doubao
	if u, err := url.Parse(d.URL); err != nil || u.Scheme != "wss" || !strings.HasPrefix(u.Path, "/api/v3/plan/sauc/") {
		bad("asr.doubao.url", "%q is not a plan ASR endpoint (wss://openspeech.bytedance.com/api/v3/plan/sauc/…): speech anywhere else is billed apart from the plan", d.URL)
	}
	if d.ResourceID == "" {
		bad("asr.doubao.resource_id", "empty")
	}
	if c.Uses("doubao") {
		if _, err := d.Key(); err != nil {
			bad("asr.doubao.key_file", "%v", err)
		}
	}
	o := c.ASR.OpenAI
	if u, err := url.Parse(o.BaseURL); err != nil || u.Scheme != "https" || u.Host == "" {
		bad("asr.openai.base_url", "%q is not an https URL", o.BaseURL)
	}
	if o.Model == "" {
		bad("asr.openai.model", "empty")
	}
	if c.Uses("openai") {
		if _, err := o.Key(); err != nil {
			bad("asr.openai.key_file", "%v", err)
		}
	}
	if u, err := url.Parse(c.Names.URL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		bad("names.url", "%q is not an http(s) URL", c.Names.URL)
	}
	if c.Names.Model == "" {
		bad("names.model", "empty")
	}
	if t := c.Names.Threshold; t <= 0 || t > 1 {
		bad("names.threshold", "%v is outside (0, 1]", t)
	}
	if c.Names.Timeout <= 0 {
		bad("names.timeout", "must be above 0")
	}
	r := c.Refine
	if m, ok := seededCase(r.Mode); ok {
		bad("refine.mode", "%q is %s in another case: write it %s", r.Mode, m, m)
	} else if !validMode(r.Mode) {
		bad("refine.mode", "%q is not a mode: fix-words, or the name of a prompt file in modes.d without .md", r.Mode)
	}
	oneOf("refine.effort", r.Effort, "off", "low", "medium", "high")
	oneOf("refine.agent_copy", r.AgentCopy, "refined", "both", "raw")
	if r.Glossary != "" {
		oneOf("refine.glossary", r.Glossary, refine.Reaches...)
	}
	oneOf("refine.context.screen", r.Context.Screen, "off", "ocr", "image")
	if slices.Contains(r.Context.Exclude, "") {
		bad("refine.context.exclude", "holds an empty bundle id")
	}
	for name, p := range r.Providers {
		key := "refine.providers." + name
		if !slugRE.MatchString(name) {
			bad(key, "%q: want lowercase letters, digits and -", name)
		}
		oneOf(key+".kind", p.Kind, "anthropic", "openai")
		if u, err := url.Parse(p.BaseURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			bad(key+".base_url", "%q is not an http(s) URL", p.BaseURL)
		}
		if p.KeyFile == "" {
			bad(key+".key_file", "empty: the file holding the provider's key")
		}
	}
	if r.On {
		if _, ok := r.Providers[r.Provider]; !ok {
			bad("refine.provider", "%q is not a [refine.providers.<name>] table; the step needs one, with your own key", r.Provider)
		}
		if r.Model == "" {
			bad("refine.model", "empty while on is true")
		}
	}
	for i, e := range c.Compare.Engines {
		oneOf("compare.engines", e, Engines...)
		if slices.Contains(c.Compare.Engines[:i], e) {
			bad("compare.engines", "%s twice", e)
		}
	}
	// an IP literal: the menu hands out the address bound, and a host name
	// such as localhost resolves to more addresses than the one bound
	if h, _, err := net.SplitHostPort(c.Compare.Addr); err != nil || net.ParseIP(h) == nil || !net.ParseIP(h).IsLoopback() {
		bad("compare.addr", "%q is not a loopback IP:port, such as 127.0.0.1:7865: the Takes page serves your recordings", c.Compare.Addr)
	}
	if _, p, err := net.SplitHostPort(c.Remote.Listen); err != nil || p == "" {
		bad("remote.listen", "%q is not host:port, such as :7867", c.Remote.Listen)
	}
	if r := c.Remote.Relay; r.Enabled {
		if !c.Remote.Enabled {
			bad("remote.relay.enabled", "true while remote.enabled is false: the relay carries the iPhone remote")
		}
		if u, err := url.Parse(r.URL); err != nil || u.Scheme != "https" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
			bad("remote.relay.url", "%q is not https://host, such as https://voice.0xtau.com", r.URL)
		}
		if _, err := relayKey(r.ProvisionKey); err != nil {
			bad("remote.relay.provision_key", "%v", err)
		}
		if _, err := relayKey(r.RoomTagKey); err != nil {
			bad("remote.relay.room_tag_key", "%v", err)
		}
	}
	if c.ASR.FunASR.Root == "" {
		bad("asr.funasr.root", "empty")
	}
	if llm := c.ASR.FunASR.LLM; llm != "" {
		if st, err := os.Stat(llm); err != nil {
			bad("asr.funasr.llm", "%v", err)
		} else if !st.Mode().IsRegular() {
			bad("asr.funasr.llm", "%s is not a file", llm)
		}
	}
	oneOf("asr.funasr.mode", c.ASR.FunASR.Mode, "resident", "exec")
	if c.ASR.FunASR.GPULayers < 0 {
		bad("asr.funasr.gpu_layers", "must not be negative")
	}
	oneOf("asr.funasr.encoder", c.ASR.FunASR.Encoder, "gpu", "cpu")
	oneOf("asr.funasr.vad", c.ASR.FunASR.VAD, "gpu", "cpu")
	if c.ASR.FunASR.Threads < 1 {
		bad("asr.funasr.threads", "must be at least 1")
	}
	if c.ASR.FunASR.LLMThreads < 0 {
		bad("asr.funasr.llm_threads", "must not be negative")
	}
	if slices.Contains(c.Deliver.HerdrApps, "") {
		bad("deliver.herdr_apps", "empty bundle id")
	}
	if c.Store.Data == "" {
		bad("store.data", "empty")
	}
	if c.Store.Labels == "" {
		bad("store.labels", "empty")
	}

	m := c.Meeting
	if m.Data == "" {
		bad("meeting.data", "empty")
	}
	if slices.Contains(m.Capture.Apps, "") {
		bad("meeting.capture.apps", "empty bundle id")
	}
	if m.Capture.Mic == "" {
		bad("meeting.capture.mic", "empty; \"default\" is the system's input")
	}
	oneOf("meeting.process.diarizer", m.Process.Diarizer, "none")
	if m.Process.Speakers < 0 {
		bad("meeting.process.speakers", "must not be negative")
	}
	if m.Page.URL != "" {
		if u, err := url.Parse(m.Page.URL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			bad("meeting.page.url", "%q is not an http(s) URL", m.Page.URL)
		}
	} else if m.Page.Slug != "" {
		bad("meeting.page.url", "empty while slug is set: the ccc-pages service that holds the page")
	}
	if m.Page.Slug != "" && !slugRE.MatchString(m.Page.Slug) {
		bad("meeting.page.slug", "%q: want lowercase letters, digits and -", m.Page.Slug)
	}
	oneOf("meeting.page.identity", m.Page.Identity, "", "ucc")
	if m.Page.TokenFile != "" && m.Page.Identity != "" {
		bad("meeting.page", "token_file and identity both set; a host uses one")
	}
	if m.Upload.PartMiB < 5 || m.Upload.PartMiB > 95 {
		bad("meeting.upload.part_mib", "%d is outside 5..95 (R2's smallest part; the 100 MiB request cap)", m.Upload.PartMiB)
	}
	for _, src := range m.Ingest.Sources {
		oneOf("meeting.ingest.sources", src, "mac", "room", "phone", "file", "feishu")
		if src == "feishu" && m.Ingest.FeishuSince == "" {
			bad("meeting.ingest.feishu_since", "unset while sources has feishu: the cutoff keeps the backfill's minutes out")
		}
	}
	if _, err := m.Ingest.Since(); err != nil {
		bad("meeting.ingest.feishu_since", "%v", err)
	}
	if m.Ingest.MinDuration < 0 {
		bad("meeting.ingest.min_duration", "must not be negative")
	}
	if m.Ingest.PeopleResolve && !m.Ingest.Auto {
		bad("meeting.ingest.people_resolve", "on while auto is off: the drain resolves people only when it ingests")
	}
	if m.Ingest.Auto && len(m.Ingest.Command) == 0 {
		bad("meeting.ingest.command", "empty while auto is on")
	}
	if m.Ingest.Assets != "" && m.Ingest.AssetsRemote == "" {
		bad("meeting.ingest.assets_remote", "empty while assets is set")
	}
	if len(m.Summary.Command) > 0 && m.Summary.Model == "" {
		bad("meeting.summary.model", "empty while command is set")
	}
	if n := m.Names.Concurrency; n < 1 || n > 8 {
		bad("meeting.names.concurrency", "%d is not 1 to 8", n)
	}
	if m.Names.WindowChars < 50 {
		bad("meeting.names.window_chars", "%d is below 50", m.Names.WindowChars)
	}
	if n := m.Drain.Concurrency; n < 1 || n > 16 {
		bad("meeting.drain.concurrency", "%d is not 1 to 16", n)
	}
	if m.Drain.StageAlert < 0 {
		bad("meeting.drain.stage_alert", "must not be negative")
	}
	if m.Summary.MaxChars < 1000 {
		bad("meeting.summary.max_chars", "%d is below 1000", m.Summary.MaxChars)
	}
	if m.Upload.RetentionDays < 0 {
		bad("meeting.upload.retention_days", "must not be negative")
	}

	ms := c.MicServer
	if _, port, err := net.SplitHostPort(ms.Listen); err != nil {
		bad("mic_server.listen", "%q is not host:port (\":7866\" is every interface)", ms.Listen)
	} else if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		bad("mic_server.listen", "%q: port %q is not 1..65535", ms.Listen, port)
	}
	if strings.ContainsAny(ms.Name, " \t\n/") {
		bad("mic_server.name", "%q has a space or /", ms.Name)
	}
	if !filepath.IsAbs(ms.State) {
		bad("mic_server.state", "%q is not an absolute path", ms.State)
	}
	if ms.Socket != "" && !filepath.IsAbs(ms.Socket) {
		bad("mic_server.socket", "%q is not an absolute path", ms.Socket)
	}
	if ms.AdminGroup == "" || strings.ContainsAny(ms.AdminGroup, " \t\n/:") {
		bad("mic_server.admin_group", "%q is not a group name", ms.AdminGroup)
	}
	return errs
}

// Uses reports whether this config runs engine: as asr.engine, or in
// compare mode.
func (c Config) Uses(engine string) bool {
	return c.ASR.Engine == engine || (c.Compare.On && slices.Contains(c.Compare.Engines, engine))
}

// Key reads the plan key from key_file: the value of its key_var line
// (KEY=value, export and quotes allowed), or the whole file without
// key_var. An error never quotes the file.
func (d DoubaoConfig) Key() (string, error) { return readKey(d.KeyFile, d.KeyVar) }

// Key reads the provider's key from key_file, the whole file.
func (p RefineProviderConfig) Key() (string, error) { return readKey(p.KeyFile, "") }

// Key reads the OpenAI key as DoubaoConfig.Key reads Doubao's.
func (o OpenAIConfig) Key() (string, error) { return readKey(o.KeyFile, o.KeyVar) }

// Provider is the client for p's kind of API, calling with key.
func (p RefineProviderConfig) Provider(key string) refine.Provider {
	if p.Kind == "openai" {
		return refine.OpenAI{BaseURL: p.BaseURL, Key: key}
	}
	return refine.Anthropic{BaseURL: p.BaseURL, Key: key}
}

// PromptPath is the mode's prompt file beside the config, modes.d/<mode>.md.
func (r RefineConfig) PromptPath() string { return filepath.Join(ConfigDir(), "modes.d", r.Mode+".md") }

// Prompt is the mode's instruction to the model: modes.d/<mode>.md beside
// the config when the user keeps one, else the built-in of a mode the app
// comes with.
func (r RefineConfig) Prompt() (string, error) {
	b, err := os.ReadFile(r.PromptPath())
	if errors.Is(err, fs.ErrNotExist) {
		if !slices.Contains(RefineModes, r.Mode) {
			return "", fmt.Errorf("mode %s has no prompt file %s", r.Mode, r.PromptPath())
		}
		b, err = defaults.ReadFile("defaults/modes/" + r.Mode + ".md")
	}
	if err != nil {
		return "", err
	}
	if s := strings.TrimSpace(string(b)); s != "" {
		return s, nil
	}
	return "", fmt.Errorf("the prompt of mode %s is empty", r.Mode)
}

// Key reads the TypeSafe key from key_file, as DoubaoConfig.Key reads its.
func (n NamesConfig) Key() (string, error) { return readKey(n.KeyFile, n.KeyVar) }

func readKey(file, keyVar string) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	if keyVar == "" {
		if k := strings.TrimSpace(string(b)); k != "" {
			return k, nil
		}
		return "", fmt.Errorf("%s is empty", file)
	}
	for _, line := range strings.Split(string(b), "\n") {
		name, val, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "export "), "=")
		if !ok || strings.TrimSpace(name) != keyVar {
			continue
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		}
		if val != "" {
			return val, nil
		}
	}
	return "", fmt.Errorf("%s has no %s line with a value", file, keyVar)
}

// legacyKeys maps the environment variables megavoice once read to the
// config keys that replace them.
var legacyKeys = map[string]string{
	"MEGAVOICE_TAP_KEY": "tap.key", "MEGAVOICE_TAP_MS": "tap.window", "MEGAVOICE_TAP_QUIET_MS": "tap.quiet",
	"MEGAVOICE_HOST": "capture.host", "MEGAVOICE_DEVICE": "capture.device", "MEGAVOICE_CHANNEL": "capture.channel",
	"MEGAVOICE_MAX_MIN": "take.max_duration", "MEGAVOICE_CHUNK_PAUSE_MS": "take.chunk_pause", "MEGAVOICE_CHUNK_MAX_S": "take.chunk_max",
	"MEGAVOICE_MEGA_ASR": "asr.funasr.root", "MEGAVOICE_ASR": "asr.funasr.mode", "MEGAVOICE_ASR_GPU": "asr.funasr.gpu_layers",
	"MEGAVOICE_ASR_ENC": "asr.funasr.encoder", "MEGAVOICE_ASR_VAD": "asr.funasr.vad", "MEGAVOICE_ASR_THREADS": "asr.funasr.threads",
	"MEGAVOICE_HERDR_APPS": "deliver.herdr_apps", "MEGAVOICE_DATA": "store.data",
}

// legacyEnv warns about each of those variables that is still set: it no
// longer changes anything.
func legacyEnv() []string {
	var out []string
	for name, key := range legacyKeys {
		if os.Getenv(name) != "" {
			out = append(out, fmt.Sprintf("%s is set and ignored; set %s in config.toml", name, key))
		}
	}
	slices.Sort(out)
	return out
}

// WriteEffective prints the config as TOML, each value followed by its
// source; the output is itself a valid config file. tables names the
// top-level tables to print; none prints them all.
func (l Loaded) WriteEffective(w io.Writer, prog string, tables ...string) {
	file := l.Path
	if file == "" {
		file = "none, " + filepath.Join(ConfigDir(), "config.toml") + " is absent"
	}
	fmt.Fprintf(w, "# %s effective config; file: %s\n# each value's source: default | file | flag\n", prog, file)
	v := reflect.ValueOf(l.Config)
	for i := range v.NumField() {
		name := v.Type().Field(i).Tag.Get("toml")
		if len(tables) == 0 || slices.Contains(tables, name) {
			fmt.Fprintf(w, "\n[%s]\n", name)
			writeTable(w, v.Field(i), []string{name}, l.SourceOf)
		}
	}
}

func writeTable(w io.Writer, v reflect.Value, path []string, source func(string) string) {
	t := v.Type()
	var tables, maps []int
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() { // not a key
			continue
		}
		if f.Type.Kind() == reflect.Struct {
			tables = append(tables, i)
			continue
		}
		if f.Type.Kind() == reflect.Map { // a table per key
			maps = append(maps, i)
			continue
		}
		name := f.Tag.Get("toml")
		key := strings.Join(append(slices.Clone(path), name), ".")
		fmt.Fprintf(w, "%-44s # %s\n", name+" = "+tomlValue(v.Field(i).Interface()), source(key))
	}
	for _, i := range tables {
		p := append(slices.Clone(path), t.Field(i).Tag.Get("toml"))
		fmt.Fprintf(w, "\n[%s]\n", strings.Join(p, "."))
		writeTable(w, v.Field(i), p, source)
	}
	for _, i := range maps {
		m := v.Field(i)
		keys := m.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
		for _, k := range keys {
			p := append(slices.Clone(path), t.Field(i).Tag.Get("toml"), k.String())
			fmt.Fprintf(w, "\n[%s]\n", strings.Join(p, "."))
			writeTable(w, m.MapIndex(k), p, source)
		}
	}
}

func tomlValue(v any) string {
	switch x := v.(type) {
	case Duration:
		return strconv.Quote(x.String())
	case string:
		return strconv.Quote(x)
	case int:
		return strconv.Itoa(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	case []string:
		q := make([]string, len(x))
		for i, s := range x {
			q[i] = strconv.Quote(s)
		}
		return "[" + strings.Join(q, ", ") + "]"
	}
	panic(fmt.Sprintf("config: no TOML form for %T", v))
}

func dataHome() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share")
}

func stateHome() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state")
}

// DataDir is where megavoice keeps its takes by default.
func DataDir() string { return filepath.Join(dataHome(), "megavoice", "utterances") }

// WeChatDir holds WeChat recognition's chat records, one JSONL file a chat.
func WeChatDir() string { return filepath.Join(dataHome(), "megavoice", "wechat") }

// RecognitionModelsDir holds megavoice's copy of the text recognition
// models macOS compiled for it (mac.SaveModels), put back when the system
// empties its cache of them.
func RecognitionModelsDir() string {
	return filepath.Join(dataHome(), "megavoice", "recognition-models")
}

// FinetuneDir holds fine-tune exports, <run>/<model>.gguf, the files
// asr.funasr.llm names; the menu offers each.
func FinetuneDir() string { return filepath.Join(dataHome(), "mega-asr", "finetune") }

func meetingDir() string { return filepath.Join(dataHome(), "megameet") }

// feishuArchive is where scripts/feishu-minutes/fetch.py keeps the minutes.
func feishuArchive() string {
	return filepath.Join(dataHome(), "mega-asr", "corpora", "feishu-minutes")
}

// ConfigDir holds config.toml, the user-editable hotwords.txt and
// corrections.tsv, and hotwords.d/*.txt and corrections.d/*.tsv beside them:
// files another tool writes, read with the user's file as one list.
func ConfigDir() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "megavoice")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "megavoice")
}

func HotwordsPath() string    { return filepath.Join(ConfigDir(), "hotwords.txt") }
func CorrectionsPath() string { return filepath.Join(ConfigDir(), "corrections.tsv") }

// HotwordsFiles is hotwords.txt, then hotwords.d/*.txt in name order.
func HotwordsFiles() []string { return withDir(HotwordsPath(), "hotwords.d", "*.txt") }

// CorrectionsFiles is corrections.tsv, then corrections.d/*.tsv in name order.
func CorrectionsFiles() []string { return withDir(CorrectionsPath(), "corrections.d", "*.tsv") }

// RechecksFiles is rechecks.tsv, then rechecks.d/*.tsv in name order.
func RechecksFiles() []string {
	return withDir(filepath.Join(ConfigDir(), "rechecks.tsv"), "rechecks.d", "*.tsv")
}

func withDir(file, dir, pattern string) []string {
	more, _ := filepath.Glob(filepath.Join(ConfigDir(), dir, pattern)) // sorted; the only error is a bad pattern
	return append([]string{file}, more...)
}

//go:embed defaults
var defaults embed.FS

// Template is the commented default config that `config init` writes.
func Template() []byte {
	b, _ := defaults.ReadFile("defaults/config.toml")
	return b
}

// Seed writes the default hotwords and corrections files when absent; an
// existing file is the user's and is never touched. A mode's prompt file
// that holds a built-in text is removed: nobody edited it, and the mode
// then reads the prompt of the build that runs.
func Seed() {
	for _, name := range []string{"hotwords.txt", "corrections.tsv"} {
		if err := seed(filepath.Join(ConfigDir(), name), name); err != nil {
			log.Printf("config: seed %s: %v", name, err)
		}
	}
	for _, m := range RefineModes {
		path := (RefineConfig{Mode: m}).PromptPath()
		if b, err := os.ReadFile(path); err == nil && builtInPrompt(m, b) {
			if err := os.Remove(path); err != nil {
				log.Printf("config: %v", err)
			}
		}
	}
}

// builtInPrompts are the texts each mode's prompt has had as built in, each
// by the sha256 of the text without the space around it. A prompt file
// holding one of them is a copy nobody edited: a build wrote it at a start,
// or Edit Prompt… wrote it and it was left as it was. A prompt text that
// changes adds its sum here (TestEveryBuiltInPromptIsListed).
var builtInPrompts = map[string][]string{
	"fix-words": {
		"8e00a4087d4dedbb49ff0413b2282c77f918978a73ddbb8b9fcdc47e1935a4a0",
		"298cdc321e9ef47f6b0aa7f2e01bd22896f6df9d6f935398692e1cd9a0dd06f1",
	},
	"tidy": {
		"38ba49f6ad58a4c12d4efe10fb3069ceebee2a4a26b910593ca6f758a9eb43df",
		"78586899f0b3328071e5e38835d6e9f5c6e2c683b6b793378c6ac2a21bb6ac10",
		"dde24a2c19d426ffd27e6e1cdef6d73c94025d85a7a4228b32bff92686a609af",
		"e4c1e36e6d49edb84f9d6b6566e91d3eba757ac7cb5df6aa9b23fa8acf54c39d",
	},
	"concise": {
		"7c2e2dc7bc6f79acbe91a32e597fd14e4bcaaa78acb5a3aaf880a8b0fd834189",
	},
	"translate": {
		"d82e4b2ab4f7eb6d1715772e64b5ca038eabb08081f61f877e5e013d8e55372d",
		"edbf86cadf9e48f4a88c316c96a434a7b3c54ddbefb2622c19be5fd53fb9efe6",
	},
}

// builtInPrompt reports whether text is a built-in text of mode's prompt,
// this build's or an earlier one's.
func builtInPrompt(mode string, text []byte) bool {
	sum := sha256.Sum256([]byte(strings.TrimSpace(string(text))))
	return slices.Contains(builtInPrompts[mode], hex.EncodeToString(sum[:]))
}

// SeedPrompt writes the built-in prompt of a mode the app comes with as
// path, when path is that mode's prompt file and nothing is there: the copy
// the user opens to edit. A mode whose file was never edited reads the
// built-in, so its prompt is the one the build carries. An error means the
// file is not there to open.
func SeedPrompt(path string) error {
	for _, m := range RefineModes {
		if path == (RefineConfig{Mode: m}).PromptPath() {
			return seed(path, "modes/"+m+".md")
		}
	}
	return nil
}

// seed writes the default file from as path when nothing is there. A write
// that fails leaves no file behind.
func seed(path, from string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	b, _ := defaults.ReadFile("defaults/" + from)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}
