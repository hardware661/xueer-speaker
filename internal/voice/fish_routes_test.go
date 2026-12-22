package voice_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hardware661/xueer-speaker/internal/announcer"
	"github.com/hardware661/xueer-speaker/internal/conductor"
	"github.com/hardware661/xueer-speaker/internal/voice"
)

// Exercise the actual named-voice fallback policy with local substitutes
// for both synthesis services, the clip publisher and the speaker.
type routeProbe struct {
	clip        []byte
	edgeFailure bool
	edgeCalls   int
	speech      conductor.Speech
}

func (p *routeProbe) Synthesize(_ context.Context, _ string, model, out string) error {
	p.edgeCalls++
	if p.edgeFailure || model != voice.DefaultVoice {
		return errors.New("edge unavailable")
	}
	return os.WriteFile(out, p.clip, 0600)
}
func (*routeProbe) Speech(string) string { return "mock://clip" }
func (p *routeProbe) Speak(s conductor.Speech) <-chan conductor.Outcome {
	p.speech = s
	done := make(chan conductor.Outcome, 1)
	done <- conductor.Outcome{}
	return done
}

func TestFishFreeRoutes(t *testing.T) {
	clip, err := os.ReadFile("testdata/xiaoxiao.mp3")
	if err != nil {
		t.Fatal(err)
	}
	list := voice.Options("")
	for _, v := range []struct{ name, ref string }{
		{"温柔", "faccba1a8ac54016bcfc02761285e67f"},
		{"嘉岚", "fbe02f8306fc4d3d915e9871722a39d5"},
		{"茉莉", "6ce7ea8ada884bf3889fa7c7fb206691"},
		{"学姐", "7f92f8afb8ec43bf81429cc1c9199cb1"},
	} {
		id := "fish-" + v.ref
		opt, ok := voice.Lookup(list, id)
		if !ok || opt.Name != v.name || opt.Engine != voice.EngineFish {
			t.Fatalf("%s: option %+v", v.name, opt)
		}
		for _, tc := range []struct {
			route       string
			status      int
			edgeFailure bool
			calls       int
			choice      string
		}{
			{"fish", 200, false, 0, id},
			{"edge", 429, false, 1, "edge"},
			{"native", 503, true, 1, ""},
		} {
			t.Run(v.name+"/"+tc.route, func(t *testing.T) {
				var requests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					var body struct {
						Ref string `json:"reference_id"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Ref != v.ref || r.Header.Get("model") != "s3-pro-free" {
						t.Errorf("wrong Fish request: ref=%q model=%q err=%v", body.Ref, r.Header.Get("model"), err)
					}
					w.WriteHeader(tc.status)
					if tc.status == 200 {
						w.Write(clip)
					}
				}))
				defer srv.Close()
				p := &routeProbe{clip: clip, edgeFailure: tc.edgeFailure}
				renderer := voice.NewCatalog(t.TempDir(), voice.Fish{Key: "fake", URL: srv.URL}, p, list)
				a := announcer.New(renderer, p, p, time.Now)
				_, err := a.Say(t.Context(), announcer.Request{Text: "测试。", Voice: id, Source: "test"})
				if err != nil {
					t.Fatal(err)
				}
				if requests.Load() != 1 {
					t.Fatalf("Fish requests=%d, want 1", requests.Load())
				}
				s := p.speech
				if p.edgeCalls != tc.calls || s.Text != "测试。" || s.Choice != tc.choice || (s.URL != "") != (tc.choice != "") {
					t.Fatalf("edge calls=%d choice=%q URL=%q", p.edgeCalls, s.Choice, s.URL)
				}
			})
		}
	}
}
