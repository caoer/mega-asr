package refine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// OpenAI is a Provider over OpenAI's chat completions, at OpenAI or behind a
// gateway that speaks them: POST BaseURL/v1/chat/completions. The answer is
// held to the same schema as the Messages API's (an edit list, or the text).
type OpenAI struct {
	BaseURL string       // https://api.openai.com
	Key     string       // sent as a bearer token
	Client  *http.Client // nil: one that keeps its connection between takes
}

type chatPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type chatRequest struct {
	Model           string        `json:"model"`
	Messages        []chatMessage `json:"messages"`
	MaxTokens       int           `json:"max_completion_tokens"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
	ResponseFormat  struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name   string          `json:"name"`
			Strict bool            `json:"strict"`
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
}

// reasoningEffort is the effort a model takes for the step's: off is none,
// and a model that does not reason takes no effort at all.
func reasoningEffort(model, effort string) string {
	if !strings.HasPrefix(model, "gpt-5") && !strings.HasPrefix(model, "o") {
		return ""
	}
	if effort == "off" {
		return "none"
	}
	return effort
}

func (o OpenAI) body(req Request) ([]byte, error) {
	var content any = req.UserContent()
	if im := req.Image; im != nil {
		content = []chatPart{
			{Type: "image_url", ImageURL: &imageURL{URL: "data:" + im.MediaType + ";base64," + base64.StdEncoding.EncodeToString(im.Data)}},
			{Type: "text", Text: req.UserContent()},
		}
	}
	m := chatRequest{Model: req.Model, MaxTokens: maxTokens, ReasoningEffort: reasoningEffort(req.Model, req.Effort)}
	// the system blocks in order, as one message: the ones every take sends
	// alike come first, so the provider's prompt cache keeps them
	if len(req.System) > 0 {
		m.Messages = append(m.Messages, chatMessage{Role: "system", Content: strings.Join(req.System, "\n\n")})
	}
	m.Messages = append(m.Messages, chatMessage{Role: "user", Content: content})
	m.ResponseFormat.Type = "json_schema"
	m.ResponseFormat.JSONSchema.Strict = true
	m.ResponseFormat.JSONSchema.Name, m.ResponseFormat.JSONSchema.Schema = "edits", json.RawMessage(editsSchema)
	if req.Output == FullText {
		m.ResponseFormat.JSONSchema.Name, m.ResponseFormat.JSONSchema.Schema = "text", json.RawMessage(textSchema)
	}
	return json.Marshal(m)
}

func (o OpenAI) client() *http.Client {
	if o.Client != nil {
		return o.Client
	}
	return kept
}

// Warm opens the connection the next call will use, without a call to a
// model.
func (o OpenAI) Warm(ctx context.Context) error {
	hr, err := http.NewRequestWithContext(ctx, http.MethodHead, o.BaseURL, nil)
	if err != nil {
		return err
	}
	resp, err := o.client().Do(hr)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (o OpenAI) Refine(ctx context.Context, req Request) (Reply, error) {
	body, err := o.body(req)
	if err != nil {
		return Reply{}, err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.BaseURL, "/")+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Reply{}, err
	}
	hr.Header.Set("Authorization", "Bearer "+o.Key)
	hr.Header.Set("content-type", "application/json")
	resp, err := o.client().Do(hr)
	if err != nil {
		return Reply{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return Reply{}, err
	}
	if resp.StatusCode != http.StatusOK {
		body := string(b)
		if o.Key != "" {
			body = strings.ReplaceAll(body, o.Key, "[key]")
		}
		return Reply{}, &HTTPError{Status: resp.StatusCode, Body: fmt.Sprintf("%.300s", body)}
	}
	var out struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content *string `json:"content"`
				Refusal *string `json:"refusal"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Prompt     int `json:"prompt_tokens"`
			Completion int `json:"completion_tokens"`
			Details    struct {
				Cached int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return Reply{}, fmt.Errorf("%w: %v", ErrUnparseable, err)
	}
	u := out.Usage
	reply := Reply{Usage: Usage{Input: u.Prompt - u.Details.Cached, CacheRead: u.Details.Cached, Output: u.Completion}}
	if len(out.Choices) == 0 {
		return reply, fmt.Errorf("%w: no choices", ErrUnparseable)
	}
	c := out.Choices[0]
	if r := c.Message.Refusal; r != nil && *r != "" {
		return reply, fmt.Errorf("%w (%.120s)", ErrRefusal, *r)
	}
	if c.FinishReason != "stop" || c.Message.Content == nil {
		return reply, fmt.Errorf("%w: finish_reason %q", ErrUnparseable, c.FinishReason)
	}
	var answer struct {
		Edits *[]Edit `json:"edits"`
		Text  *string `json:"text"`
	}
	text := *c.Message.Content
	err = json.Unmarshal([]byte(text), &answer)
	switch {
	case err == nil && req.Output == FullText && answer.Text != nil:
		reply.Text = *answer.Text
	case err == nil && req.Output != FullText && answer.Edits != nil:
		reply.Edits = *answer.Edits
	default:
		return reply, fmt.Errorf("%w: %.200q", ErrUnparseable, text)
	}
	return reply, nil
}
