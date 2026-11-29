package tts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	geminiEndpoint     = "https://generativelanguage.googleapis.com/v1beta/interactions"
	geminiDefaultModel = "gemini-3.8-flash-lite-tts"
	geminiDefaultVoice = "Kore"
	geminiMaxAttempts  = 4

	// One request may produce at most 16,384 output tokens, and audio costs
	// 25 tokens per second, so a request yields at most about 11 minutes of
	// audio (655 seconds). In a test with a number-heavy 4,833-character
	// script (12,843 bytes), the first request of 8,012 bytes (3,072
	// characters) came back as 545 seconds of audio, 83% of that limit, and
	// the whole script took two requests and 14 minutes. 8,100 bytes keeps a
	// 5,000-character script to two requests.
	geminiMaxChunkBytes = 8100
)

// GeminiProvider calls Gemini TTS through the Gemini API Interactions
// endpoint. The script is split into chunks because each request has an
// output token limit.
type GeminiProvider struct {
	APIKey string
	Model  string
	Voice  string // prebuilt voice name, e.g. Kore
	Style  string // speaking style, e.g. a calm news narration; empty sends none

	Endpoint   string
	HTTPClient *http.Client
	Backoff    time.Duration // wait before the first retry; doubles each retry
}

// NewGeminiProvider builds a GeminiProvider from cfg.
func NewGeminiProvider(cfg Config) (*GeminiProvider, error) {
	if cfg.GeminiAPIKey == "" {
		return nil, errors.New("GEMINI_API_KEY is required for TTS_PROVIDER=gemini")
	}
	p := &GeminiProvider{
		APIKey:   cfg.GeminiAPIKey,
		Model:    cfg.GeminiModel,
		Voice:    cfg.GeminiVoice,
		Style:    cfg.GeminiStyle,
		Endpoint: geminiEndpoint,
		// No client timeout; the Cloud Run task timeout bounds the request
		// through ctx.
		HTTPClient: &http.Client{},
		Backoff:    5 * time.Second,
	}
	if p.Model == "" {
		p.Model = geminiDefaultModel
	}
	if p.Voice == "" {
		p.Voice = geminiDefaultVoice
	}
	return p, nil
}

// Generate implements TTSProvider.
func (p *GeminiProvider) Generate(ctx context.Context, text string, outputPath string) error {
	return generateChunked(ctx, splitText(text, geminiMaxChunkBytes), ".wav", outputPath, p.synthesize)
}

type geminiRequest struct {
	Model            string                 `json:"model"`
	Input            []geminiInput          `json:"input"`
	ResponseFormat   geminiResponseFormat   `json:"response_format"`
	GenerationConfig geminiGenerationConfig `json:"generation_config"`
	Store            bool                   `json:"store"`
}

type geminiInput struct {
	Type    string          `json:"type"`
	Content []geminiContent `json:"content"`
}

type geminiContent struct {
	Type        string             `json:"type"`
	Text        string             `json:"text,omitempty"`
	Data        string             `json:"data,omitempty"`
	Annotations []geminiAnnotation `json:"annotations,omitempty"`
}

// geminiAnnotation carries the speaking style. Gemini 3.8 TTS reads the text
// verbatim, so an instruction written into the text would be read aloud.
type geminiAnnotation struct {
	Type  string `json:"type"`
	Style string `json:"style"`
}

type geminiResponseFormat struct {
	Type     string `json:"type"`
	MimeType string `json:"mime_type"`
}

type geminiGenerationConfig struct {
	SpeechConfig []geminiSpeechConfig `json:"speech_config"`
}

type geminiSpeechConfig struct {
	Voice string `json:"voice"`
}

type geminiResponse struct {
	Status string `json:"status"`
	Steps  []struct {
		Type    string          `json:"type"`
		Content []geminiContent `json:"content"`
	} `json:"steps"`
}

// synthesize returns the WAV audio for one chunk.
func (p *GeminiProvider) synthesize(ctx context.Context, text string) ([]byte, error) {
	content := geminiContent{Type: "text", Text: text}
	if p.Style != "" {
		// Every chunk gets the same style so the delivery does not change
		// where the parts are joined.
		content.Annotations = []geminiAnnotation{{Type: "speech_metadata", Style: p.Style}}
	}
	body, err := json.Marshal(geminiRequest{
		Model: p.Model,
		Input: []geminiInput{{
			Type:    "user_input",
			Content: []geminiContent{content},
		}},
		// WAV is the default for unary requests; ask for it explicitly so
		// every part can be joined by ffmpeg.
		ResponseFormat:   geminiResponseFormat{Type: "audio", MimeType: "audio/wav"},
		GenerationConfig: geminiGenerationConfig{SpeechConfig: []geminiSpeechConfig{{Voice: p.Voice}}},
		// The audio is only needed once, so do not keep it on Google's side.
		Store: false,
	})
	if err != nil {
		return nil, err
	}

	wait := p.Backoff
	for attempt := 1; ; attempt++ {
		audio, err := p.post(ctx, body)
		var retryable retryableError
		if err == nil || !errors.As(err, &retryable) || attempt == geminiMaxAttempts {
			return audio, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
	}
}

func (p *GeminiProvider) post(ctx context.Context, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("x-goog-api-key", p.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, retryableError{fmt.Errorf("gemini tts request: %w", err)}
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, retryableError{fmt.Errorf("gemini tts response: %w", err)}
	}

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("gemini tts: HTTP %d: %s", resp.StatusCode, truncate(string(data), 500))
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return nil, retryableError{err}
		}
		return nil, err
	}

	var parsed geminiResponse
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("gemini tts: decode response: %w", err)
	}
	// "incomplete" means the output token limit cut the audio short; a
	// truncated part must not be joined silently.
	if parsed.Status != "completed" {
		return nil, fmt.Errorf("gemini tts: interaction status %q", parsed.Status)
	}

	var encoded string
	for _, step := range parsed.Steps {
		if step.Type != "model_output" {
			continue
		}
		for _, c := range step.Content {
			if c.Type == "audio" && c.Data != "" {
				encoded = c.Data
			}
		}
	}
	if encoded == "" {
		return nil, retryableError{errors.New("gemini tts: no audio in response")}
	}
	audio, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("gemini tts: decode audio: %w", err)
	}
	if !bytes.HasPrefix(audio, []byte("RIFF")) {
		return nil, errors.New("gemini tts: audio is not WAV")
	}
	return audio, nil
}
