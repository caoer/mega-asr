package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// A phone without resume after one that left a partial file (an older build
// put back): it is answered as ever, starts at 0 and arrives whole.
func TestSyncPhoneWithoutResumeAfterAKeptPartial(t *testing.T) {
	dir, _, connect := syncResumeServer(t)
	const rel = "utterances/20260504-091000.wav"
	data := testTake(5*SyncChunkMax + 9)
	ph := connect()
	ph.feed(ph.put("cut", rel, data, true), data, 2*SyncChunkMax)
	ph.put("sent", "utterances/20260504-091000.txt", []byte("x"), true)
	if len(partials(t, dir)) == 0 {
		t.Fatal("no partial file was kept")
	}
	old := connect()
	ack := old.put("old", rel, data, false)
	want := map[string]bool{"type": true, "id": true, "status": true, "path": true, "transfer": true, "chunk_max": true, "now_ms": true}
	for k := range ack {
		if !want[k] {
			t.Errorf("an old phone is answered with %q: %v", k, ack)
		}
	}
	if from := old.feed(ack, data, len(data)); from != 0 {
		t.Fatalf("starts at %d", from)
	}
	if ack := readSyncAck(t, old.ws); ack["status"] != "ok" {
		t.Fatalf("got %v", ack)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "iphone-111d", rel)); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("file differs (%v)", err)
	}
	if ack := old.put("again", rel, data, false); ack["status"] != "exists" {
		t.Fatalf("got %v", ack)
	}
}

func TestSyncSizeLimitDependsOnResume(t *testing.T) {
	_, _, connect := syncResumeServer(t)
	ph := connect()
	for i, c := range []struct {
		size   int
		resume bool
		want   string
	}{
		{64 << 20, false, "ready"}, {64<<20 + 1, false, "error"}, {64<<20 + 1, true, "ready"},
		{SyncMaxFileSize, true, "ready"}, {SyncMaxFileSize + 1, true, "error"},
	} {
		id := fmt.Sprint("size-", i)
		send(t, ph.ws, map[string]any{"type": "sync_put", "id": id, "path": "utterances/20260504-091000.wav",
			"size": c.size, "sha256": shaHex([]byte(id)), "resume": c.resume})
		if ack := readSyncAck(t, ph.ws); ack["id"] != id || ack["status"] != c.want {
			t.Errorf("%d B, resume %v: got %v, want %s", c.size, c.resume, ack, c.want)
		}
	}
}

func TestSyncRefusesOlderMtimeAndEmptyOverwrite(t *testing.T) {
	dir, _, connect := syncResumeServer(t)
	const rel = "labels.jsonl"
	v1 := []byte("{\"take\":\"a\"}\n")
	v2 := []byte("{\"take\":\"a\"}\n{\"take\":\"b\"}\n")
	t1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Second)
	t3 := t2.Add(10 * time.Second)

	// 1. In-flight race: conn A starts v1 (older mtime) before v2 lands; conn B lands v2; A finishes -> refused.
	a, b := connect(), connect()
	send(t, a.ws, map[string]any{"type": "sync_put", "id": "race-v1", "path": rel,
		"size": len(v1), "sha256": shaHex(v1), "mtime_ms": t1.UnixMilli(), "resume": true})
	readyA := readSyncAck(t, a.ws)
	if readyA["status"] != "ready" {
		t.Fatalf("race v1 ready = %v", readyA)
	}
	send(t, b.ws, map[string]any{"type": "sync_put", "id": "race-v2", "path": rel,
		"size": len(v2), "sha256": shaHex(v2), "mtime_ms": t2.UnixMilli(), "resume": true})
	readyB := readSyncAck(t, b.ws)
	b.feed(readyB, v2, len(v2))
	if ack := readSyncAck(t, b.ws); ack["status"] != "ok" {
		t.Fatalf("v2 ack = %v", ack)
	}
	a.feed(readyA, v1, len(v1))
	if ack := readSyncAck(t, a.ws); ack["status"] != "error" || ack["code"] != "stale" {
		t.Fatalf("late v1 commit = %v, want stale", ack)
	}

	// 2. Direct put of older mtime is refused at sync_put.
	send(t, b.ws, map[string]any{"type": "sync_put", "id": "old-put", "path": rel,
		"size": len(v1), "sha256": shaHex(v1), "mtime_ms": t1.UnixMilli(), "resume": true})
	if ack := readSyncAck(t, b.ws); ack["status"] != "error" || ack["code"] != "stale" {
		t.Fatalf("older put = %v, want stale", ack)
	}

	// 3. Direct put of 0-byte file over non-empty file is refused even with newer mtime.
	send(t, b.ws, map[string]any{"type": "sync_put", "id": "empty-put", "path": rel,
		"size": 0, "sha256": shaHex(nil), "mtime_ms": t3.UnixMilli(), "resume": true})
	if ack := readSyncAck(t, b.ws); ack["status"] != "error" || ack["code"] != "stale" {
		t.Fatalf("empty overwrite = %v, want stale", ack)
	}

	got, err := os.ReadFile(filepath.Join(dir, "iphone-111d", rel))
	if err != nil || !bytes.Equal(got, v2) {
		t.Fatalf("file on disk = %q (%v), want v2", got, err)
	}
}

