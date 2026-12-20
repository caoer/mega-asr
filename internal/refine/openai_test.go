package refine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// openAIServer answers chat completions with body, keeping the request.
func openAIServer(t *testing.T, status int, body string, got *map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer sk-test" {
			http.Error(w, "unexpected", http.StatusTeapot)
			return
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, got)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
}

func TestOpenAIFullTextRequestAndAnswer(t *testing.T) {
	var got map[string]any
	srv := openAIServer(t, 200, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"text\":\"明天上线。\"}"}}],`+
		`"usage":{"prompt_tokens":120,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":100}}}`, &got)
	defer srv.Close()
	reply, err := OpenAI{BaseURL: srv.URL, Key: "sk-test"}.Refine(context.Background(),
		Request{Model: "gpt-5.4-mini", Effort: "off", System: []string{"精简", "词表"}, Dictation: "嗯明天那个上线", Output: FullText})
	if err != nil || reply.Text != "明天上线。" {
		t.Fatalf("Refine = %+v, %v", reply, err)
	}
	if reply.Usage != (Usage{Input: 20, CacheRead: 100, Output: 9}) {
		t.Fatalf("usage = %+v", reply.Usage)
	}
	if got["model"] != "gpt-5.4-mini" || got["reasoning_effort"] != "none" {
		t.Fatalf("model/effort = %v/%v", got["model"], got["reasoning_effort"])
	}
	msgs := got["messages"].([]any)
	if sys := msgs[0].(map[string]any); sys["role"] != "system" || sys["content"] != "精简\n\n词表" {
		t.Fatalf("system = %v", sys)
	}
	if user := msgs[1].(map[string]any)["content"].(string); !strings.Contains(user, "<dictation>\n嗯明天那个上线\n</dictation>") {
		t.Fatalf("user = %q", user)
	}
	if f := got["response_format"].(map[string]any)["json_schema"].(map[string]any); f["name"] != "text" || f["strict"] != true {
		t.Fatalf("response_format = %v", f)
	}
}

func TestOpenAIEditsAnswerAndAModelThatDoesNotReason(t *testing.T) {
	var got map[string]any
	srv := openAIServer(t, 200, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"edits\":[{\"from\":\"海库\",\"why\":\"模型名\",\"to\":\"Haiku\"}]}"}}]}`, &got)
	defer srv.Close()
	reply, err := OpenAI{BaseURL: srv.URL, Key: "sk-test"}.Refine(context.Background(),
		Request{Model: "gpt-4.1-mini", Effort: "low", Dictation: "用海库"})
	if err != nil || len(reply.Edits) != 1 || reply.Edits[0].To != "Haiku" {
		t.Fatalf("Refine = %+v, %v", reply, err)
	}
	if _, ok := got["reasoning_effort"]; ok {
		t.Fatalf("gpt-4.1-mini sent a reasoning effort: %v", got["reasoning_effort"])
	}
}

func TestOpenAIFailuresKeepTheKeyOut(t *testing.T) {
	var got map[string]any
	srv := openAIServer(t, 401, `{"error":{"message":"Incorrect API key provided: sk-test"}}`, &got)
	defer srv.Close()
	_, err := OpenAI{BaseURL: srv.URL, Key: "sk-test"}.Refine(context.Background(), Request{Model: "gpt-5.4-mini", Dictation: "好"})
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 401 || strings.Contains(he.Body, "sk-test") {
		t.Fatalf("err = %v", err)
	}
	srv2 := openAIServer(t, 200, `{"choices":[{"finish_reason":"stop","message":{"content":null,"refusal":"no"}}]}`, &got)
	defer srv2.Close()
	if _, err := (OpenAI{BaseURL: srv2.URL, Key: "sk-test"}).Refine(context.Background(), Request{Model: "gpt-5.4-mini", Dictation: "好"}); !errors.Is(err, ErrRefusal) {
		t.Fatalf("refusal err = %v", err)
	}
}
