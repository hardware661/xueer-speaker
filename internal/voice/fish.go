package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Fish is the Fish Audio cloud voice (ADR 0002): POST /v1/tts with the
// voice model id as reference_id and the model tier in the model header.
// Free tier: model s3-pro-free, the same model as s3-pro under fair use,
// with no latency or uptime promise. It answers with a 32 kHz mono mp3 that
// MP3Duration reads.
type Fish struct {
	Key   string       // API key; "" means Fish is not wired (calls fail)
	Model string       // model header; "" = FishModelFree
	URL   string       // "" = FishURL
	HTTP  *http.Client // nil = a client with FishTimeout
}

const (
	// FishURL is the Fish Audio TTS endpoint.
	FishURL = "https://api.fish.audio/v1/tts"
	// FishModelFree is the free tier.
	FishModelFree = "s3-pro-free"
	// FishTimeout bounds one synthesis: 2 s typical, 5 s at 80 chars, and
	// the free tier has no latency promise.
	FishTimeout = 20 * time.Second
)

// maxFishBytes caps one clip download; 80 Chinese characters at 128 kbit/s
// stay well under it.
const maxFishBytes = 4 << 20

// Synthesize implements Engine: voice is a Fish voice id (reference_id).
func (f Fish) Synthesize(ctx context.Context, text, voice, out string) error {
	if f.Key == "" {
		return errors.New("fish: no API key")
	}
	model := f.Model
	if model == "" {
		model = FishModelFree
	}
	url := f.URL
	if url == "" {
		url = FishURL
	}
	client := f.HTTP
	if client == nil {
		client = &http.Client{Timeout: FishTimeout}
	}
	ctx, cancel := context.WithTimeout(ctx, FishTimeout)
	defer cancel()
	body, _ := json.Marshal(map[string]any{
		"text":         text,
		"reference_id": voice,
		"format":       "mp3",
		"mp3_bitrate":  128,
		"sample_rate":  32000,
		"latency":      "normal",
		"normalize":    true,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+f.Key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("model", model)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("fish: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("fish: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxFishBytes+1))
	if err != nil {
		return fmt.Errorf("fish: %w", err)
	}
	if len(b) == 0 || len(b) > maxFishBytes {
		return fmt.Errorf("fish: unexpected reply (%d bytes)", len(b))
	}
	return os.WriteFile(out, b, 0o600)
}
