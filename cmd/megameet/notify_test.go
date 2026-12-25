package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The drain's post is signed: the notify command sees CCC_TELEGRAM_SENDER
// and the line as its last argument.
func TestNotifierSignsThePost(t *testing.T) {
	t.Setenv("CCC_TELEGRAM_SENDER", "")
	out := filepath.Join(t.TempDir(), "sent")
	notify := notifier([]string{"sh", "-c", `printf '%s|%s' "$CCC_TELEGRAM_SENDER" "$1" > "$0"`, out}, "megameet-drain（h）")
	notify("line")
	b, err := os.ReadFile(out)
	if err != nil || string(b) != "megameet-drain（h）|line" {
		t.Fatalf("sent %q, %v", b, err)
	}
}
