package voice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func fishTestServer(t *testing.T, status int, body []byte, seen *map[string]string, seenBody *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = map[string]string{
				"auth":   r.Header.Get("Authorization"),
				"model":  r.Header.Get("model"),
				"method": r.Method,
				"ct":     r.Header.Get("Content-Type"),
			}
		}
		if seenBody != nil {
			json.NewDecoder(r.Body).Decode(seenBody)
		}
		w.WriteHeader(status)
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The Fish engine talks to /v1/tts with the key, the model header and the
// voice id as reference_id, and writes an mp3 the speaker can fetch.
func TestFishSynthesizeSendsKeyModelAndReference(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("testdata", "xiaoxiao.mp3"))
	if err != nil {
		t.Fatal(err)
	}
	var hdr map[string]string
	var body map[string]any
	srv := fishTestServer(t, http.StatusOK, src, &hdr, &body)
	out := filepath.Join(t.TempDir(), "out.mp3")
	f := Fish{Key: "sk-test", URL: srv.URL + "/v1/tts"}
	if err := f.Synthesize(context.Background(), "主人，测试。", "faccba1a8ac54016bcfc02761285e67f", out); err != nil {
		t.Fatal(err)
	}
	if hdr["auth"] != "Bearer sk-test" || hdr["model"] != FishModelFree || hdr["method"] != "POST" || hdr["ct"] != "application/json" {
		t.Fatalf("headers = %+v", hdr)
	}
	if body["text"] != "主人，测试。" || body["reference_id"] != "faccba1a8ac54016bcfc02761285e67f" || body["format"] != "mp3" {
		t.Fatalf("body = %+v", body)
	}
	b, err := os.ReadFile(out)
	if err != nil || len(b) != len(src) {
		t.Fatalf("out = %d bytes, %v; want %d", len(b), err, len(src))
	}
}

func TestFishSynthesizeReportsApiError(t *testing.T) {
	srv := fishTestServer(t, http.StatusUnauthorized, []byte(`{"status":401,"message":"Invalid Token"}`), nil, nil)
	out := filepath.Join(t.TempDir(), "out.mp3")
	f := Fish{Key: "bad", URL: srv.URL + "/v1/tts"}
	err := f.Synthesize(context.Background(), "测试。", "faccba1a8ac54016bcfc02761285e67f", out)
	if err == nil || !contains(err.Error(), "401") || !contains(err.Error(), "Invalid Token") {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Fatal("failed synthesis left a file")
	}
}

func TestFishWithoutKeyFails(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.mp3")
	if err := (Fish{}).Synthesize(context.Background(), "测试。", "x", out); err == nil {
		t.Fatal("want error without key")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestCatalogRoutesEachVoiceToItsEngine(t *testing.T) {
	list := Options("")
	if len(list) != 6 || list[0].Name != "温柔" || list[0].Engine != EngineFish {
		t.Fatalf("options = %+v", list)
	}
	if list[len(list)-2].ID != "edge" || list[len(list)-1].ID != VoiceNative {
		t.Fatalf("tail = %+v", list[len(list)-2:])
	}
	// fish endpoint stubbed: any key would otherwise hit the real service
	src, _ := os.ReadFile(filepath.Join("testdata", "xiaoxiao.mp3"))
	var body map[string]any
	srv := fishTestServer(t, http.StatusOK, src, nil, &body)
	edge := &recEngine{}
	v := NewCatalog(t.TempDir(), Fish{Key: "k", URL: srv.URL + "/v1/tts"}, edge, list)
	v.SetVoice(list[1].ID) // 嘉岚
	if _, err := v.Render(context.Background(), "主人，测试。"); err != nil {
		t.Fatal(err)
	}
	if body["reference_id"] != FishJialan {
		t.Fatalf("嘉岚 sent reference_id %v", body["reference_id"])
	}
	if edge.calls != 0 {
		t.Fatalf("嘉岚 went to edge %d times", edge.calls)
	}
	v.SetVoice("edge")
	if _, err := v.Render(context.Background(), "主人，测试。"); err != nil {
		t.Fatal(err)
	}
	if edge.calls != 1 || edge.lastVoice != DefaultVoice {
		t.Fatalf("edge = %+v", edge)
	}
}

func TestRenderNamedCachesPerVoiceAndSetting(t *testing.T) {
	src, _ := os.ReadFile(filepath.Join("testdata", "xiaoxiao.mp3"))
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		calls = append(calls, b["text"].(string))
		w.Write(src)
	}))
	defer srv.Close()
	list := FishCatalog("")
	v := NewCatalog(t.TempDir(), Fish{Key: "k", URL: srv.URL}, &recEngine{}, list)
	ctx := context.Background()
	a, err := v.RenderNamed(ctx, "同一句。", list[0].ID)
	b, _ := v.RenderNamed(ctx, "同一句。", list[2].ID)
	c, _ := v.RenderNamed(ctx, "同一句。", list[0].ID)
	if err != nil || a.Path == b.Path || a.Path != c.Path || len(calls) != 2 {
		t.Fatalf("paths %s %s %s err=%v calls=%d", a.Path, b.Path, c.Path, err, len(calls))
	}
}

// recEngine records what an engine was asked for. The catalog passes the
// model (not the engine name) as the voice argument, so the test tells the
// two engines apart by which recorder was called.
type recEngine struct {
	calls               int
	lastText, lastVoice string
}

func (r *recEngine) Synthesize(_ context.Context, text, voice, out string) error {
	r.calls++
	r.lastText, r.lastVoice = text, voice
	src, err := os.ReadFile(filepath.Join("testdata", "xiaoxiao.mp3"))
	if err != nil {
		return err
	}
	return os.WriteFile(out, src, 0o600)
}
