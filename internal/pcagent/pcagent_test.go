package pcagent

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hardware661/xueer-speaker/internal/conductor"
	"github.com/hardware661/xueer-speaker/internal/pcmouth"
)

// The agent against the real hub: it comes online, plays what it is sent
// (fetching the clip itself) and reconnects after the server drops it.
func TestAgentPlaysLinesAndReconnects(t *testing.T) {
	hub := pcmouth.New("pc-key")
	mux := http.NewServeMux()
	mux.Handle("/pc/", hub.Handler())
	mux.HandleFunc("GET /a/x.mp3", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("mp3!")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var mu sync.Mutex
	var heard []string
	a := &Agent{Base: srv.URL, Key: "pc-key", Retry: 20 * time.Millisecond,
		Play: func(_ context.Context, clip []byte) error {
			mu.Lock()
			heard = append(heard, string(clip))
			mu.Unlock()
			return nil
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)

	wait(t, hub.Online)
	if err := hub.Play(ctx, srv.URL+"/a/x.mp3", time.Second); err != nil {
		t.Fatal(err)
	}
	srv.CloseClientConnections() // server restart / network blip
	time.Sleep(50 * time.Millisecond)
	wait(t, hub.Online)
	if err := hub.Play(ctx, srv.URL+"/a/x.mp3", time.Second); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(heard) != 2 || heard[0] != "mp3!" {
		t.Fatalf("heard %q", heard)
	}
}

func TestPlaybackErrorIsReported(t *testing.T) {
	hub := pcmouth.New("pc-key")
	mux := http.NewServeMux()
	mux.Handle("/pc/", hub.Handler())
	mux.HandleFunc("GET /a/x.mp3", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("mp3!")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var released atomic.Int32
	a := &Agent{Base: srv.URL, Key: "pc-key", Retry: 20 * time.Millisecond,
		SpeechIdle: func() { released.Add(1) },
		Play:       func(context.Context, []byte) error { return errors.New("no output device") }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	wait(t, hub.Online)
	if err := hub.Play(ctx, srv.URL+"/a/x.mp3", time.Second); err == nil {
		t.Fatal("want the PC's error")
	}
	// A clip that cannot be fetched is reported too.
	if err := hub.Play(ctx, srv.URL+"/a/missing.mp3", time.Second); err == nil {
		t.Fatal("want a fetch error")
	}
	if released.Load() != 2 {
		t.Fatalf("release on playback and fetch failure: got %d", released.Load())
	}
}

func TestWrongKeyKeepsRetrying(t *testing.T) {
	hub := pcmouth.New("pc-key")
	srv := httptest.NewServer(hub.Handler())
	defer srv.Close()
	a := &Agent{Base: srv.URL, Key: "nope", Retry: 10 * time.Millisecond, Play: func(context.Context, []byte) error { return nil }}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	a.Run(ctx)
	if hub.Online() {
		t.Fatal("wrong key came online")
	}
}

func wait(t *testing.T, ok func() bool) {
	t.Helper()
	for range 300 {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out")
}

// While the PC is on, the panel's volume is the PC's system volume (owner
// 11-15); the agent reports it and applies what it is sent.
func TestVolumeIsReportedAndSet(t *testing.T) {
	hub := pcmouth.New("pc-key")
	srv := httptest.NewServer(hub.Handler())
	defer srv.Close()
	var mu sync.Mutex
	vol := 53
	a := &Agent{Base: srv.URL, Key: "pc-key", Retry: 20 * time.Millisecond, Play: func(context.Context, []byte) error { return nil },
		GetVolume: func() (int, error) { mu.Lock(); defer mu.Unlock(); return vol, nil },
		SetVolume: func(v int) error { mu.Lock(); vol = v; mu.Unlock(); return nil }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	wait(t, func() bool { st, ok := hub.State(); return ok && st.Volume == 53 })
	if err := hub.SetVolume(ctx, 20); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if vol != 20 {
		t.Fatalf("vol %d", vol)
	}
}

// Pausing hangs up (the server then sends lines to the speaker); resuming
// comes back at once.
func TestPauseHangsUpAndResumeReconnects(t *testing.T) {
	hub := pcmouth.New("pc-key")
	srv := httptest.NewServer(hub.Handler())
	defer srv.Close()
	var mu sync.Mutex
	var states []bool
	a := &Agent{Base: srv.URL, Key: "pc-key", Retry: 20 * time.Millisecond, Play: func(context.Context, []byte) error { return nil },
		OnState: func(c bool) { mu.Lock(); states = append(states, c); mu.Unlock() }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	wait(t, hub.Online)
	a.SetPaused(true)
	wait(t, func() bool { return !hub.Online() })
	time.Sleep(50 * time.Millisecond)
	if hub.Online() {
		t.Fatal("came back while paused")
	}
	a.SetPaused(false)
	wait(t, hub.Online)
	mu.Lock()
	defer mu.Unlock()
	if len(states) < 3 || !states[0] || states[len(states)-1] != true {
		t.Fatalf("states %v", states)
	}
}

// 11-15 17:33: a server release dropped the stream while a line was being
// said, and the line was cut. It must finish.
func TestALineFinishesWhenTheStreamDrops(t *testing.T) {
	hub := pcmouth.New("pc-key")
	mux := http.NewServeMux()
	mux.Handle("/pc/", hub.Handler())
	mux.HandleFunc("GET /a/x.mp3", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("mp3!")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	started, finished := make(chan struct{}), make(chan error, 1)
	a := &Agent{Base: srv.URL, Key: "pc-key", Retry: 20 * time.Millisecond,
		Play: func(ctx context.Context, _ []byte) error {
			close(started)
			select {
			case <-time.After(200 * time.Millisecond):
				finished <- nil
			case <-ctx.Done():
				finished <- ctx.Err()
			}
			return nil
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	wait(t, hub.Online)
	go hub.Play(context.Background(), srv.URL+"/a/x.mp3", time.Second)
	<-started
	srv.CloseClientConnections() // the release
	if err := <-finished; err != nil {
		t.Fatalf("line cut: %v", err)
	}
}

func TestEarDictatingReadsXueerEarStatus(t *testing.T) {
	now := time.UnixMilli(1_795_000_000_000)
	for _, c := range []struct {
		file string
		want bool
	}{
		{`{"phase":"armed","dictating":true,"updated_ms":1794999995000}`, true},
		{`{"phase":"ready","dictating":false,"updated_ms":1794999999000}`, false},
		{`{"dictating":true,"updated_ms":1794999980000}`, false}, // 20 s old: xueer-ear quit or hung
		{`{"phase":"armed","updated_ms":1794999999000}`, false},  // an older xueer-ear
		{`{"dictating":true`, false},
		{``, false},
	} {
		if got := EarDictating([]byte(c.file), now); got != c.want {
			t.Errorf("%s: got %v", c.file, got)
		}
	}
}

// A round starting stops the line being said; the server hears the owner is
// dictating and gets the line back to say later. A line sent meanwhile is
// not started.
func TestDictationStopsTheLineAndIsReported(t *testing.T) {
	hub := pcmouth.New("pc-key")
	mux := http.NewServeMux()
	mux.Handle("/pc/", hub.Handler())
	mux.HandleFunc("GET /a/x.mp3", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("mp3!")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	var talking atomic.Bool
	started := make(chan struct{}, 4)
	a := &Agent{Base: srv.URL, Key: "pc-key", Retry: 20 * time.Millisecond, Watch: 10 * time.Millisecond,
		Dictating: talking.Load,
		Play: func(ctx context.Context, _ []byte) error {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.Run(ctx)
	wait(t, hub.Online)
	res := make(chan error, 1)
	go func() { res <- hub.Play(ctx, srv.URL+"/a/x.mp3", time.Minute) }()
	<-started
	talking.Store(true)
	select {
	case err := <-res:
		if !errors.Is(err, pcmouth.ErrInterrupted) {
			t.Fatalf("err %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the line kept playing")
	}
	wait(t, hub.Dictating)
	if err := hub.Play(ctx, srv.URL+"/a/x.mp3", time.Minute); !errors.Is(err, pcmouth.ErrInterrupted) {
		t.Fatalf("a line sent while dictating: %v", err)
	}
	select {
	case <-started:
		t.Fatal("started a line while dictating")
	default:
	}
	talking.Store(false)
	wait(t, func() bool { return !hub.Dictating() })
}

// A startup connection can remain pinned to a stale route even after the
// system proxy is ready. Model a rejection scoped to the first HTTP/2 socket.
func TestReconnectRetiresStaleHTTP2Connection(t *testing.T) {
	var first string
	var once sync.Once
	var renewed atomic.Bool
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Error("expected HTTP/2")
		}
		once.Do(func() { first = r.RemoteAddr })
		if r.RemoteAddr == first {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		renewed.Store(true)
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	a := Agent{Base: srv.URL, Client: srv.Client(), Retry: 10 * time.Millisecond, OnState: func(on bool) {
		if on {
			cancel()
		}
	}}
	a.Run(ctx)
	if !renewed.Load() {
		t.Fatal("retries stayed on the rejected connection")
	}
}

func TestDictationStopsPlaybackEvenWhileStateUploadStalls(t *testing.T) {
	hub := pcmouth.New("test")
	mux := http.NewServeMux()
	mux.Handle("/pc/", hub.Handler())
	blocked, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	mux.HandleFunc("/pc/state", func(w http.ResponseWriter, r *http.Request) { once.Do(func() { close(blocked) }); <-release })
	mux.HandleFunc("/a/clip", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("sample")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var talking atomic.Bool
	started, stopped := make(chan struct{}), make(chan struct{})
	a := Agent{Base: srv.URL, Key: "test", Watch: 10 * time.Millisecond, Dictating: talking.Load, Play: func(play context.Context, _ []byte) error {
		close(started)
		select {
		case <-play.Done():
			close(stopped)
			return play.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	go a.Run(ctx)
	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatal("no state upload")
	}
	go hub.Play(ctx, srv.URL+"/a/clip", time.Second)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("no playback")
	}
	talking.Store(true)
	select {
	case <-stopped:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("dictation blocked by state upload")
	}
}

func TestRetryAfterSilentStartupAndResume(t *testing.T) {
	var attempts atomic.Int32
	expired := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			<-r.Context().Done()
			close(expired)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var online atomic.Bool
	a := Agent{Base: srv.URL, Client: srv.Client(), Retry: time.Minute, ConnectTimeout: 50 * time.Millisecond, OnState: online.Store}
	go a.Run(ctx)
	select {
	case <-expired:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("silent connection not retired")
	}
	a.SetPaused(true)
	a.SetPaused(false)
	wait(t, online.Load)
}

type failedSpeech struct{}

func (failedSpeech) Speak(conductor.Speech) <-chan conductor.Outcome {
	result := make(chan conductor.Outcome, 1)
	result <- conductor.Outcome{Err: errors.New("unexpected fallback to speaker")}
	return result
}

func TestAgentDoesNotReleaseMusicBetweenQueuedLines(t *testing.T) {
	hub := pcmouth.New("pc-key")
	mux := http.NewServeMux()
	mux.Handle("/pc/", hub.Handler())
	mux.HandleFunc("GET /a/{name}", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(r.PathValue("name"))) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events := make(chan string, 10)
	firstDone := make(chan struct{})
	a := &Agent{Base: srv.URL, Key: "pc-key",
		Play: func(ctx context.Context, b []byte) error {
			events <- string(b)
			if string(b) == "first" {
				select {
				case <-firstDone:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		},
		SpeechIdle: func() { events <- "restore" },
	}
	go a.Run(ctx)
	wait(t, hub.Online)
	r := hub.Route(failedSpeech{})
	read := func(want string) {
		t.Helper()
		select {
		case got := <-events:
			if got != want {
				t.Fatalf("got %s; want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal("timeout waiting for " + want)
		}
	}
	r.Speak(conductor.Speech{URL: srv.URL + "/a/first"})
	read("first")
	r.Speak(conductor.Speech{URL: srv.URL + "/a/second"})
	close(firstDone)
	read("second")
	read("restore")
}
