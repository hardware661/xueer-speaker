//go:build windows

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hardware661/xueer-speaker/internal/conductor"
	"github.com/hardware661/xueer-speaker/internal/pcagent"
	"github.com/hardware661/xueer-speaker/internal/pcmouth"
)

type unexpectedFallback struct{}

func (unexpectedFallback) Speak(conductor.Speech) <-chan conductor.Outcome {
	ch := make(chan conductor.Outcome, 1)
	ch <- conductor.Outcome{Voice: conductor.VoiceNative}
	return ch
}

// Real Windows status reader + HTTP stream and queue, no microphone, device
// or account. A synthetic round interrupts once, then the same line resumes.
func TestEarRoundAcrossReconnect(t *testing.T) {
	root := t.TempDir()
	t.Setenv("LOCALAPPDATA", root)
	dir := filepath.Join(root, "XueerEar")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(on bool) {
		p := filepath.Join(dir, "status.json")
		data := fmt.Sprintf(`{"dictating":%t,"updated_ms":%d}`, on, time.Now().UnixMilli())
		if err := os.WriteFile(p+".tmp", []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(p+".tmp", p); err != nil {
			t.Fatal(err)
		}
	}
	write(false)
	h := pcmouth.New("fixture")
	mux := http.NewServeMux()
	mux.Handle("/pc/", h.Handler())
	mux.HandleFunc("/a/clip", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("sample")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var plays, connections atomic.Int32
	a := pcagent.Agent{Base: srv.URL, Key: "fixture", Client: srv.Client(), Retry: 50 * time.Millisecond, Dictating: earDictating,
		OnState: func(on bool) {
			if on {
				connections.Add(1)
			}
		},
		Play: func(p context.Context, _ []byte) error {
			if plays.Add(1) == 1 {
				select {
				case <-p.Done():
					return p.Err()
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}}
	go a.Run(ctx)
	wait := func(ok func() bool) {
		t.Helper()
		for !ok() {
			select {
			case <-ctx.Done():
				t.Fatal("timed out")
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	wait(h.Online)
	out := h.Route(unexpectedFallback{}).Speak(conductor.Speech{URL: srv.URL + "/a/clip", Duration: time.Second})
	wait(func() bool { return plays.Load() == 1 })
	write(true)
	wait(h.Dictating)
	time.Sleep(250 * time.Millisecond)
	srv.CloseClientConnections()
	wait(func() bool { return connections.Load() >= 2 })
	time.Sleep(300 * time.Millisecond)
	if plays.Load() != 1 || !h.Dictating() {
		t.Fatal("spoke during dictation")
	}
	write(false)
	select {
	case o := <-out:
		if o.Voice != pcmouth.VoicePC || plays.Load() != 2 {
			t.Fatal(o, plays.Load())
		}
	case <-ctx.Done():
		t.Fatal("never resumed")
	}
}
