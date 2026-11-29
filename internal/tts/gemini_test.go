package tts

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// silentWAV returns a WAV file like the one Gemini TTS returns: 24 kHz, mono,
// 16-bit PCM.
func silentWAV(samples int) []byte {
	const rate, channels, bits = 24000, 1, 16
	dataLen := samples * channels * bits / 8
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+dataLen))
	b.WriteString("WAVEfmt ")
	binary.Write(&b, binary.LittleEndian, uint32(16))
	binary.Write(&b, binary.LittleEndian, uint16(1)) // PCM
	binary.Write(&b, binary.LittleEndian, uint16(channels))
	binary.Write(&b, binary.LittleEndian, uint32(rate))
	binary.Write(&b, binary.LittleEndian, uint32(rate*channels*bits/8))
	binary.Write(&b, binary.LittleEndian, uint16(channels*bits/8))
	binary.Write(&b, binary.LittleEndian, uint16(bits))
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(dataLen))
	b.Write(make([]byte, dataLen))
	return b.Bytes()
}

func geminiAudioResponse(status string, audio []byte) string {
	resp := map[string]any{
		"status": status,
		"steps": []any{map[string]any{
			"type":    "model_output",
			"content": []any{map[string]any{"type": "audio", "data": base64.StdEncoding.EncodeToString(audio)}},
		}},
	}
	b, _ := json.Marshal(resp)
	return string(b)
}

