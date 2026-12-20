package asr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/caoer/mega-asr/internal/audio"
)

// OpenAI is OpenAI's transcription endpoint (POST BaseURL/v1/audio/transcriptions)
// as an engine: a take's samples are held while it records and sent as one
// 16 kHz mono WAV when it ends, so there is no live text, only the final.
// A take longer than one upload carries goes as consecutive ten-minute
// pieces, their texts joined. The iPhone's OpenAIRecognizer sends the same
// request, so both give the same text for the same audio.
type OpenAI struct {
	BaseURL  string                 // https://api.openai.com
	Model    string                 // gpt-transcribe
	Language string                 // zh
	Key      func() (string, error) // read at each take; never logged
	// Hotwords returns the terms for a take; they go as the prompt, the
	// spelling the model is to use. nil means none.
	Hotwords func() []string
	Client   *http.Client // nil: one that keeps its connection between takes
	// Timeout bounds each piece's upload and answer (0: two minutes).
	Timeout time.Duration
}

// openAIPiece is the samples one upload carries: ten minutes, 19.2 MB as
// WAV, under the endpoint's 25 MB.
const openAIPiece = audio.Rate * 600

// openAIPromptMax bounds the hotwords prompt, in characters.
const openAIPromptMax = 600

var openAIClient = func() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.IdleConnTimeout = 10 * time.Minute
	return &http.Client{Transport: t}
}()

// OpenAIError is a non-2xx answer. KeyRefused reports the key itself is
// refused (401, 403) or its account has no credit (429 insufficient_quota).
type OpenAIError struct {
	Status    int
	Code      string
	Message   string
	RequestID string
}

func (e *OpenAIError) Error() string {
	s := fmt.Sprintf("openai: HTTP %d", e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	if e.RequestID != "" {
		s += " (request " + e.RequestID + ")"
	}
	return s
}

func (e *OpenAIError) KeyRefused() bool {
	return e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden ||
		(e.Status == http.StatusTooManyRequests && e.Code == "insufficient_quota")
}

func (o *OpenAI) client() *http.Client {
	if o.Client != nil {
		return o.Client
	}
	return openAIClient
}

func (o *OpenAI) timeout() time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return 2 * time.Minute
}

// OpenAIPrompt is the hotwords as one line the model reads as the spelling to
// use, cut to openAIPromptMax characters; "" with none.
func OpenAIPrompt(terms []string) string {
	line := ""
	for _, t := range terms {
		if t = strings.TrimSpace(t); t == "" {
			continue
		}
		next := t
		if line != "" {
			next = line + "、" + t
		}
		if len([]rune(next)) > openAIPromptMax {
			break
		}
		line = next
	}
	if line == "" {
		return ""
	}
	return "词表：" + line
}

// Transcribe sends a WAV and returns its text; whole is ignored: the model
// takes the take as it is.
func (o *OpenAI) Transcribe(ctx context.Context, wav string, whole bool) (string, error) {
	s, err := audio.ReadWAV(wav)
	if err != nil {
		return "", err
	}
	return o.transcribe(ctx, s)
}

func (o *OpenAI) transcribe(ctx context.Context, samples []int16) (string, error) {
	key, err := o.Key()
	if err != nil {
		return "", fmt.Errorf("openai key: %w", err)
	}
	prompt := ""
	if o.Hotwords != nil {
		prompt = OpenAIPrompt(o.Hotwords())
	}
	var texts []string
	for start := 0; start < len(samples) || start == 0; start += openAIPiece {
		end := min(start+openAIPiece, len(samples))
		t, err := o.piece(ctx, key, prompt, samples[start:end])
		if err != nil {
			return "", err
		}
		if t != "" {
			texts = append(texts, t)
		}
		if end == len(samples) {
			break
		}
	}
	return strings.Join(texts, ""), nil
}

// piece uploads one piece and returns its text. Under a tenth of a second
// is no speech to send.
func (o *OpenAI) piece(ctx context.Context, key, prompt string, samples []int16) (string, error) {
	if len(samples) < audio.Rate/10 {
		return "", nil
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	w.WriteField("model", o.Model)
	if o.Language != "" {
		w.WriteField("language", o.Language)
	}
	w.WriteField("response_format", "json")
	if prompt != "" {
		w.WriteField("prompt", prompt)
	}
	fw, err := w.CreateFormFile("file", "take.wav")
	if err != nil {
		return "", err
	}
	if err := audio.WriteWAV(fw, samples); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(o.BaseURL, "/")+"/v1/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := o.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("openai: %w", redact(err, key))
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", fmt.Errorf("openai: %w", err)
	}
	id := resp.Header.Get("x-request-id")
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Message string `json:"message"`
				Code    string `json:"code"`
			} `json:"error"`
		}
		json.Unmarshal(b, &e)
		msg := strings.ReplaceAll(e.Error.Message, key, "[key]")
		return "", &OpenAIError{Status: resp.StatusCode, Code: e.Error.Code, Message: fmt.Sprintf("%.300s", msg), RequestID: id}
	}
	var out struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.Text == nil {
		return "", fmt.Errorf("openai: the answer has no text (request %s)", id)
	}
	return strings.TrimSpace(*out.Text), nil
}

// redact keeps the key out of a transport error's text.
func redact(err error, key string) error {
	if key == "" || !strings.Contains(err.Error(), key) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), key, "[key]"))
}

// Open starts a take: its samples are held until Finish sends them.
func (o *OpenAI) Open() Stream { return &openAIStream{o: o} }

type openAIStream struct {
	o       *OpenAI
	mu      sync.Mutex
	samples []int16
	aborted bool
}

func (s *openAIStream) Write(samples []int16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.aborted {
		s.samples = append(s.samples, samples...)
	}
}

func (s *openAIStream) Finish(ctx context.Context) (string, error) {
	s.mu.Lock()
	samples, aborted := s.samples, s.aborted
	s.samples = nil
	s.mu.Unlock()
	if aborted {
		return "", errors.New("openai: aborted")
	}
	return s.o.transcribe(ctx, samples)
}

func (s *openAIStream) Abort() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.aborted, s.samples = true, nil
}
