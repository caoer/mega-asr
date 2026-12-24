package remote

import (
	"bytes"
	"compress/flate"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caoer/mega-asr/internal/relay/e2e"
	"github.com/caoer/mega-asr/internal/relay/wire"
)

// A paired phone fetches merged hotwords and corrections over direct TLS,
// gets unchanged when if_sha256 matches, receives fresh bytes after an edit,
// and never leaks vocabulary text into server logs.
func TestVocabDirect(t *testing.T) {
	logs := &logLines{}
	var vocab atomic.Pointer[Vocabulary]
	var fail atomic.Pointer[error]
	initial := Vocabulary{
		Hotwords:    "belay\nquickdraw\n",
		Corrections: "ripple\trepo\nzh:mark down\tMarkdown\n",
	}
	vocab.Store(&initial)

	s := upConfig(t, Config{Logf: logs.logf, Vocabulary: func() (Vocabulary, error) {
		if err := fail.Load(); err != nil {
			return Vocabulary{}, *err
		}
		return *vocab.Load(), nil
	}})
	p, err := s.NewPairing()
	if err != nil {
		t.Fatal(err)
	}
	q := secretOf(t, p)
	c, err := dial(t, s, q.Get("fp"))
	if err != nil {
		t.Fatal(err)
	}
	send(t, c, map[string]any{"type": "pair", "secret": q.Get("s"), "device": "iPhone 3fa2"})
	token := recv(t, c, "paired")["token"].(string)

	send(t, c, map[string]any{"type": "vocab", "id": "v1"})
	got := recv(t, c, "vocab")
	if got["id"] != "v1" || got["ok"] != true || got["unchanged"] != nil ||
		got["hotwords"] != initial.Hotwords || got["corrections"] != initial.Corrections ||
		got["sha256"] == "" || got["now_ms"] == nil {
		t.Fatalf("v1 answer %v", got)
	}
	sha1 := got["sha256"].(string)
	c.CloseNow()

	h, err := dial(t, s, s.Fingerprint())
	if err != nil {
		t.Fatal(err)
	}
	defer h.CloseNow()
	send(t, h, map[string]any{"type": "hello", "token": token, "device": "iPhone 3fa2"})
	recv(t, h, "hello")

	// Matching if_sha256 returns unchanged with no payload.
	send(t, h, map[string]any{"type": "vocab", "id": "v2", "if_sha256": sha1})
	got = recv(t, h, "vocab")
	if got["id"] != "v2" || got["ok"] != true || got["unchanged"] != true ||
		got["sha256"] != sha1 || got["hotwords"] != nil || got["corrections"] != nil {
		t.Fatalf("v2 unchanged answer %v", got)
	}

	// Updated vocabulary returns new digest and content.
	updated := Vocabulary{
		Hotwords:    "belay\nquickdraw\ncarabiner\n",
		Corrections: "ripple\trepo\nbee lay\tbelay\n",
	}
	vocab.Store(&updated)
	send(t, h, map[string]any{"type": "vocab", "id": "v3", "if_sha256": sha1})
	got = recv(t, h, "vocab")
	if got["id"] != "v3" || got["ok"] != true || got["unchanged"] != nil ||
		got["sha256"] == sha1 || got["corrections"] != updated.Corrections {
		t.Fatalf("v3 updated answer %v", got)
	}

	// Missing id is refused.
	send(t, h, map[string]any{"type": "vocab", "id": ""})
	got = recv(t, h, "vocab")
	if got["ok"] != false || got["code"] != "bad_request" {
		t.Fatalf("missing id answer %v", got)
	}

	// Callback error returns no_vocab.
	boom := errors.New("read failed")
	fail.Store(&boom)
	send(t, h, map[string]any{"type": "vocab", "id": "v4"})
	got = recv(t, h, "vocab")
	if got["ok"] != false || got["code"] != "no_vocab" {
		t.Fatalf("error answer %v", got)
	}

	if strings.Contains(logs.text(), "quickdraw") || strings.Contains(logs.text(), "ripple") {
		t.Fatalf("vocabulary content leaked into log:\n%s", logs.text())
	}
}

