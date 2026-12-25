package drain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caoer/mega-asr/internal/names"
)

// The people are made up.
const namesIndex = `{"updated_at":"2020-03-11T06:40:00Z","people":[
 {"slug":"lin-xiaoxi","name":"林小溪","spoken":["小溪"]},
 {"slug":"zhou-mingyuan","name":"周明远","spoken":["明远"]}]}`

func TestNamesPending(t *testing.T) {
	sp := speakers(map[string]any{"role": "S1", "name": "林小溪", "person": "lin-xiaoxi"}, map[string]any{"role": "S2", "name": "Speaker 2"})
	for _, c := range []struct {
		names   any
		pending bool
		focus   []string
	}{
		{nil, true, nil}, // never had a pass
		{map[string]any{"people": []any{"lin-xiaoxi"}}, false, nil},
		{map[string]any{"people": []any{}}, true, []string{"lin-xiaoxi"}}, // resolved since
		{map[string]any{"people": []any{"lin-xiaoxi"}, "refused": "429"}, true, nil},
	} {
		rec := map[string]any{"speakers": sp}
		if c.names != nil {
			rec["names"] = c.names
		}
		p, f := NamesPending(rec)
		if p != c.pending || !reflect.DeepEqual(f, c.focus) {
			t.Errorf("names %v: pending %v focus %v", c.names, p, f)
		}
	}
}

