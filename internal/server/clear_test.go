package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hardware661/xueer-speaker/internal/announcer"
	"github.com/hardware661/xueer-speaker/internal/audio"
	"github.com/hardware661/xueer-speaker/internal/store"
	"github.com/hardware661/xueer-speaker/internal/voice"
)

func TestClearHistory(t *testing.T) {
	s, _, _ := newServer(t)
	dir := t.TempDir()
	clip := filepath.Join(dir, strings.Repeat("a", 32)+".mp3")
	other := filepath.Join(dir, "other.mp3")
	for _, p := range []string{clip, clip + ".part", other} {
		if err := os.WriteFile(p, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	host := audio.New(func() string { return "" }, nil)
	link := host.Speech(clip)
	s.say = announcer.New(voice.New(dir, nil), host, nil, nil)
	pub := s.Public()
	for _, err := range []error{s.store.AddSay(store.Say{ID: "test", Text: "fixture"}), s.store.AddHeard(store.Heard{Query: "fixture"}), s.store.SetSetting("voice", "edge")} {
		if err != nil {
			t.Fatal(err)
		}
	}
	const path = "/api/history"
	hdr := map[string]string{"Content-Type": "application/json", "Sec-Fetch-Site": "same-origin"}
	const body = `{"confirm":true}`
	clear := func(body string, want int) {
		t.Helper()
		if got := do(pub, "DELETE", path, body, hdr).Code; got != want {
			t.Fatalf("clear = %d, want %d", got, want)
		}
	}
	clear(body, 401)
	hdr["X-Owner-User"] = "owner"
	hdr["Sec-Fetch-Site"] = "cross-site"
	clear(body, 403)
	hdr["Sec-Fetch-Site"] = "same-origin"
	clear("{}", 400)
	if strings.Count(do(pub, "GET", path, "", hdr).Body.String(), "fixture") != 2 {
		t.Fatal("premature deletion")
	}
	clear(body, 204)
	clear(body, 204)
	if err := s.store.FinishSay("test", "pc", ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(do(pub, "GET", path, "", hdr).Body.String(), "fixture") || s.Voice() != "edge" {
		t.Fatal("wrong scope")
	}
	for _, p := range []string{clip, clip + ".part"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal("clip remains")
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clip, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if do(host, "GET", link, "", nil).Code != 404 {
		t.Fatal("old URL revived")
	}
}
