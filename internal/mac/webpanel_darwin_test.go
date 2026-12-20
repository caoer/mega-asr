//go:build darwin

package mac

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The side window's page reaches megavoice's listener the way its guard
// asks: the page opened by the panel itself (Sec-Fetch-Site none), then its
// script's request from the same origin, carrying the key of the address's
// fragment.
func TestWebPanelLoadsALoopbackPage(t *testing.T) {
	got := make(chan [2]string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/page":
			got <- [2]string{"page", r.Header.Get("Sec-Fetch-Site")}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, `<!doctype html><script>fetch("/api", {headers: {"X-Key": new URLSearchParams(location.hash.slice(1)).get("k")}})</script>`)
		case "/api":
			got <- [2]string{r.Header.Get("X-Key"), r.Header.Get("Sec-Fetch-Site")}
		}
	}))
	defer srv.Close()
	p := NewWebPanel("test")
	ok := false
	DoSync(func() { ok = p.load(srv.URL + "/page#k=abc") }) // loaded, never put on screen
	if !ok {
		t.Skip("this Mac gives no web view")
	}
	p.Yield() // not on screen, so it holds no keyboard: nothing to give back
	for _, want := range [][2]string{{"page", "none"}, {"abc", "same-origin"}} {
		select {
		case g := <-got:
			if g != want {
				t.Fatalf("the listener got %q, want %q", g, want)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("the panel's page never asked for %q", want)
		}
	}
}
