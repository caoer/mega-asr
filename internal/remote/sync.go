package remote

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	// SyncKind is the binary record kind for phone->Mac synced take file chunks
	// (relay/PROTOCOL.md § 7.4). Plaintext layout:
	//   kind(1 = 0x03) | transfer_id(8 BE) | offset(u32 BE) | flags(1, bit 0 = last) | data
	SyncKind        byte = 0x03
	SyncHeader           = 14 // Includes kind.
	SyncChunkMax         = 12 * 1024
	SyncMaxRecord        = SyncHeader + SyncChunkMax
	SyncMaxFileSize      = 64 << 20 // 64 MiB (>33 min of 16 kHz mono WAV).
)

var (
	syncTakeID = regexp.MustCompile(`^\d{8}-\d{6}(-\d+)?$`)
	syncExts   = []string{".events.jsonl", ".input.json", ".raw.txt", ".wav", ".txt"}
	emptySHA   = hex.EncodeToString(sha256.New().Sum(nil))
)

// SyncChunk is one binary file-transfer record, plaintext including kind.
type SyncChunk struct {
	Transfer uint64
	Offset   uint32
	Last     bool
	Data     []byte
}

func (c SyncChunk) Encode() ([]byte, error) {
	if len(c.Data) > SyncChunkMax {
		return nil, errors.New("sync chunk exceeds SyncChunkMax")
	}
	b := make([]byte, SyncHeader+len(c.Data))
	b[0] = SyncKind
	binary.BigEndian.PutUint64(b[1:9], c.Transfer)
	binary.BigEndian.PutUint32(b[9:13], c.Offset)
	if c.Last {
		b[13] = 1
	}
	copy(b[SyncHeader:], c.Data)
	return b, nil
}

func DecodeSyncChunk(b []byte) (SyncChunk, error) {
	var c SyncChunk
	if len(b) < SyncHeader || len(b) > SyncMaxRecord {
		return c, errors.New("sync chunk size")
	}
	if b[0] != SyncKind {
		return c, errors.New("sync chunk kind")
	}
	if b[13]&0xfe != 0 {
		return c, errors.New("sync chunk flags")
	}
	c.Transfer = binary.BigEndian.Uint64(b[1:9])
	c.Offset = binary.BigEndian.Uint32(b[9:13])
	c.Last = b[13] == 1
	c.Data = b[SyncHeader:]
	return c, nil
}