func TestGeminiProviderSendsChunksAndJoinsWAV(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}

	text := strings.Repeat("ニュースの文です。", 400) // 3,600 characters, more than one chunk
	wantChunks := splitText(text, geminiMaxChunkBytes)
	if len(wantChunks) < 2 {
		t.Fatalf("test text should need several chunks, got %d", len(wantChunks))
	}

	var mu sync.Mutex
	var gotTexts []string
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The first call is rate limited to exercise the retry path.
		if calls.Add(1) == 1 {
			http.Error(w, `{"error":{"code":429}}`, http.StatusTooManyRequests)
			return
		}
		if got := r.Header.Get("x-goog-api-key"); got != "key" {
			t.Errorf("x-goog-api-key = %q", got)
		}
		var body struct {
			Model          string `json:"model"`
			Store          *bool  `json:"store"`
			ResponseFormat struct {
				Type     string `json:"type"`
				MimeType string `json:"mime_type"`
			} `json:"response_format"`
			GenerationConfig struct {
				SpeechConfig []struct {
					Voice string `json:"voice"`
				} `json:"speech_config"`
			} `json:"generation_config"`
			Input []struct {
				Type    string `json:"type"`
				Content []struct {
					Type        string            `json:"type"`
					Text        string            `json:"text"`
					Annotations []json.RawMessage `json:"annotations"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if len(body.Input) == 1 && len(body.Input[0].Content) == 1 && len(body.Input[0].Content[0].Annotations) != 0 {
			t.Errorf("annotations sent without a style: %s", body.Input[0].Content[0].Annotations)
		}
		if body.Model != "gemini-3.8-flash-lite-tts" {
			t.Errorf("model = %q", body.Model)
		}
		if body.Store == nil || *body.Store {
			t.Errorf("store should be false")
		}
		if body.ResponseFormat.Type != "audio" || body.ResponseFormat.MimeType != "audio/wav" {
			t.Errorf("response_format = %+v", body.ResponseFormat)
		}
		if len(body.GenerationConfig.SpeechConfig) != 1 || body.GenerationConfig.SpeechConfig[0].Voice != "Kore" {
			t.Errorf("speech_config = %+v", body.GenerationConfig.SpeechConfig)
		}
		if len(body.Input) != 1 || body.Input[0].Type != "user_input" || len(body.Input[0].Content) != 1 || body.Input[0].Content[0].Type != "text" {
			t.Errorf("input = %+v", body.Input)
		} else {
			mu.Lock()
			gotTexts = append(gotTexts, body.Input[0].Content[0].Text)
			mu.Unlock()
		}
		fmt.Fprint(w, geminiAudioResponse("completed", silentWAV(24000))) // 1 second
	}))
	defer server.Close()

	p, err := NewGeminiProvider(Config{GeminiAPIKey: "key"})
	if err != nil {
		t.Fatal(err)
	}
	p.Endpoint = server.URL
	p.Backoff = 0

	out := filepath.Join(t.TempDir(), "audio.mp3")
	if err := p.Generate(context.Background(), text, out); err != nil {
		t.Fatal(err)
	}
	if strings.Join(gotTexts, "|") != strings.Join(wantChunks, "|") {
		t.Errorf("sent %d chunks, want %d in order", len(gotTexts), len(wantChunks))
	}
	if got := int(calls.Load()); got != len(wantChunks)+1 {
		t.Errorf("API calls = %d, want %d (one retry + one per chunk)", got, len(wantChunks)+1)
	}

	probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=format_name,duration",
		"-of", "default=noprint_wrappers=1:nokey=1", out).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	fields := strings.Fields(string(probe))
	if len(fields) != 2 || fields[0] != "mp3" {
		t.Fatalf("ffprobe = %q, want an mp3", probe)
	}
	if d, _ := strconv.ParseFloat(fields[1], 64); d < float64(len(wantChunks))-0.2 || d > float64(len(wantChunks))+0.2 {
		t.Errorf("duration = %.2fs, want about %ds", d, len(wantChunks))
	}
}

func TestGeminiProviderRejectsBadResponses(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantErr   string
		wantCalls int32
	}{
		{"client error is not retried", http.StatusBadRequest, `{"error":{"message":"bad"}}`, "HTTP 400", 1},
		{"truncated audio", http.StatusOK, geminiAudioResponse("incomplete", silentWAV(10)), `"incomplete"`, 1},
		{"not wav", http.StatusOK, geminiAudioResponse("completed", []byte("raw pcm")), "not WAV", 1},
		{"no audio is retried", http.StatusOK, `{"status":"completed","steps":[]}`, "no audio", geminiMaxAttempts},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()

			p, _ := NewGeminiProvider(Config{GeminiAPIKey: "key"})
			p.Endpoint = server.URL
			p.Backoff = 0
			_, err := p.synthesize(context.Background(), "テスト。")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Errorf("API calls = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestGeminiProviderSendsStyle(t *testing.T) {
	const style = "落ち着いたニュースのナレーション"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Content []struct {
					Text        string `json:"text"`
					Annotations []struct {
						Type  string `json:"type"`
						Style string `json:"style"`
					} `json:"annotations"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if len(body.Input) != 1 || len(body.Input[0].Content) != 1 {
			t.Fatalf("input = %+v", body.Input)
		}
		c := body.Input[0].Content[0]
		if c.Text != "テスト。" {
			t.Errorf("text = %q; the style must not be added to the text", c.Text)
		}
		if len(c.Annotations) != 1 || c.Annotations[0].Type != "speech_metadata" || c.Annotations[0].Style != style {
			t.Errorf("annotations = %+v", c.Annotations)
		}
		fmt.Fprint(w, geminiAudioResponse("completed", silentWAV(240)))
	}))
	defer server.Close()

	p, _ := NewGeminiProvider(Config{GeminiAPIKey: "key", GeminiStyle: style})
	p.Endpoint = server.URL
	if _, err := p.synthesize(context.Background(), "テスト。"); err != nil {
		t.Fatal(err)
	}
}

func TestNewProviderGeminiNeedsKey(t *testing.T) {
	if p, err := NewProvider(Config{Provider: "gemini"}); err == nil || p != nil {
		t.Fatalf("expected nil provider and error without API key, got %v, %v", p, err)
	}
	p, err := NewProvider(Config{Provider: "gemini", GeminiAPIKey: "key", GeminiModel: "gemini-3.8-flash-tts", GeminiVoice: "Charon", GeminiStyle: "calm"})
	if err != nil {
		t.Fatal(err)
	}
	g := p.(*GeminiProvider)
	if g.Model != "gemini-3.8-flash-tts" || g.Voice != "Charon" || g.Style != "calm" {
		t.Errorf("model, voice, style = %q, %q, %q", g.Model, g.Voice, g.Style)
	}
}
