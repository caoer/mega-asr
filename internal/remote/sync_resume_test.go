package remote

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

type syncLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *syncLog) logf(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, a...))
}

func (l *syncLog) has(parts ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		all := true
		for _, p := range parts {
			all = all && strings.Contains(line, p)
		}
		if all {
			return true
		}
	}
	return false
}

type syncPhone struct {
	t  *testing.T
	ws *websocket.Conn
}

func (p syncPhone) put(id, rel string, data []byte, resume bool) map[string]any {
	p.t.Helper()
	m := map[string]any{"type": "sync_put", "id": id, "path": rel, "size": len(data), "sha256": shaHex(data)}
	if resume {
		m["resume"] = true
	}
	send(p.t, p.ws, m)
	for {
		if ack := readSyncAck(p.t, p.ws); ack["id"] == id {
			return ack
		}
	}
}

// feed sends data from the ack's offset up to end, and returns where it started.
func (p syncPhone) feed(ack map[string]any, data []byte, end int) int {
	p.t.Helper()
	if ack["status"] != "ready" {
		p.t.Fatalf("not ready: %v", ack)
	}
	tid, err := strconv.ParseUint(ack["transfer"].(string), 16, 64)
	if err != nil {
		p.t.Fatal(err)
	}
	from := 0
	if o, ok := ack["offset"].(float64); ok {
		from = int(o)
	}
	for off := from; off < end; off += SyncChunkMax {
		to := min(off+SyncChunkMax, end)
		b, err := SyncChunk{Transfer: tid, Offset: uint32(off), Last: to == len(data), Data: data[off:to]}.Encode()
		if err != nil {
			p.t.Fatal(err)
		}
		if err := p.ws.Write(context.Background(), websocket.MessageBinary, b); err != nil {
			p.t.Fatal(err)
		}
	}
	return from
}

func syncResumeServer(t *testing.T) (dir string, log *syncLog, connect func() syncPhone) {
	t.Helper()
	dir, log = t.TempDir(), &syncLog{}
	s := startServerWithSyncLog(t, dir, log.logf)
	p, err := s.NewPairing()
	if err != nil {
		t.Fatal(err)
	}
	ws := syncDial(t, s)
	send(t, ws, map[string]any{"type": "pair", "secret": pairingSecret(t, p), "device": "iPhone 111d"})
	token := readMapSync(t, ws)["token"].(string)
	ws.CloseNow()
	return dir, log, func() syncPhone {
		ws := syncDial(t, s)
		send(t, ws, map[string]any{"type": "hello", "token": token, "device": "iPhone 111d"})
		return syncPhone{t, ws}
	}
}

func syncDial(t *testing.T, s *Server) *websocket.Conn {
	t.Helper()
	ws, err := dial(t, s, s.Fingerprint())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	return ws
}

func partials(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "iphone-111d", "utterances", ".sync-*"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func testTake(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(1)).Read(b)
	return b
}

func TestSyncGoesOnWhereItBrokeOff(t *testing.T) {
	dir, log, connect := syncResumeServer(t)
	const rel = "utterances/20260504-091000.wav"
	data := testTake(20*SyncChunkMax + 77)
	sent := 0
	for i, end := range []int{7 * SyncChunkMax, 15 * SyncChunkMax} {
		ph := connect()
		from := ph.feed(ph.put(fmt.Sprint("cut-", i), rel, data, true), data, end)
		if from != sent {
			t.Fatalf("connection %d starts at %d, want %d", i, from, sent)
		}
		sent = end
		waitFor(t, "bytes on disk", func() bool {
			m := partials(t, dir)
			if len(m) != 1 {
				return false
			}
			st, err := os.Stat(m[0])
			return err == nil && st.Size() == int64(end)
		})
		ph.ws.CloseNow()
		waitFor(t, "the break in the log", func() bool {
			return log.has("20260504-091000.wav broke off at", fmt.Sprintf("%d of %d B", end, len(data)), "(local)")
		})
	}
	ph := connect()
	if from := ph.feed(ph.put("rest", rel, data, true), data, len(data)); from != sent {
		t.Fatalf("last connection starts at %d, want %d", from, sent)
	}
	if ack := readSyncAck(t, ph.ws); ack["status"] != "ok" {
		t.Fatalf("got %v", ack)
	}
	got, err := os.ReadFile(filepath.Join(dir, "iphone-111d", rel))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("file differs (%v)", err)
	}
	if m := partials(t, dir); len(m) != 0 {
		t.Fatalf("left behind: %v", m)
	}
}