func TestSyncWriteErrorKeepsPartialForResume(t *testing.T) {
	dir, _, connect := syncResumeServer(t)
	const rel = "utterances/20260504-091500.wav"
	data := testTake(4*SyncChunkMax + 500)

	var failOnce atomic.Bool
	failOnce.Store(true)
	origWrite := syncWrite
	t.Cleanup(func() { syncWrite = origWrite })
	syncWrite = func(f *os.File, b []byte) (int, error) {
		off, _ := f.Seek(0, io.SeekCurrent)
		if off == 2*SyncChunkMax && failOnce.CompareAndSwap(true, false) {
			// Simulate a partial write followed by ENOSPC.
			n, _ := f.Write(b[:min(100, len(b))])
			return n, errors.New("no space left on device")
		}
		return f.Write(b)
	}

	ph := connect()
	ack := ph.put("w1", rel, data, true)
	ph.feed(ack, data, 3*SyncChunkMax)
	if errAck := readSyncAck(t, ph.ws); errAck["status"] != "error" || errAck["code"] != "io" {
		t.Fatalf("write failure ack = %v, want io", errAck)
	}
	if len(partials(t, dir)) == 0 {
		t.Fatal("partial was deleted after write error")
	}

	// Space freed: next put resumes from exact pre-error offset and delivers whole file.
	ack2 := ph.put("w2", rel, data, true)
	off, ok := ack2["offset"].(float64)
	if !ok || int(off) != 2*SyncChunkMax {
		t.Fatalf("resumed at %v, want %d (ack=%v)", ack2["offset"], 2*SyncChunkMax, ack2)
	}
	ph.feed(ack2, data, len(data))
	if okAck := readSyncAck(t, ph.ws); okAck["status"] != "ok" {
		t.Fatalf("final ack = %v, want ok", okAck)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "iphone-111d", rel)); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("file mismatch after resume (%v)", err)
	}
}

