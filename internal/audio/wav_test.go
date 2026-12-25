package audio

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestWAVHeader(t *testing.T) {
	var b bytes.Buffer
	if err := WriteWAV(&b, []int16{1, -1, 300}); err != nil {
		t.Fatal(err)
	}
	h := b.Bytes()
	if len(h) != 44+6 || string(h[0:4]) != "RIFF" || string(h[8:16]) != "WAVEfmt " || string(h[36:40]) != "data" {
		t.Fatalf("bad header % x", h[:44])
	}
	le := binary.LittleEndian
	if le.Uint32(h[4:]) != 36+6 || le.Uint32(h[24:]) != 16000 || le.Uint16(h[22:]) != 1 ||
		le.Uint16(h[34:]) != 16 || le.Uint32(h[40:]) != 6 {
		t.Fatalf("bad fields % x", h[:44])
	}
	if int16(le.Uint16(h[46:])) != -1 {
		t.Fatalf("bad data % x", h[44:])
	}
}

func TestReadWAV(t *testing.T) {
	dir := t.TempDir()
	want := []int16{1, -2, 300, -400}

	valid := filepath.Join(dir, "valid.wav")
	if err := SaveWAV(valid, want); err != nil {
		t.Fatal(err)
	}
	got, err := ReadWAV(valid)
	if err != nil {
		t.Fatalf("valid: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("valid len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("valid[%d] = %d, want %d", i, got[i], want[i])
		}
	}

	raw, err := os.ReadFile(valid)
	if err != nil {
		t.Fatal(err)
	}

	// Trailing bytes past header data size are trimmed to the header count.
	trailing := filepath.Join(dir, "trailing.wav")
	if err := os.WriteFile(trailing, append(append([]byte(nil), raw...), 0xaa, 0xbb, 0xcc, 0xdd), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadWAV(trailing); err != nil || len(got) != len(want) {
		t.Fatalf("trailing: len=%d err=%v, want %d nil", len(got), err, len(want))
	}

	// Unpatched header (data size 0 with audio bytes present) fails.
	unpatched := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(unpatched[40:], 0)
	unpatchedPath := filepath.Join(dir, "unpatched.wav")
	if err := os.WriteFile(unpatchedPath, unpatched, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadWAV(unpatchedPath); err == nil {
		t.Fatal("unpatched header: expected error, got nil")
	}

	// Truncated file (header data size > payload bytes) fails.
	truncPath := filepath.Join(dir, "trunc.wav")
	if err := os.WriteFile(truncPath, raw[:len(raw)-2], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadWAV(truncPath); err == nil {
		t.Fatal("truncated WAV: expected error, got nil")
	}

	// Odd header data size fails.
	odd := append([]byte(nil), raw...)
	binary.LittleEndian.PutUint32(odd[40:], uint32(len(want)*2-1))
	oddPath := filepath.Join(dir, "odd.wav")
	if err := os.WriteFile(oddPath, odd, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadWAV(oddPath); err == nil {
		t.Fatal("odd data size: expected error, got nil")
	}
}