func TestSyncNewConnectionTakesOverTheTransfer(t *testing.T) {
	_, _, connect := syncResumeServer(t)
	const rel = "utterances/20260504-091000.wav"
	data := testTake(9 * SyncChunkMax)
	old := connect()
	old.feed(old.put("old", rel, data, true), data, 4*SyncChunkMax)
	old.put("sent", "utterances/20260504-091000.txt", []byte("x"), true) // answered after the chunks
	next := connect()
	if from := next.feed(next.put("new", rel, data, true), data, len(data)); from != 4*SyncChunkMax {
		t.Fatalf("starts at %d", from)
	}
	if ack := readSyncAck(t, next.ws); ack["status"] != "ok" {
		t.Fatalf("got %v", ack)
	}
}

func TestSyncWrongPartialStartsAgain(t *testing.T) {
	dir, _, connect := syncResumeServer(t)
	const rel = "utterances/20260504-091000.wav"
	data := testTake(3 * SyncChunkMax)
	dst := filepath.Join(dir, "iphone-111d", rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	part := partialPath(dst, shaHex(data))
	ph := connect()

	// Wrong bytes: thrown away when the whole hash does not match, then sent whole.
	if err := os.WriteFile(part, make([]byte, SyncChunkMax), 0o600); err != nil {
		t.Fatal(err)
	}
	if from := ph.feed(ph.put("wrong", rel, data, true), data, len(data)); from != SyncChunkMax {
		t.Fatalf("starts at %d", from)
	}
	if ack := readSyncAck(t, ph.ws); ack["code"] != "checksum" {
		t.Fatalf("got %v", ack)
	}
	if _, err := os.Stat(dst); err == nil {
		t.Fatal("a file that does not match is in place")
	}
	if from := ph.feed(ph.put("again", rel, data, true), data, len(data)); from != 0 {
		t.Fatalf("starts at %d", from)
	}
	if ack := readSyncAck(t, ph.ws); ack["status"] != "ok" {
		t.Fatalf("got %v", ack)
	}

	// Every byte was there when the connection ended: put in place without another record.
	if err := os.Remove(dst); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if ack := ph.put("whole", rel, data, true); ack["status"] != "ok" {
		t.Fatalf("got %v", ack)
	}
	if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("file differs (%v)", err)
	}
}

func TestSyncPhoneWithoutResumeStartsAtZero(t *testing.T) {
	dir, log, connect := syncResumeServer(t)
	const rel = "utterances/20260504-091000.wav"
	data := testTake(6 * SyncChunkMax)
	ph := connect()
	ph.feed(ph.put("cut", rel, data, false), data, 2*SyncChunkMax)
	ph.put("sent", "utterances/20260504-091000.txt", []byte("x"), false)
	if !log.has("broke off at", fmt.Sprint(2*SyncChunkMax), "starts again from 0") {
		t.Fatalf("log: %q", log.lines)
	}
	ph.ws.CloseNow()
	waitFor(t, "no partial left", func() bool { return len(partials(t, dir)) == 0 })
	ph = connect()
	ack := ph.put("again", rel, data, false)
	if _, there := ack["offset"]; there {
		t.Fatalf("offset for a phone that cannot use it: %v", ack)
	}
	ph.feed(ack, data, len(data))
	if ack := readSyncAck(t, ph.ws); ack["status"] != "ok" {
		t.Fatalf("got %v", ack)
	}
}

// The last record of a file on one connection meets the same file offered on
// another: whoever is told "ok" or "exists", the whole file is in place then.
func TestSyncSameFileOnTwoConnectionsIsWholeWhenAcknowledged(t *testing.T) {
	for _, resume := range []bool{true, false} {
		dir, _, connect := syncResumeServer(t)
		a, b := connect(), connect()
		for i := range 60 {
			rel := fmt.Sprintf("utterances/20260504-09%04d.wav", i)
			data := append(testTake(2*SyncChunkMax), byte(i))
			ack := a.put(fmt.Sprint("a", i), rel, data, resume)
			whole := func(who string, ack map[string]any) {
				if ack["status"] != "ok" && ack["status"] != "exists" {
					return
				}
				got, err := os.ReadFile(filepath.Join(dir, "iphone-111d", rel))
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("take %d, resume %v: %s is told %q with %d of %d B in place (%v)",
						i, resume, who, ack["status"], len(got), len(data), err)
				}
			}
			offer := make(chan struct{})
			go func() {
				defer close(offer)
				m := map[string]any{"type": "sync_put", "id": fmt.Sprint("b", i), "path": rel, "size": len(data), "sha256": shaHex(data), "resume": resume}
				send(t, b.ws, m)
			}()
			a.feed(ack, data, len(data))
			<-offer
			whole("a", readSyncAck(t, a.ws))
			got := readSyncAck(t, b.ws)
			whole("b", got)
			if got["status"] == "ready" {
				b.feed(got, data, len(data))
				whole("b", readSyncAck(t, b.ws))
			}
			if got, err := os.ReadFile(filepath.Join(dir, "iphone-111d", rel)); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("take %d, resume %v: %d of %d B in the end (%v)", i, resume, len(got), len(data), err)
			}
		}
	}
}
