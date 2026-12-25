package remote

import (
	"bytes"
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
	SyncMaxFileSize      = 1 << 30 // 9 hours of 16 kHz mono WAV; the app can record without a limit.
	// A phone that starts every transfer at 0 is refused a larger file, and goes on to its
	// other takes: over the relay it would hold them up without ever finishing it.
	syncMaxWithoutResume = 64 << 20
)

var (
	syncTakeID = regexp.MustCompile(`^\d{8}-\d{6}(-\d+)?$`)
	syncExts   = []string{".events.jsonl", ".input.json", ".raw.txt", ".wav", ".txt"}
	emptySHA   = hex.EncodeToString(sha256.New().Sum(nil))
	syncWrite  = func(f *os.File, b []byte) (int, error) { return f.Write(b) }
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
	Offset   int64  `json:"offset,omitempty"` // ready: the byte to go on from, to a phone that said resume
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
	resume   bool // tmp is kept when the transfer breaks off, and the next one goes on from there
	broke    func(why string, kept bool)
}

// breakOff ends a transfer whose bytes so far are good: the partial file stays
// for a phone that can go on from it.
func (t *syncTransfer) breakOff(why string) {
	if t.broke != nil {
		t.broke(why, t.resume)
	}
	if t.resume {
		t.tmp = ""
	}
	t.abort()
}

func (t *syncTransfer) abort() {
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

// partialPath is where the bytes of dst with this hash wait for the rest.
func partialPath(dst, sha string) string {
	return filepath.Join(filepath.Dir(dst), ".sync-"+filepath.Base(dst)+"-"+sha[:16]+".part")
}

// removeOldPartials drops dst's partial files of other contents than keep (the
// phone's file changed), and any partial untouched for 30 days.
func removeOldPartials(dst, keep string) {
	dir := filepath.Dir(dst)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".sync-") || !strings.HasSuffix(e.Name(), ".part") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if p == keep {
			continue
		}
		old := strings.HasPrefix(e.Name(), ".sync-"+filepath.Base(dst)+"-")
		if !old {
			st, err := e.Info()
			old = err == nil && time.Since(st.ModTime()) > 30*24*time.Hour
		}
		if old {
			_ = os.Remove(p)
		}
	}
}

// openPartial opens the partial file at p for writing after the bytes it
// holds, and hashes those; one longer than size starts again from 0.
func openPartial(p string, size int64) (*os.File, hash.Hash, int64, error) {
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, nil, 0, err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err == nil && n > size {
		h.Reset()
		n = 0
		if err = f.Truncate(0); err == nil {
			_, err = f.Seek(0, io.SeekStart)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, 0, err
	}
	return f, h, n, nil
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

// mergeLabels preserves existing rows in dst when a reinstalled or restored
// phone sends a shorter or diverged labels.jsonl. Existing rows stay in order
// and unseen incoming lines are appended; when dst does not exist or incoming
// already starts with existing (normal append), tmp is committed directly.
func mergeLabels(dst, tmp string, mtime time.Time) error {
	st, err := os.Stat(dst)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return commitAtomic(tmp, dst, mtime)
		}
		return err
	}
	if !st.Mode().IsRegular() || st.Size() == 0 {
		return commitAtomic(tmp, dst, mtime)
	}
	existing, err := os.ReadFile(dst)
	if err != nil {
		return err
	}
	incoming, err := os.ReadFile(tmp)
	if err != nil {
		return err
	}
	if bytes.HasPrefix(incoming, existing) {
		return commitAtomic(tmp, dst, mtime)
	}

	var buf bytes.Buffer
	seen := make(map[string]struct{})
	addLines := func(b []byte) {
		for _, raw := range bytes.Split(b, []byte{'\n'}) {
			line := string(bytes.TrimRight(raw, "\r"))
			if strings.TrimSpace(line) == "" {
				continue
			}
			if _, ok := seen[line]; ok {
				continue
			}
			seen[line] = struct{}{}
			buf.WriteString(line)
			buf.WriteByte('\n')
		}
	}
	addLines(existing)
	addLines(incoming)

	mergedMtime := mtime
	if mergedMtime.IsZero() || mergedMtime.Before(st.ModTime()) {
		mergedMtime = st.ModTime()
	}
	f, err := os.CreateTemp(filepath.Dir(dst), ".sync-merge-*.tmp")
	if err != nil {
		return err
	}
	mergedTmp := f.Name()
	if _, err := f.Write(buf.Bytes()); err != nil {
		_ = f.Close()
		_ = os.Remove(mergedTmp)
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		_ = os.Remove(mergedTmp)
		return err
	}
	if err := commitAtomic(mergedTmp, dst, mergedMtime); err != nil {
		_ = os.Remove(mergedTmp)
		return err
	}
	_ = os.Remove(tmp)
	return nil
}