func TestSyncSequenceErrorKeepsPartialForResume(t *testing.T) {
	dir, _, connect := syncResumeServer(t)
	const rel = "utterances/20260504-092000.wav"
	data := testTake(4*SyncChunkMax + 123)

	ph := connect()
	ack := ph.put("seq1", rel, data, true)
	ph.feed(ack, data, SyncChunkMax)
	tid, err := strconv.ParseUint(ack["transfer"].(string), 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	badChunk, err := SyncChunk{Transfer: tid, Offset: uint32(2 * SyncChunkMax), Last: false,
		Data: data[2*SyncChunkMax : 3*SyncChunkMax]}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := ph.ws.Write(context.Background(), websocket.MessageBinary, badChunk); err != nil {
		t.Fatal(err)
	}
	if errAck := readSyncAck(t, ph.ws); errAck["status"] != "error" || errAck["code"] != "sequence" {
		t.Fatalf("sequence error ack = %v, want sequence", errAck)
	}
	if len(partials(t, dir)) == 0 {
		t.Fatal("partial was deleted on sequence error")
	}
	ack2 := ph.put("seq2", rel, data, true)
	if off := int(ack2["offset"].(float64)); off != SyncChunkMax {
		t.Fatalf("resumed at %d, want %d", off, SyncChunkMax)
	}
}

// Finding 38: a kept partial that already has full length but wrong bytes must
// fail the hash check, restart from 0, and never be committed as ok.
func TestSyncFullLengthCorruptPartialRestartsFromZero(t *testing.T) {
	dir, _, connect := syncResumeServer(t)
	const rel = "utterances/20260504-092500.wav"
	data := testTake(3*SyncChunkMax + 33)
	dst := filepath.Join(dir, "iphone-111d", rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	corrupt := bytes.Repeat([]byte{0x5a}, len(data))
	if bytes.Equal(corrupt, data) {
		t.Fatal("test setup: corrupt equals data")
	}
	part := partialPath(dst, shaHex(data))
	if err := os.WriteFile(part, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}

	ph := connect()
	ack := ph.put("corrupt-full", rel, data, true)
	if ack["status"] != "ready" {
		t.Fatalf("corrupt full-length partial ack = %v, want ready", ack)
	}
	if off, _ := ack["offset"].(float64); off != 0 {
		t.Fatalf("corrupt full-length partial offset = %v, want 0", ack["offset"])
	}
	if _, err := os.Stat(dst); err == nil {
		t.Fatal("corrupt file was committed to dst")
	}

	if from := ph.feed(ack, data, len(data)); from != 0 {
		t.Fatalf("feed started at %d, want 0", from)
	}
	if okAck := readSyncAck(t, ph.ws); okAck["status"] != "ok" {
		t.Fatalf("final ack = %v, want ok", okAck)
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("committed file mismatch (%v)", err)
	}
	if left := partials(t, dir); len(left) != 0 {
		t.Fatalf("partials left behind: %v", left)
	}
}

// Finding 32 (reinstall/restore): a newer, shorter labels.jsonl from a
// reinstalled or restored phone merges with existing rows on the Mac instead
// of wiping them, including on the full-length partial commit path.
func TestSyncLabelsMergePreservesExistingRows(t *testing.T) {
	dir, _, connect := syncResumeServer(t)
	const rel = "labels.jsonl"
	dst := filepath.Join(dir, "iphone-111d", rel)
	ph := connect()

	t1 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(10 * time.Second)
	t3 := t2.Add(10 * time.Second)
	t4 := t3.Add(10 * time.Second)
	t5 := t4.Add(10 * time.Second)

	putLabels := func(id string, body []byte, mt time.Time) {
		t.Helper()
		send(t, ph.ws, map[string]any{"type": "sync_put", "id": id, "path": rel,
			"size": len(body), "sha256": shaHex(body), "mtime_ms": mt.UnixMilli(), "resume": true})
		ack := readSyncAck(t, ph.ws)
		if ack["status"] == "ok" {
			return
		}
		ph.feed(ack, body, len(body))
		if okAck := readSyncAck(t, ph.ws); okAck["status"] != "ok" {
			t.Fatalf("%s final ack = %v, want ok", id, okAck)
		}
	}

	r1 := "{\"id\":\"20261225-010001\",\"ref\":\"one\"}\n"
	r2 := "{\"id\":\"20261225-010002\",\"ref\":\"two\"}\n"
	r3 := "{\"id\":\"20261225-010003\",\"ref\":\"three\"}\n"
	r4 := "{\"id\":\"20261225-010004\",\"ref\":\"four\"}\n"
	r5 := "{\"id\":\"20261225-010005\",\"ref\":\"five\"}\n"

	// 1. Initial sync + normal append keeps exact bytes.
	putLabels("l1", []byte(r1+r2), t1)
	putLabels("l2", []byte(r1+r2+r3), t2)
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != r1+r2+r3 {
		t.Fatalf("after normal append = %q (%v)", got, err)
	}

	// 2. Reinstalled phone sends only r4 with newer mtime -> existing rows preserved.
	putLabels("l3", []byte(r4), t3)
	got, err = os.ReadFile(dst)
	if err != nil || string(got) != r1+r2+r3+r4 {
		t.Fatalf("after reinstall put = %q (%v), want r1..r4", got, err)
	}

	// 3. Second label after reinstall sends r4+r5 -> r4 deduplicated, r5 appended.
	putLabels("l4", []byte(r4+r5), t4)
	got, err = os.ReadFile(dst)
	if err != nil || string(got) != r1+r2+r3+r4+r5 {
		t.Fatalf("after post-reinstall append = %q (%v), want r1..r5", got, err)
	}

	// 4. Full-length partial commit path (have == m.Size) also merges instead of overwriting.
	r6 := "{\"id\":\"20261225-010006\",\"ref\":\"six\"}\n"
	part := partialPath(dst, shaHex([]byte(r6)))
	if err := os.WriteFile(part, []byte(r6), 0o600); err != nil {
		t.Fatal(err)
	}
	send(t, ph.ws, map[string]any{"type": "sync_put", "id": "l5", "path": rel,
		"size": len(r6), "sha256": shaHex([]byte(r6)), "mtime_ms": t5.UnixMilli(), "resume": true})
	if ack := readSyncAck(t, ph.ws); ack["status"] != "ok" {
		t.Fatalf("full-length partial labels ack = %v, want ok", ack)
	}
	got, err = os.ReadFile(dst)
	if err != nil || string(got) != r1+r2+r3+r4+r5+r6 {
		t.Fatalf("after full-length partial merge = %q (%v), want r1..r6", got, err)
	}
	if m, _ := filepath.Glob(filepath.Join(filepath.Dir(dst), ".sync-*")); len(m) != 0 {
		t.Fatalf("temp/partial files left behind: %v", m)
	}
}
