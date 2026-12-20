package asr

import (
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/caoer/mega-asr/internal/audio"
)

// fakeOpenAI answers each transcription with the next scripted status and
// body, and keeps each request's form fields and WAV size.
type fakeOpenAI struct {
	mu      sync.Mutex
	answers []struct {
		status int
		body   string
	}
	fields []map[string]string
	wavs   []int
}

func (f *fakeOpenAI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer sk-test" {
		http.Error(w, "unexpected", http.StatusTeapot)
		return
	}
	_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	mr := multipart.NewReader(r.Body, params["boundary"])
	fields := map[string]string{}
	for {
		p, err := mr.NextPart()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(p)
		if p.FormName() == "file" {
			f.wavs = append(f.wavs, len(b))
		} else {
			fields[p.FormName()] = string(b)
		}
	}
	f.fields = append(f.fields, fields)
	a := f.answers[0]
	f.answers = f.answers[1:]
	w.Header().Set("x-request-id", "req_1")
	w.WriteHeader(a.status)
	io.WriteString(w, a.body)
}

func (f *fakeOpenAI) answer(status int, body string) *fakeOpenAI {
	f.answers = append(f.answers, struct {
		status int
		body   string
	}{status, body})
	return f
}

func openAIFor(url string) *OpenAI {
	return &OpenAI{BaseURL: url, Model: "gpt-transcribe", Language: "zh",
		Key: func() (string, error) { return "sk-test", nil }, Hotwords: func() []string { return []string{"孙子兵法", "Mega Voice"} }}
}

func TestOpenAIStreamSendsTheTakeAsWAVWithTheHotwords(t *testing.T) {
	fake := (&fakeOpenAI{}).answer(200, `{"text":" 道者，令民与上同意。 "}`)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	s := openAIFor(srv.URL).Open()
	s.Write(make([]int16, audio.Rate))
	s.Write(make([]int16, audio.Rate))
	text, err := s.Finish(context.Background())
	if err != nil || text != "道者，令民与上同意。" {
		t.Fatalf("Finish = %q, %v", text, err)
	}
	got := fake.fields[0]
	if got["model"] != "gpt-transcribe" || got["language"] != "zh" || got["prompt"] != "词表：孙子兵法、Mega Voice" {
		t.Fatalf("fields = %v", got)
	}
	if fake.wavs[0] != 44+2*2*audio.Rate {
		t.Fatalf("wav bytes = %d", fake.wavs[0])
	}
}

func TestOpenAILongTakeGoesAsPiecesJoinedInOrder(t *testing.T) {
	fake := (&fakeOpenAI{}).answer(200, `{"text":"前一段。"}`).answer(200, `{"text":"后一段。"}`)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	s := openAIFor(srv.URL).Open()
	s.Write(make([]int16, openAIPiece+audio.Rate))
	text, err := s.Finish(context.Background())
	if err != nil || text != "前一段。后一段。" || len(fake.wavs) != 2 {
		t.Fatalf("Finish = %q, %v, %d uploads", text, err, len(fake.wavs))
	}
}

func TestOpenAIRefusedKeyAndQuotaSayTheKeyIsRefused(t *testing.T) {
	for _, c := range []struct {
		status  int
		body    string
		refused bool
	}{
		{401, `{"error":{"message":"Incorrect API key provided: sk-test","code":"invalid_api_key"}}`, true},
		{429, `{"error":{"message":"quota","code":"insufficient_quota"}}`, true},
		{500, `{"error":{"message":"server"}}`, false},
	} {
		srv := httptest.NewServer((&fakeOpenAI{}).answer(c.status, c.body))
		s := openAIFor(srv.URL).Open()
		s.Write(make([]int16, audio.Rate))
		_, err := s.Finish(context.Background())
		srv.Close()
		var oe *OpenAIError
		if !errors.As(err, &oe) || oe.Status != c.status || oe.KeyRefused() != c.refused {
			t.Fatalf("%d: err = %v", c.status, err)
		}
		if strings.Contains(err.Error(), "sk-test") {
			t.Fatalf("%d: the error carries the key: %v", c.status, err)
		}
	}
}

func TestOpenAIAbortedStreamSendsNothing(t *testing.T) {
	fake := &fakeOpenAI{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	s := openAIFor(srv.URL).Open()
	s.Write(make([]int16, audio.Rate))
	s.Abort()
	if _, err := s.Finish(context.Background()); err == nil || len(fake.fields) != 0 {
		t.Fatalf("Finish after Abort = %v, %d requests", err, len(fake.fields))
	}
}