// replies answers each call by the first key its text holds.
func replies(m map[string]string) func(context.Context, string, string) (string, error) {
	return func(_ context.Context, _, user string) (string, error) {
		text := user[strings.Index(user, "TEXT\n"):]
		for k, v := range m {
			if strings.Contains(text, k) {
				return v, nil
			}
		}
		return `{"edits":[]}`, nil
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Our text is rewritten and its raw kept; Feishu's file is untouched and
// its corrections are in names.json, which BuildRecord lays over it. A
// focused run starts from the corrected Feishu text and keeps the first
// run's changes.
func TestNamerRewritesOursAndCorrectsFeishuBeside(t *testing.T) {
	dir := t.TempDir()
	writeJSONFile(t, filepath.Join(dir, "segments.json"), []map[string]any{
		{"track": "media", "speaker": "S1", "start_s": 0.0, "end_s": 5.0, "raw": "我跟小西说", "text": "我跟小西说", "engine": "funasr"},
		{"track": "media", "speaker": "S1", "start_s": 5.0, "end_s": 9.0, "raw": "明元呢", "text": "明元呢", "engine": "funasr"},
	})
	feishu := `{"header":"h","segments":[{"speaker":"林小溪","start_s":1,"text":"小西你好"},{"speaker":"周明远","start_s":6,"text":"明元在"}]}`
	if err := os.WriteFile(filepath.Join(dir, "feishu-transcript.json"), []byte(feishu), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := map[string]any{"id": "r1", "source": "feishu", "speakers": speakers(map[string]any{"name": "林小溪"}, map[string]any{"role": "S1", "name": "Speaker 1"})}
	n := &Namer{Command: []string{"model"}, Concurrency: 1, WindowChars: 1,
		Index: func(context.Context) ([]byte, error) { return []byte(namesIndex), nil },
		call:  replies(map[string]string{"小西": `{"edits":[{"from":"小西","to":"小溪","person":"林小溪"}]}`})}
	rep, ours, err := n.Run(context.Background(), dir, rec, nil)
	if err != nil || !ours {
		t.Fatalf("ours %v err %v", ours, err)
	}
	var segs []map[string]any
	if err := readJSON(filepath.Join(dir, "segments.json"), &segs); err != nil {
		t.Fatal(err)
	}
	if segs[0]["text"] != "我跟小溪说" || segs[0]["raw"] != "我跟小西说" || segs[0]["engine"] != "funasr" || segs[1]["text"] != "明元呢" {
		t.Fatalf("segments %v", segs)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "feishu-transcript.json")); !bytes.Equal(b, []byte(feishu)) {
		t.Fatal("Feishu's file changed")
	}
	if len(rep.Changes) != 2 || rep.Changes[1].Transcript != "feishu" || rep.Changes[1].After != "小溪你好" || !reflect.DeepEqual(rep.People, []string{}) {
		t.Fatalf("report %+v", rep)
	}
	r, err := BuildRecord(dir, rec)
	if err != nil || r.Turns[0].Text != "小溪你好" {
		t.Fatalf("the ingest and Summarize read the corrected Feishu text: %+v %v", r.Turns, err)
	}

	// 周明远 is resolved on a speaker: a focused run for him.
	rec["speakers"] = speakers(map[string]any{"name": "林小溪"}, map[string]any{"role": "S1", "name": "周明远", "person": "zhou-mingyuan"})
	n.call = replies(map[string]string{"明元": `{"edits":[{"from":"明元","to":"明远","person":"周明远"}]}`})
	rep, _, err = n.Run(context.Background(), dir, rec, []string{"zhou-mingyuan"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Calls != 2 || len(rep.Changes) != 4 || !reflect.DeepEqual(rep.People, []string{"zhou-mingyuan"}) {
		t.Fatalf("focused: calls %d changes %+v people %v", rep.Calls, rep.Changes, rep.People)
	}
	r, _ = BuildRecord(dir, rec)
	if r.Turns[0].Text != "小溪你好" || r.Turns[1].Text != "明远在" {
		t.Fatalf("both runs' corrections: %+v", r.Turns)
	}
}

// A speaker resolved on an aligned record queues the names job, which runs
// the pass for that person alone and leaves the state; the next tick owes
// nothing.
func TestResolvedSpeakerQueuesANamesPass(t *testing.T) {
	m, f, r := newMem(), &fake{}, &resolver{}
	m.put(t, "rec.a", map[string]any{"id": "a", "state": "aligned", "names": map[string]any{"people": []any{}},
		"speakers": speakers(map[string]any{"role": "S1", "name": "Alice Wong"})})
	st := f.stages(false)
	var focus [][]string
	st.Names = func(_ context.Context, id, dir string, rec map[string]any, fo []string) (Patch, error) {
		focus = append(focus, fo)
		return func(raw map[string]any) error {
			raw["names"] = map[string]any{"people": []any{"alice"}}
			return nil
		}, nil
	}
	d := peopleDrain(t, m, st, r)
	d.Tick(context.Background())
	if !reflect.DeepEqual(focus, [][]string{{"alice"}}) {
		t.Fatalf("names focus %v; calls %q", focus, f.calls)
	}
	rec := m.rec(t, "a")
	if rec["state"] != "aligned" || rec["action"] != nil || rec["stage"] != nil || m.has("q.a") {
		t.Fatalf("record %v", rec)
	}
	d.Tick(context.Background())
	if len(focus) != 1 {
		t.Fatalf("ran again: %v", focus)
	}
}

// A speaker named on the page by an exact index match gets its person with
// no resolve; the tick queues the names pass for it on a record that had one.
func TestPageNamedPersonQueuesANamesPass(t *testing.T) {
	m, f := newMem(), &fake{}
	m.put(t, "rec.b", map[string]any{"id": "b", "state": "ingested", "names": map[string]any{"people": []any{}},
		"speakers": speakers(map[string]any{"role": "S1", "name": "Bob", "person": "bob"})})
	m.put(t, "rec.never", map[string]any{"id": "never", "state": "aligned",
		"speakers": speakers(map[string]any{"role": "S1", "name": "Bob", "person": "bob"})})
	st := f.stages(false)
	var ran []string
	st.Names = func(_ context.Context, id, dir string, rec map[string]any, fo []string) (Patch, error) {
		ran = append(ran, id+":"+strings.Join(fo, ","))
		return func(raw map[string]any) error { raw["names"] = map[string]any{"people": []any{"bob"}}; return nil }, nil
	}
	d := peopleDrain(t, m, st, &resolver{})
	d.Tick(context.Background())
	if !reflect.DeepEqual(ran, []string{"b:bob"}) {
		t.Fatalf("names ran %q", ran)
	}
	if rec := m.rec(t, "b"); rec["state"] != "ingested" || rec["action"] != nil || m.has("q.b") || m.has("q.never") {
		t.Fatalf("record %v", rec)
	}
}

// 401/403 and auth-expired errors refuse like a rate limit so the pass stops
// instead of retrying every window; 500 stays a per-window failure.
func TestCLIRefusesAuthFailure(t *testing.T) {
	dir := t.TempDir()
	mk := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cases := []struct {
		name    string
		script  string
		refused bool
		want    string
	}{
		{
			name:    "json-401",
			script:  `printf '%s\n' '{"is_error":true,"api_error_status":401,"result":"Codex auth expired or invalid. Run codex login and retry."}'`,
			refused: true,
			want:    "401 Codex auth expired or invalid",
		},
		{
			name:    "json-403",
			script:  `printf '%s\n' '{"is_error":true,"api_error_status":403,"result":"Forbidden"}'`,
			refused: true,
			want:    "403 Forbidden",
		},
		{
			name:    "json-refresh-token",
			script:  `printf '%s\n' '{"is_error":true,"api_error_status":0,"result":"refresh_token_invalidated"}'`,
			refused: true,
			want:    "refresh_token_invalidated",
		},
		{
			name:    "stderr-auth-no-json",
			script:  `echo "error: Codex auth expired or invalid" >&2; exit 1`,
			refused: true,
			want:    "Codex auth expired or invalid",
		},
		{
			name:    "json-500-not-refused",
			script:  `printf '%s\n' '{"is_error":true,"api_error_status":500,"result":"internal server error"}'`,
			refused: false,
			want:    "500 internal server error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := mk(tc.name+".sh", tc.script)
			_, err := CLI([]string{cmd}, "", 5*time.Second)(context.Background(), "sys", "user")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if got := errors.Is(err, names.ErrRefused); got != tc.refused {
				t.Fatalf("ErrRefused = %v, want %v (err: %v)", got, tc.refused, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

// On an auth failure, Stage stops the pass after the first window, logs one
// line naming the auth failure, and records names.refused so NamesPending
// re-runs once auth is restored.
func TestNamerStageStopsAndLogsOnAuthFailure(t *testing.T) {
	dir := t.TempDir()
	segs := make([]map[string]any, 10)
	for i := range segs {
		segs[i] = map[string]any{"track": "media", "speaker": "S1", "start_s": float64(i), "end_s": float64(i + 1), "raw": "小西", "text": "小西", "engine": "funasr"}
	}
	writeJSONFile(t, filepath.Join(dir, "segments.json"), segs)
	cmd := filepath.Join(dir, "fake-401.sh")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\nprintf '%s\\n' '{\"is_error\":true,\"api_error_status\":401,\"result\":\"Codex auth expired or invalid\"}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	baseCall := CLI([]string{cmd}, "", 5*time.Second)
	var logs, notices []string
	n := &Namer{
		Command:     []string{cmd},
		Concurrency: 1,
		WindowChars: 1,
		Index:       func(context.Context) ([]byte, error) { return []byte(namesIndex), nil },
		Publish:     func(context.Context, string, string, bool) error { return nil },
		Notify:      func(line string) { notices = append(notices, line) },
		Logf:        func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
		call: func(ctx context.Context, sys, user string) (string, error) {
			calls.Add(1)
			return baseCall(ctx, sys, user)
		},
	}
	rec := map[string]any{"id": "r401", "source": "file", "speakers": speakers(map[string]any{"role": "S1", "name": "Speaker 1"})}
	patch, err := n.Stage(context.Background(), "r401", dir, rec, nil)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1 (should stop after first 401)", got)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "refused:") || !strings.Contains(logs[0], "401 Codex auth expired or invalid") {
		t.Fatalf("logs = %q, want one line naming the 401 auth failure", logs)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "人名校正中途停了</b>：校正用的模型拒绝了请求") || strings.Contains(notices[0], "401") {
		t.Fatalf("notices = %q, want one plain notify line, the raw 401 in the log only", notices)
	}
	if err := patch(rec); err != nil {
		t.Fatal(err)
	}
	if pending, _ := NamesPending(rec); !pending {
		t.Fatalf("NamesPending = false after refused pass; rec[names]=%v", rec["names"])
	}
}

// When every window fails without an explicit refusal (e.g. repeated 500s),
// Stage still notifies through meeting.drain.notify instead of passing silently.
func TestNamerStageNotifiesWhenAllWindowsFail(t *testing.T) {
	dir := t.TempDir()
	writeJSONFile(t, filepath.Join(dir, "segments.json"), []map[string]any{
		{"track": "media", "speaker": "S1", "start_s": 0.0, "end_s": 1.0, "raw": "小西", "text": "小西", "engine": "funasr"},
		{"track": "media", "speaker": "S1", "start_s": 1.0, "end_s": 2.0, "raw": "明元", "text": "明元", "engine": "funasr"},
	})
	var notices []string
	n := &Namer{
		Command:     []string{"model"},
		Concurrency: 1,
		WindowChars: 1,
		Index:       func(context.Context) ([]byte, error) { return []byte(namesIndex), nil },
		Publish:     func(context.Context, string, string, bool) error { return nil },
		Notify:      func(line string) { notices = append(notices, line) },
		call:        func(context.Context, string, string) (string, error) { return "", errors.New("model: 500 boom") },
	}
	rec := map[string]any{"id": "r500", "source": "file", "speakers": speakers(map[string]any{"role": "S1", "name": "Speaker 1"})}
	if _, err := n.Stage(context.Background(), "r500", dir, rec, nil); err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if want := "<b>一场会议（没有标题和时间）的人名校正全部失败</b>（2 段都没成功），文字保持原样。不会马上重试：这场会议下次再被处理时（比如在会议页面点 Re-ingest）会再校正。"; len(notices) != 1 || notices[0] != want {
		t.Fatalf("notices = %q, want all-windows-failed notify", notices)
	}
}
