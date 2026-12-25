package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/caoer/mega-asr/internal/relay/e2e"
	"github.com/caoer/mega-asr/internal/relay/wire"
)

func shaHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func pairingSecret(t *testing.T, p Pairing) string {
	t.Helper()
	u, err := url.Parse(p.URL)
	if err != nil {
		t.Fatal(err)
	}
	q, err := url.ParseQuery(u.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	if s := q.Get("s"); s != "" {
		return s
	}
	t.Fatalf("no secret in pairing URL: %s", p.URL)
	return ""
}

func TestSyncPathAndSlugValidation(t *testing.T) {
	if got := SyncDeviceSlug("iPhone 3fa2"); got != "iphone-3fa2" {
		t.Fatalf("slug = %q, want iphone-3fa2", got)
	}
	if got := SyncDeviceSlug("  !!!"); got != "phone" {
		t.Fatalf("slug = %q, want phone", got)
	}
	valid := []string{
		"labels.jsonl",
		"utterances/20261224-180501.wav",
		"utterances/20261224-180501-2.txt",
		"utterances/20261224-180501.raw.txt",
		"utterances/20261224-180501.events.jsonl",
		"utterances/20261224-180501.input.json",
	}
	for _, p := range valid {
		if err := ValidateSyncPath(p); err != nil {
			t.Errorf("ValidateSyncPath(%q) unexpected error: %v", p, err)
		}
	}
	invalid := []string{
		"",
		"../labels.jsonl",
		"/etc/passwd",
		"utterances/../labels.jsonl",
		"utterances/sub/20261224-180501.wav",
		"utterances/not-a-take.wav",
		"utterances/20261224-180501.sh",
		"utterances/20261224-180501.settings.json",
		"other.jsonl",
	}
	for _, p := range invalid {
		if err := ValidateSyncPath(p); err == nil {
			t.Errorf("ValidateSyncPath(%q) = nil, want error", p)
		}
	}
}

func TestSyncDirectMultiChunkDedupAndErrors(t *testing.T) {
	syncRoot := t.TempDir()
	s := startServerWithSync(t, syncRoot)

	// Pair a phone.
	pair, err := s.NewPairing()
	if err != nil {
		t.Fatal(err)
	}
	ws, err := dial(t, s, s.Fingerprint())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	send(t, ws, map[string]any{"type": "pair", "secret": pairingSecret(t, pair), "device": "iPhone 3fa2"})
	paired := readMapSync(t, ws)
	if paired["type"] != "paired" {
		t.Fatalf("expected paired, got %v", paired)
	}
	token := paired["token"].(string)
	ws.Close(websocket.StatusNormalClosure, "")

	// Reconnect with hello and confirm sync: true is advertised.
	ws, err = dial(t, s, s.Fingerprint())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	send(t, ws, map[string]any{"type": "hello", "token": token, "device": "iPhone 3fa2"})
	hello := readMapSync(t, ws)
	if hello["type"] != "hello" || hello["sync"] != true {
		t.Fatalf("expected hello with sync=true, got %v", hello)
	}

	// 1. Transfer a multi-chunk WAV (>40 KiB, 4 chunks) + preserve mtime.
	wav := bytes.Repeat([]byte{0x12, 0x34, 0x56, 0x78}, 10_500) // 42,000 bytes
	mtime := time.Date(2026, 12, 24, 18, 5, 1, 0, time.UTC)
	syncFileDirect(t, ws, "req-wav", "utterances/20261224-180501.wav", wav, mtime)

	dstWav := filepath.Join(syncRoot, "iphone-3fa2", "utterances", "20261224-180501.wav")
	got, err := os.ReadFile(dstWav)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, wav) {
		t.Fatalf("wav bytes mismatch: got %d want %d", len(got), len(wav))
	}
	st, err := os.Stat(dstWav)
	if err != nil {
		t.Fatal(err)
	}
	if !st.ModTime().UTC().Equal(mtime) {
		t.Fatalf("mtime = %v, want %v", st.ModTime().UTC(), mtime)
	}

	// 2. Same file again -> immediate exists, no binary chunks needed.
	send(t, ws, map[string]any{
		"type": "sync_put", "id": "req-dedup", "path": "utterances/20261224-180501.wav",
		"size": len(wav), "sha256": shaHex(wav), "mtime_ms": mtime.UnixMilli(),
	})
	ack := readSyncAck(t, ws)
	if ack["status"] != "exists" || ack["id"] != "req-dedup" {
		t.Fatalf("expected exists ack, got %v", ack)
	}

	// 3. Zero-byte file (empty transcript) -> immediate ok.
	send(t, ws, map[string]any{
		"type": "sync_put", "id": "req-empty", "path": "utterances/20261224-180501.txt",
		"size": 0, "sha256": shaHex(nil), "mtime_ms": mtime.UnixMilli(),
	})
	ack = readSyncAck(t, ws)
	if ack["status"] != "ok" {
		t.Fatalf("expected ok for empty file, got %v", ack)
	}

	// 4. Update labels.jsonl twice -> second overwrites atomically.
	syncFileDirect(t, ws, "req-lbl-1", "labels.jsonl", []byte("{\"take\":\"20261224-180501\"}\n"), mtime)
	syncFileDirect(t, ws, "req-lbl-2", "labels.jsonl", []byte("{\"take\":\"20261224-180501\"}\n{\"take\":\"20261224-180502\"}\n"), mtime)
	gotLbl, err := os.ReadFile(filepath.Join(syncRoot, "iphone-3fa2", "labels.jsonl"))
	if err != nil || !bytes.Contains(gotLbl, []byte("20261224-180502")) {
		t.Fatalf("labels.jsonl not updated: %q err=%v", gotLbl, err)
	}

	// 5. Path traversal refused.
	send(t, ws, map[string]any{
		"type": "sync_put", "id": "req-bad-path", "path": "../escape.txt",
		"size": 3, "sha256": shaHex([]byte("bad")),
	})
	ack = readSyncAck(t, ws)
	if ack["status"] != "error" || ack["code"] != "bad_request" {
		t.Fatalf("expected bad_request for traversal, got %v", ack)
	}

	// 6. Bad SHA-256 refused and leaves no partial file.
	badTarget := "utterances/20261224-180502.txt"
	send(t, ws, map[string]any{
		"type": "sync_put", "id": "req-bad-sha", "path": badTarget,
		"size": 5, "sha256": shaHex([]byte("other")),
	})
	ready := readSyncAck(t, ws)
	if ready["status"] != "ready" {
		t.Fatalf("expected ready, got %v", ready)
	}
	tid, err := strconv.ParseUint(ready["transfer"].(string), 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	chunk, err := SyncChunk{Transfer: tid, Offset: 0, Last: true, Data: []byte("hello")}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(context.Background(), websocket.MessageBinary, chunk); err != nil {
		t.Fatal(err)
	}
	ack = readSyncAck(t, ws)
	if ack["status"] != "error" || ack["code"] != "checksum" {
		t.Fatalf("expected checksum error, got %v", ack)
	}
	if _, err := os.Stat(filepath.Join(syncRoot, "iphone-3fa2", filepath.FromSlash(badTarget))); !os.IsNotExist(err) {
		t.Fatalf("bad checksum file should not exist, err=%v", err)
	}

	// 7. Mid-transfer disconnect cleans up temp file.
	dropTarget := "utterances/20261224-180503.wav"
	send(t, ws, map[string]any{
		"type": "sync_put", "id": "req-drop", "path": dropTarget,
		"size": 100, "sha256": shaHex(bytes.Repeat([]byte("a"), 100)),
	})
	ready = readSyncAck(t, ws)
	tid, _ = strconv.ParseUint(ready["transfer"].(string), 16, 64)
	chunk, _ = SyncChunk{Transfer: tid, Offset: 0, Last: false, Data: bytes.Repeat([]byte("a"), 10)}.Encode()
	_ = ws.Write(context.Background(), websocket.MessageBinary, chunk)
	ws.Close(websocket.StatusNormalClosure, "bye")

	waitFor(t, "temp file cleanup", func() bool {
		tmps, _ := filepath.Glob(filepath.Join(syncRoot, "iphone-3fa2", "utterances", ".sync-*.tmp"))
		return len(tmps) == 0
	})
}

func TestSyncOverE2ERelay(t *testing.T) {
	syncRoot := t.TempDir()
	s, err := New(Config{
		Listen:  "127.0.0.1:0",
		State:   t.TempDir(),
		Name:    "studio-test",
		Takes:   &fakeTakes{},
		SyncDir: syncRoot,
		Logf:    t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tagKey := bytes.Repeat([]byte{0x42}, 32)
	id, err := NewIdentity(tagKey)
	if err != nil {
		t.Fatal(err)
	}
	link := newStubLink()
	s.AttachRelay(ctx, Relay{URL: "https://voice.example", RoomTagKey: tagKey, Identity: id, Link: link})
	s.LinkUp(nil)

	_, phoneSK, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	phonePK := phoneSK.Public().(ed25519.PublicKey)
	s.mu.Lock()
	s.phones = append(s.phones, &phone{Name: "iPhone 3fa2", TokenHash: "h", SigPK: wire.B64(phonePK)})
	s.mu.Unlock()

	var sid wire.SID
	copy(sid[:], []byte{1, 2, 3, 4, 5, 6, 7, 8})
	s.Peer(wire.Peer{SID: sid, Role: wire.RolePhone, Key: phonePK, Up: true})

	params := e2e.Phone(id.Room, sid)
	helloReq, _ := json.Marshal(map[string]any{"type": "hello", "device": "iPhone 3fa2"})
	hs, pend, err := e2e.Begin(id.Kem.PublicKey(), params, phoneSK, helloReq)
	if err != nil {
		t.Fatal(err)
	}
	s.Frame(sid, hs)
	var cursor int
	replyFrame := nextStubFrame(t, link, sid, &cursor)
	replyJSON, sess, err := pend.Finish(replyFrame)
	if err != nil {
		t.Fatal(err)
	}
	var hello map[string]any
	if err := json.Unmarshal(replyJSON, &hello); err != nil {
		t.Fatal(err)
	}
	if hello["type"] != "hello" || hello["sync"] != true {
		t.Fatalf("relay hello = %v, want sync=true", hello)
	}

	// Send a 30 KiB WAV over sealed E2E relay records (kind 0x01 + kind 0x03).
	wav := bytes.Repeat([]byte{0xaa, 0xbb, 0xcc}, 10_000)
	putReq, _ := json.Marshal(map[string]any{
		"type": "sync_put", "id": "r1", "path": "utterances/20261224-181000.wav",
		"size": len(wav), "sha256": shaHex(wav),
	})
	sealed, err := sess.Seal(e2e.KindJSON, putReq)
	if err != nil {
		t.Fatal(err)
	}
	s.Frame(sid, sealed)

	readyMsg := readRelaySyncAck(t, link, sid, sess, &cursor)
	if readyMsg["status"] != "ready" {
		t.Fatalf("relay sync_put ack = %v", readyMsg)
	}
	tid, err := strconv.ParseUint(readyMsg["transfer"].(string), 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	chunkMax := int(readyMsg["chunk_max"].(float64))
	for off := 0; off < len(wav); off += chunkMax {
		end := min(off+chunkMax, len(wav))
		last := end == len(wav)
		raw, err := SyncChunk{Transfer: tid, Offset: uint32(off), Last: last, Data: wav[off:end]}.Encode()
		if err != nil {
			t.Fatal(err)
		}
		sealedChunk, err := sess.Seal(SyncKind, raw[1:])
		if err != nil {
			t.Fatal(err)
		}
		s.Frame(sid, sealedChunk)
	}

	okMsg := readRelaySyncAck(t, link, sid, sess, &cursor)
	if okMsg["status"] != "ok" {
		t.Fatalf("relay final sync_ack = %v", okMsg)
	}
	got, err := os.ReadFile(filepath.Join(syncRoot, "iphone-3fa2", "utterances", "20261224-181000.wav"))
	if err != nil || !bytes.Equal(got, wav) {
		t.Fatalf("relay synced wav mismatch: err=%v len=%d", err, len(got))
	}
	s.Peer(wire.Peer{SID: sid, Role: wire.RolePhone, Key: phonePK, Up: false})
}

func startServerWithSync(t *testing.T, syncDir string) *Server {
	t.Helper()
	return startServerWithSyncLog(t, syncDir, t.Logf)
}

func startServerWithSyncLog(t *testing.T, syncDir string, logf func(string, ...any)) *Server {
	t.Helper()
	s, err := New(Config{
		Listen:  "127.0.0.1:0",
		State:   t.TempDir(),
		Name:    "studio-sync-test",
		Takes:   &fakeTakes{},
		SyncDir: syncDir,
		Logf:    logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Serve(ctx)
	}()
	t.Cleanup(func() {
		s.mu.Lock()
		var sockets []*websocket.Conn
		for c := range s.conns {
			if w, ok := c.sess.(*wsSession); ok {
				sockets = append(sockets, w.ws)
			}
		}
		s.mu.Unlock()
		for _, c := range sockets {
			c.CloseNow()
		}
		cancel()
		<-done
	})
	waitFor(t, "sync server listen", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.addr != ""
	})
	return s
}

func readMapSync(t *testing.T, ws *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, b, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func readSyncAck(t *testing.T, ws *websocket.Conn) map[string]any {
	t.Helper()
	for {
		m := readMapSync(t, ws)
		if m["type"] == "sync_ack" {
			return m
		}
	}
}

func nextStubFrame(t *testing.T, link *stubLink, sid wire.SID, cursor *int) []byte {
	t.Helper()
	var payload []byte
	waitFor(t, "relay frame", func() bool {
		link.mu.Lock()
		defer link.mu.Unlock()
		for *cursor < len(link.frames) {
			f := link.frames[*cursor]
			*cursor++
			gotSID, body, err := wire.SplitSID(f)
			if err == nil && gotSID == sid {
				payload = body
				return true
			}
		}
		return false
	})
	return payload
}

func readRelaySyncAck(t *testing.T, link *stubLink, sid wire.SID, sess *e2e.Session, cursor *int) map[string]any {
	t.Helper()
	for {
		frame := nextStubFrame(t, link, sid, cursor)
		kind, payload, err := sess.Open(frame)
		if err != nil {
			t.Fatal(err)
		}
		if kind != e2e.KindJSON {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(payload, &m); err != nil {
			t.Fatal(err)
		}
		if m["type"] == "sync_ack" {
			return m
		}
	}
}

func syncFileDirect(t *testing.T, ws *websocket.Conn, id, rel string, data []byte, mtime time.Time) {
	t.Helper()
	send(t, ws, map[string]any{
		"type": "sync_put", "id": id, "path": rel,
		"size": len(data), "sha256": shaHex(data), "mtime_ms": mtime.UnixMilli(),
	})
	ready := readSyncAck(t, ws)
	if ready["status"] != "ready" {
		t.Fatalf("%s: expected ready, got %v", id, ready)
	}
	tid, err := strconv.ParseUint(ready["transfer"].(string), 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	chunkMax := int(ready["chunk_max"].(float64))
	for off := 0; off < len(data); off += chunkMax {
		end := min(off+chunkMax, len(data))
		last := end == len(data)
		chunk, err := SyncChunk{Transfer: tid, Offset: uint32(off), Last: last, Data: data[off:end]}.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if err := ws.Write(context.Background(), websocket.MessageBinary, chunk); err != nil {
			t.Fatal(err)
		}
	}
	ok := readSyncAck(t, ws)
	if ok["status"] != "ok" || ok["id"] != id {
		t.Fatalf("%s: expected ok, got %v", id, ok)
	}
}
