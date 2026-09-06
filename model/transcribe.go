package model

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

// Transcriber turns a short audio clip into text. Implemented by the
// OpenAI-compatible /audio/transcriptions transport below, which is what
// OpenAI, Groq, and a local whisper server all expose.
type Transcriber struct {
	http    *http.Client
	url     string
	apiKey  string
	model   string
	maxByte int64
}

// TranscriberConfig configures the transport.
type TranscriberConfig struct {
	// URL is the full endpoint, e.g. https://api.groq.com/openai/v1/audio/transcriptions.
	URL string
	// APIKey is sent as a bearer token. Profile assembly resolves it from the
	// configured environment variable.
	APIKey string
	// Model is the provider's transcription model, e.g. whisper-large-v3.
	Model   string
	Timeout time.Duration
}

// NewTranscriber builds the transport.
func NewTranscriber(cfg TranscriberConfig) (*Transcriber, error) {
	if !strings.HasPrefix(cfg.URL, "https://") && !strings.HasPrefix(cfg.URL, "http://") {
		return nil, fmt.Errorf("transcribe: invalid url %q", cfg.URL)
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, fmt.Errorf("transcribe: model is required")
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	return &Transcriber{
		http:    &http.Client{Timeout: timeout},
		url:     cfg.URL,
		apiKey:  cfg.APIKey,
		model:   cfg.Model,
		maxByte: 25 << 20,
	}, nil
}

// Transcribe posts the audio as multipart form data and returns the text.
func (t *Transcriber) Transcribe(ctx context.Context, audio []byte, filename string) (string, error) {
	if len(audio) == 0 {
		return "", fmt.Errorf("transcribe: empty audio")
	}
	if int64(len(audio)) > t.maxByte {
		return "", fmt.Errorf("transcribe: clip is %d bytes, over the %d limit", len(audio), t.maxByte)
	}
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("file", filename)
	if err != nil {
		return "", err
	}
	if _, err := part.Write(audio); err != nil {
		return "", err
	}
	_ = w.WriteField("model", t.model)
	_ = w.WriteField("response_format", "json")
	if err := w.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	if t.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.apiKey)
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("transcribe: %w", err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("transcribe: http %d: %s", resp.StatusCode, truncate(string(payload), 200))
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(payload, &out); err != nil {
		return "", fmt.Errorf("transcribe: invalid json: %w", err)
	}
	return strings.TrimSpace(out.Text), nil
}