// A large vocabulary exceeding MaxTextMessage compresses with raw DEFLATE
// (RFC 1951) and still fits inside MaxTextMessage.
func TestVocabDeflateFallback(t *testing.T) {
	var corr strings.Builder
	for i := range 600 {
		fmt.Fprintf(&corr, "misheard term %03d\tintended term %03d\n", i, i)
	}
	big := Vocabulary{
		Hotwords:    "belay\nquickdraw\n",
		Corrections: corr.String(),
	}
	s := upConfig(t, Config{Vocabulary: func() (Vocabulary, error) { return big, nil }})
	p, err := s.NewPairing()
	if err != nil {
		t.Fatal(err)
	}
	q := secretOf(t, p)
	c, err := dial(t, s, q.Get("fp"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	send(t, c, map[string]any{"type": "pair", "secret": q.Get("s"), "device": "iPhone 3fa2"})
	recv(t, c, "paired")

	send(t, c, map[string]any{"type": "vocab", "id": "big1"})
	got := recv(t, c, "vocab")
	if got["ok"] != true || got["hotwords"] != nil || got["corrections"] != nil {
		t.Fatalf("expected deflate payload, got %v", got)
	}
	encoded, _ := got["deflate"].(string)
	if encoded == "" {
		t.Fatalf("missing deflate field: %v", got)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	inflated, err := io.ReadAll(flate.NewReader(bytes.NewReader(raw)))
	if err != nil {
		t.Fatalf("flate inflate: %v", err)
	}
	var payload struct {
		Hotwords    string `json:"hotwords"`
		Corrections string `json:"corrections"`
	}
	if err := json.Unmarshal(inflated, &payload); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	if payload.Hotwords != big.Hotwords || payload.Corrections != big.Corrections {
		t.Fatalf("round-trip mismatch")
	}
}

// Relay phone sessions receive vocab sealed; a watch one-shot request cannot ask for it.
func TestVocabRelayAndWatchRefused(t *testing.T) {
	r := newStubRoom(t)
	r.s.cfg.Vocabulary = func() (Vocabulary, error) {
		return Vocabulary{Hotwords: "belay\n", Corrections: "ripple\trepo\n"}, nil
	}
	phoneSK, watchSK := r.phone("iPhone A")
	sid := sidOf(1)
	_, sess, _ := r.handshake(sid, phoneSK, `{"type":"hello","device":"iPhone A"}`)
	r.send(sid, sess, map[string]any{"type": "vocab", "id": "rv1"})
	got := records(t, r.waitSent(sid, 2)[1:], sess)
	if got[0]["type"] != "vocab" || got[0]["ok"] != true || got[0]["corrections"] != "ripple\trepo\n" {
		t.Fatalf("relay vocab %v", got[0])
	}

	b, _ := json.Marshal(map[string]any{"type": "vocab", "id": "wv1"})
	var n [wire.NonceLen]byte
	n[0] = 7
	body, pd, err := e2e.SealRequest(r.id.Kem.PublicKey(), r.id.Room, ed25519.PrivateKey(watchSK), uint64(time.Now().UnixMilli()), n, b)
	if err != nil {
		t.Fatal(err)
	}
	r.up(sidOf(2), true)
	r.s.Frame(sidOf(2), body)
	pt, _, err := pd.Finish(r.waitSent(sidOf(2), 1)[0])
	if err != nil {
		t.Fatal(err)
	}
	var rep map[string]any
	json.Unmarshal(pt, &rep)
	if rep["type"] != "reply" || rep["ok"] != false || strings.Contains(string(pt), "ripple") {
		t.Fatalf("watch request answered %s", pt)
	}
}

// When Config.Vocabulary is nil, vocab refuses with no_vocab.
func TestVocabNoneConfigured(t *testing.T) {
	s := upConfig(t, Config{})
	p, err := s.NewPairing()
	if err != nil {
		t.Fatal(err)
	}
	q := secretOf(t, p)
	c, err := dial(t, s, q.Get("fp"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	send(t, c, map[string]any{"type": "pair", "secret": q.Get("s"), "device": "iPhone 3fa2"})
	recv(t, c, "paired")

	send(t, c, map[string]any{"type": "vocab", "id": "v1"})
	got := recv(t, c, "vocab")
	if got["ok"] != false || got["code"] != "no_vocab" || got["hotwords"] != nil {
		t.Fatalf("no_vocab answer %v", got)
	}
}