type syncAckMsg struct {
	Type     string `json:"type"` // sync_ack
	ID       string `json:"id"`
	Status   string `json:"status"` // exists, ready, ok, error
	Path     string `json:"path,omitempty"`
	Transfer string `json:"transfer,omitempty"`
	ChunkMax int    `json:"chunk_max,omitempty"`
	Code     string `json:"code,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type syncTransfer struct {
	id       string
	transfer uint64
	rel      string
	dst      string
	tmp      string
	f        *os.File
	hash     hash.Hash
	size     int64
	written  int64
	wantSHA  string
	mtime    time.Time
}

func (t *syncTransfer) abort() {
	if t == nil {
		return
	}
	if t.f != nil {
		_ = t.f.Close()
		t.f = nil
	}
	if t.tmp != "" {
		_ = os.Remove(t.tmp)
		t.tmp = ""
	}
}

// SyncDeviceSlug maps an authenticated phone device name (e.g. "iPhone 111d")
// to a stable, filesystem-safe directory name ("iphone-111d").
func SyncDeviceSlug(name string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "phone"
	}
	return s
}

// ValidateSyncPath admits only labels.jsonl and take files under utterances/.
func ValidateSyncPath(rel string) error {
	if rel == "labels.jsonl" {
		return nil
	}
	if strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") || path.Clean(rel) != rel {
		return errors.New("invalid sync path")
	}
	if !strings.HasPrefix(rel, "utterances/") {
		return errors.New("sync path must be labels.jsonl or under utterances/")
	}
	name := strings.TrimPrefix(rel, "utterances/")
	if strings.Contains(name, "/") {
		return errors.New("nested path under utterances/")
	}
	for _, ext := range syncExts {
		if strings.HasSuffix(name, ext) {
			id := strings.TrimSuffix(name, ext)
			if syncTakeID.MatchString(id) {
				return nil
			}
			return errors.New("invalid take id in sync path")
		}
	}
	return errors.New("unsupported file extension")
}

func isValidHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func fileMatches(dst string, wantSize int64, wantSHA string) bool {
	st, err := os.Stat(dst)
	if err != nil || !st.Mode().IsRegular() || st.Size() != wantSize {
		return false
	}
	f, err := os.Open(dst)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == wantSHA
}

func syncDir(path string) {
	if d, err := os.Open(path); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}

func commitAtomic(tmp, dst string, mtime time.Time) error {
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	if !mtime.IsZero() {
		_ = os.Chtimes(tmp, mtime, mtime)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	syncDir(filepath.Dir(dst))
	return nil
}

func (s *Server) syncPut(c *conn, m inMsg) any {
	errAck := func(code, reason string) syncAckMsg {
		return syncAckMsg{Type: "sync_ack", ID: m.ID, Status: "error", Path: m.Path, Code: code, Reason: reason}
	}
	if m.ID == "" || len(m.ID) > 128 {
		return errAck("bad_request", "missing or invalid id")
	}
	if s.cfg.SyncDir == "" {
		return errAck("disabled", "phone take sync is not enabled on this Mac")
	}
	if err := ValidateSyncPath(m.Path); err != nil {
		return errAck("bad_request", err.Error())
	}
	if m.Size < 0 || m.Size > SyncMaxFileSize {
		return errAck("bad_request", "file size out of bounds")
	}
	sha := strings.ToLower(strings.TrimSpace(m.SHA256))
	if !isValidHexSHA256(sha) {
		return errAck("bad_request", "invalid sha256")
	}
	var mtime time.Time
	if m.MtimeMS > 0 {
		mtime = time.UnixMilli(m.MtimeMS)
	}

	root := filepath.Join(s.cfg.SyncDir, SyncDeviceSlug(c.name()))
	dst := filepath.Join(root, filepath.FromSlash(m.Path))

	c.syncMu.Lock()
	if c.sync != nil {
		c.sync.abort()
		c.sync = nil
	}
	c.syncMu.Unlock()

	if fileMatches(dst, m.Size, sha) {
		return syncAckMsg{Type: "sync_ack", ID: m.ID, Status: "exists", Path: m.Path}
	}

	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return errAck("io", err.Error())
	}
	if m.Size == 0 {
		if sha != emptySHA {
			return errAck("checksum", "zero-byte file sha256 mismatch")
		}
		f, err := os.CreateTemp(dir, ".sync-*.tmp")
		if err != nil {
			return errAck("io", err.Error())
		}
		tmp := f.Name()
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			_ = os.Remove(tmp)
			return errAck("io", err.Error())
		}
		if err := commitAtomic(tmp, dst, mtime); err != nil {
			_ = os.Remove(tmp)
			return errAck("io", err.Error())
		}
		s.logf("remote: synced %s (0 B) from %q", m.Path, c.name())
		return syncAckMsg{Type: "sync_ack", ID: m.ID, Status: "ok", Path: m.Path}
	}

	var tidBytes [8]byte
	if _, err := rand.Read(tidBytes[:]); err != nil {
		return errAck("io", err.Error())
	}
	tid := binary.BigEndian.Uint64(tidBytes[:])
	f, err := os.CreateTemp(dir, ".sync-*.tmp")
	if err != nil {
		return errAck("io", err.Error())
	}
	tr := &syncTransfer{
		id:       m.ID,
		transfer: tid,
		rel:      m.Path,
		dst:      dst,
		tmp:      f.Name(),
		f:        f,
		hash:     sha256.New(),
		size:     m.Size,
		wantSHA:  sha,
		mtime:    mtime,
	}

	c.syncMu.Lock()
	select {
	case <-c.done:
		c.syncMu.Unlock()
		tr.abort()
		return errAck("closed", "connection closed")
	default:
	}
	if c.sync != nil {
		c.sync.abort()
	}
	c.sync = tr
	c.syncMu.Unlock()

	return syncAckMsg{
		Type:     "sync_ack",
		ID:       m.ID,
		Status:   "ready",
		Path:     m.Path,
		Transfer: fmt.Sprintf("%016x", tid),
		ChunkMax: SyncChunkMax,
	}
}

func (s *Server) feedSync(c *conn, payload []byte) {
	chunk, err := DecodeSyncChunk(append([]byte{SyncKind}, payload...))
	c.syncMu.Lock()
	tr := c.sync
	if tr == nil {
		c.syncMu.Unlock()
		return
	}
	failLocked := func(code, reason string) {
		id, rel := tr.id, tr.rel
		tr.abort()
		c.sync = nil
		c.syncMu.Unlock()
		s.queue(c, syncAckMsg{Type: "sync_ack", ID: id, Status: "error", Path: rel, Code: code, Reason: reason})
	}
	if err != nil {
		failLocked("bad_request", err.Error())
		return
	}
	if chunk.Transfer != tr.transfer {
		// Ignore chunks from a superseded/stale transfer without aborting the active one.
		c.syncMu.Unlock()
		return
	}
	if int64(chunk.Offset) != tr.written {
		failLocked("sequence", fmt.Sprintf("offset %d != written %d", chunk.Offset, tr.written))
		return
	}
	if tr.written+int64(len(chunk.Data)) > tr.size {
		failLocked("size", "chunk exceeds declared size")
		return
	}
	if len(chunk.Data) > 0 {
		if _, err := tr.f.Write(chunk.Data); err != nil {
			failLocked("io", err.Error())
			return
		}
		_, _ = tr.hash.Write(chunk.Data)
		tr.written += int64(len(chunk.Data))
	}
	if !chunk.Last {
		c.syncMu.Unlock()
		return
	}
	// Detach transfer before final commit so close() cannot double-remove.
	c.sync = nil
	c.syncMu.Unlock()

	if tr.written != tr.size {
		id, rel := tr.id, tr.rel
		tr.abort()
		s.queue(c, syncAckMsg{Type: "sync_ack", ID: id, Status: "error", Path: rel, Code: "size", Reason: fmt.Sprintf("got %d bytes, want %d", tr.written, tr.size)})
		return
	}
	gotSHA := hex.EncodeToString(tr.hash.Sum(nil))
	if gotSHA != tr.wantSHA {
		id, rel := tr.id, tr.rel
		tr.abort()
		s.queue(c, syncAckMsg{Type: "sync_ack", ID: id, Status: "error", Path: rel, Code: "checksum", Reason: "sha256 mismatch"})
		return
	}
	if err := errors.Join(tr.f.Sync(), tr.f.Close()); err != nil {
		tr.f = nil
		id, rel := tr.id, tr.rel
		tr.abort()
		s.queue(c, syncAckMsg{Type: "sync_ack", ID: id, Status: "error", Path: rel, Code: "io", Reason: err.Error()})
		return
	}
	tr.f = nil
	if err := commitAtomic(tr.tmp, tr.dst, tr.mtime); err != nil {
		id, rel := tr.id, tr.rel
		tr.abort()
		s.queue(c, syncAckMsg{Type: "sync_ack", ID: id, Status: "error", Path: rel, Code: "io", Reason: err.Error()})
		return
	}
	tr.tmp = ""
	s.logf("remote: synced %s (%d B) from %q", tr.rel, tr.size, c.name())
	s.queue(c, syncAckMsg{Type: "sync_ack", ID: tr.id, Status: "ok", Path: tr.rel})
}