// stalePut reports why dst in place should not be overwritten by a put of size
// and mtime: an empty file never replaces a non-empty one, and an older mtime
// never replaces a newer one.
func stalePut(dst string, size int64, mtime time.Time) string {
	st, err := os.Stat(dst)
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	if size == 0 && st.Size() > 0 {
		return "refusing to overwrite non-empty file with empty file"
	}
	if !mtime.IsZero() && mtime.Before(st.ModTime().Truncate(time.Millisecond)) {
		return "file on Mac is newer"
	}
	return ""
}

func (s *Server) syncPut(c *conn, m inMsg) any {
	errAck := func(code, reason string) syncAckMsg {
		s.logf("remote: sync of %q from %q refused (%s): %s", m.Path, c.name(), code, reason)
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
	if m.Size < 0 || m.Size > SyncMaxFileSize || !m.Resume && m.Size > syncMaxWithoutResume {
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

	// One put at a time: two connections of a phone may offer the same file.
	s.syncOpen.Lock()
	defer s.syncOpen.Unlock()
	partial := partialPath(dst, sha)
	c.dropSync("the phone went on to another file", "")
	if o := s.syncOwner[partial]; o != nil && o != c {
		if old := o.dropSync("the phone connected again", partial); old != nil {
			s.queue(o, syncAckMsg{Type: "sync_ack", ID: old.id, Status: "error", Path: old.rel,
				Code: "closed", Reason: "another connection goes on with this file"})
		}
	}
	delete(s.syncOwner, partial)
	for p, o := range s.syncOwner {
		select {
		case <-o.done:
			o.dropSync("connection closed", "")
			delete(s.syncOwner, p)
		default:
		}
	}

	if fileMatches(dst, m.Size, sha) {
		removeOldPartials(dst, "")
		return syncAckMsg{Type: "sync_ack", ID: m.ID, Status: "exists", Path: m.Path}
	}
	if why := stalePut(dst, m.Size, mtime); why != "" {
		return errAck("stale", why)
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
	removeOldPartials(dst, partial)
	if !m.Resume {
		_ = os.Remove(partial)
	}
	f, h, have, err := openPartial(partial, m.Size)
	if err != nil {
		return errAck("io", err.Error())
	}
	tr := &syncTransfer{
		id:       m.ID,
		transfer: tid,
		rel:      m.Path,
		dst:      dst,
		tmp:      partial,
		f:        f,
		hash:     h,
		size:     m.Size,
		written:  have,
		wantSHA:  sha,
		mtime:    mtime,
		resume:   m.Resume,
	}
	link := "local"
	if c.relay {
		link = "relay"
	}
	name := c.name()
	tr.broke = func(why string, kept bool) {
		next := "starts again from 0"
		if kept {
			next = "goes on from there"
		}
		s.logf("remote: sync of %s broke off at %d of %d B from %q (%s): %s; the next one %s",
			tr.rel, tr.written, tr.size, name, link, why, next)
	}
	if have == m.Size {
		// Every byte had arrived; the connection ended before the file was in place.
		if hex.EncodeToString(h.Sum(nil)) == sha {
			if code, err := tr.commit(); err != nil {
				return errAck(code, err.Error())
			}
			s.logf("remote: synced %s (%d B) from %q", m.Path, m.Size, name)
			return syncAckMsg{Type: "sync_ack", ID: m.ID, Status: "ok", Path: m.Path}
		}
		h.Reset()
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			tr.abort()
			return errAck("io", err.Error())
		}
		if err := f.Truncate(0); err != nil {
			tr.abort()
			return errAck("io", err.Error())
		}
		tr.written, have = 0, 0
	}

	c.syncMu.Lock()
	select {
	case <-c.done:
		tr.breakOff("connection closed")
		c.syncMu.Unlock()
		return errAck("closed", "connection closed")
	default:
	}
	c.sync = tr
	c.syncMu.Unlock()
	if s.syncOwner == nil {
		s.syncOwner = map[string]*conn{}
	}
	s.syncOwner[partial] = c

	return syncAckMsg{
		Type:     "sync_ack",
		ID:       m.ID,
		Status:   "ready",
		Path:     m.Path,
		Transfer: fmt.Sprintf("%016x", tid),
		ChunkMax: SyncChunkMax,
		Offset:   have,
	}
}

// dropSync breaks off the connection's transfer and returns it; with partial,
// only when it writes that file.
func (c *conn) dropSync(why, partial string) *syncTransfer {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	t := c.sync
	if t == nil || partial != "" && t.tmp != partial {
		return nil
	}
	t.breakOff(why)
	c.sync = nil
	return t
}

// commit puts the whole, checked file in place.
func (t *syncTransfer) commit() (code string, err error) {
	err = errors.Join(t.f.Sync(), t.f.Close())
	t.f = nil
	if err == nil {
		if t.rel == "labels.jsonl" {
			err = mergeLabels(t.dst, t.tmp, t.mtime)
		} else {
			err = commitAtomic(t.tmp, t.dst, t.mtime)
		}
	}
	if err != nil {
		if !t.resume {
			t.abort()
		} else {
			t.tmp = ""
		}
		return "io", err
	}
	t.tmp = ""
	return "", nil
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
		s.logf("remote: sync of %s from %q failed at %d of %d B (%s): %s; the next one starts again from 0", rel, c.name(), tr.written, tr.size, code, reason)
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
		id, rel, why := tr.id, tr.rel, fmt.Sprintf("offset %d != written %d", chunk.Offset, tr.written)
		tr.breakOff(why)
		c.sync = nil
		c.syncMu.Unlock()
		s.queue(c, syncAckMsg{Type: "sync_ack", ID: id, Status: "error", Path: rel, Code: "sequence", Reason: why})
		return
	}
	if tr.written+int64(len(chunk.Data)) > tr.size {
		failLocked("size", "chunk exceeds declared size")
		return
	}
	if len(chunk.Data) > 0 {
		if _, err := syncWrite(tr.f, chunk.Data); err != nil {
			id, rel, why := tr.id, tr.rel, err.Error()
			if tr.resume && tr.f.Truncate(tr.written) == nil {
				tr.breakOff("io: " + why)
			} else {
				s.logf("remote: sync of %s from %q failed at %d of %d B (io): %s; the next one starts again from 0", rel, c.name(), tr.written, tr.size, why)
				tr.abort()
			}
			c.sync = nil
			c.syncMu.Unlock()
			s.queue(c, syncAckMsg{Type: "sync_ack", ID: id, Status: "error", Path: rel, Code: "io", Reason: why})
			return
		}
		_, _ = tr.hash.Write(chunk.Data)
		tr.written += int64(len(chunk.Data))
	}
	if !chunk.Last {
		c.syncMu.Unlock()
		return
	}
	c.syncMu.Unlock()
	s.queue(c, s.finishSync(c, tr))
}

// finishSync checks the whole file and puts it in place. It holds syncOpen
// throughout: a second connection of the phone that offers the same file opens
// the same partial file, and must find it either unfinished or gone.
func (s *Server) finishSync(c *conn, tr *syncTransfer) syncAckMsg {
	s.syncOpen.Lock()
	defer s.syncOpen.Unlock()
	fail := func(code, reason string) syncAckMsg {
		s.logf("remote: sync of %s from %q failed at the end (%s): %s", tr.rel, c.name(), code, reason)
		return syncAckMsg{Type: "sync_ack", ID: tr.id, Status: "error", Path: tr.rel, Code: code, Reason: reason}
	}
	c.syncMu.Lock()
	if c.sync != tr {
		c.syncMu.Unlock()
		return fail("closed", "another connection goes on with this file")
	}
	// Detached before the commit, so close() cannot remove or keep it.
	c.sync = nil
	c.syncMu.Unlock()
	delete(s.syncOwner, partialPath(tr.dst, tr.wantSHA))

	if tr.written != tr.size {
		tr.abort()
		return fail("size", fmt.Sprintf("got %d bytes, want %d", tr.written, tr.size))
	}
	if hex.EncodeToString(tr.hash.Sum(nil)) != tr.wantSHA {
		tr.abort()
		return fail("checksum", "sha256 mismatch")
	}
	if why := stalePut(tr.dst, tr.size, tr.mtime); why != "" {
		tr.abort()
		return fail("stale", why)
	}
	if code, err := tr.commit(); err != nil {
		return fail(code, err.Error())
	}
	s.logf("remote: synced %s (%d B) from %q", tr.rel, tr.size, c.name())
	return syncAckMsg{Type: "sync_ack", ID: tr.id, Status: "ok", Path: tr.rel}
}
