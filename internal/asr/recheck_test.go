package asr

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRechecking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rechecks.tsv")
	list := "# trigger<TAB>terms\npassword\tpasskey\nPaas key\tpasskey, Passkey\nno tab here\nempty\t \n"
	if err := os.WriteFile(path, []byte(list), 0o644); err != nil {
		t.Fatal(err)
	}
	rs := ReadRechecks(path, filepath.Join(t.TempDir(), "missing.tsv"))
	if len(rs) != 2 || rs[0].Trigger != "password" || !slices.Equal(rs[1].Terms, []string{"passkey", "Passkey"}) {
		t.Fatalf("ReadRechecks = %+v", rs)
	}

	base := []string{"Agent", "EasyTier"}
	var calls [][]string
	fail := false
	tr := TranscribeFunc(func(ctx context.Context, wav string, whole bool) (string, error) {
		hw := withExtra(ctx, base)
		calls = append(calls, hw)
		if len(calls) == 2 && fail {
			return "", errors.New("boom")
		}
		if slices.Contains(hw, "passkey") {
			return "the passkey", nil
		}
		return map[string]string{"a.wav": "这个 Agent", "b.wav": "the PASSWORD"}[wav], nil
	})
	r := Rechecking{Transcriber: tr, Rechecks: func() []Recheck { return rs }}
	for _, c := range []struct {
		wav, want string
		fail      bool
		decodes   int
	}{
		{"a.wav", "这个 Agent", false, 1},    // no trigger: the first decode, once
		{"b.wav", "the passkey", false, 2}, // trigger in any case: decoded again with passkey added
		{"b.wav", "the PASSWORD", true, 2}, // a failed second decode keeps the first
	} {
		calls, fail = nil, c.fail
		got, err := r.Transcribe(context.Background(), c.wav, false)
		if err != nil || got != c.want || len(calls) != c.decodes {
			t.Errorf("%s: %q, %v after %d decodes; want %q after %d", c.wav, got, err, len(calls), c.want, c.decodes)
		}
		if !slices.Equal(calls[0], base) {
			t.Errorf("%s: first decode's hot words %q", c.wav, calls[0])
		}
		if c.decodes == 2 && strings.Join(calls[1], ",") != "Agent,EasyTier,passkey" {
			t.Errorf("%s: second decode's hot words %q", c.wav, calls[1])
		}
	}

	full := make([]string, MaxHotwords)
	for i := range full {
		full[i] = strings.Repeat("x", i+1)
	}
	hw := withExtra(context.WithValue(context.Background(), extraKey{}, []string{"passkey"}), full)
	if len(hw) != MaxHotwords || hw[MaxHotwords-1] != "passkey" || hw[MaxHotwords-2] != full[MaxHotwords-2] {
		t.Errorf("full list: %d terms, last %q", len(hw), hw[len(hw)-2:])
	}
}

// A recheck's decode is taken where the trigger stood and nowhere else:
// what the hot word moved in the rest of the clip keeps its first decode.
func TestRecheckIsTakenAtItsTrigger(t *testing.T) {
	for _, c := range []struct{ first, again, want string }{
		// the word put right; a word dropped, a numeral and a comma moved elsewhere
		{"我们的social发布跟挖挖机一样，先订30台。", "我们的发布跟娃娃机一样先订三十台。", "我们的social发布跟娃娃机一样，先订30台。"},
		// the trigger in another case, and a change that only overlaps it
		{"open the Mac Boys app now", "open the Mega Voice app, now", "open the Mega Voice app now"},
		// the second decode kept the heard form: the first decode stands whole
		{"他说挖挖机坏了，明天修", "他说挖挖机坏了明天修。", "他说挖挖机坏了，明天修"},
		// every instance of the trigger
		{"挖挖机和挖挖机", "娃娃机和娃娃机", "娃娃机和娃娃机"},
	} {
		if got := adopt(c.first, c.again, []string{"挖挖机", "mac boys"}); got != c.want {
			t.Errorf("adopt(%q, %q) = %q, want %q", c.first, c.again, got, c.want)
		}
	}
}
