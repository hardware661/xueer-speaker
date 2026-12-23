// Package pcmouth is the PC as a mouth. A small resident program on the PC
// keeps one listen stream open; while it is open every line plays on the PC, and the speaker is only
// used when it is not. The PC fetches the clip from /a/ itself and answers
// with done.
//
// The PC also says when the owner is dictating (xueer-ear, the voice input
// on the same PC): a line said then would be typed into what the owner is
// saying, so every line waits — the PC's and the speaker's — until the
// round ends, and a line already playing stops and is said again after.
package pcmouth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/hardware661/xueer-speaker/internal/conductor"
)

var (
	ErrOffline = errors.New("pcmouth: PC not connected")
	ErrTimeout = errors.New("pcmouth: PC did not finish the line in time")
	// ErrInterrupted: the owner started dictating, so the PC stopped (or did
	// not start) the line; it is said again when the round ends.
	ErrInterrupted = errors.New("pcmouth: the owner started dictating")
)

// Interrupted is what the PC answers for a line it stopped because the owner
// started dictating.
const Interrupted = "owner dictating"

// Job is one thing for the PC to do: say a line (Kind "say", URL) or set
// the system volume (Kind "volume", Volume 0–100).
type Job struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	URL    string `json:"url,omitempty"`
	Volume int    `json:"volume,omitempty"`
}

// State is what the PC last reported about itself.
type State struct {
	Volume int `json:"volume"` // Windows master volume, 0–100
}

type conn struct {
	jobs chan Job
	gone chan struct{}
	once sync.Once
}

func (c *conn) close() { c.once.Do(func() { close(c.gone) }) }

// Hub is safe for concurrent use.
type Hub struct {
	Grace   time.Duration // on top of the clip length before giving up (10 s)
	Ping    time.Duration // keep-alive on the listen stream (15 s)
	MaxHold time.Duration // longest a line waits for the owner to finish dictating (2 h)

	key  string
	play sync.Mutex // one line at a time, like the speaker

	mu         sync.Mutex
	cur        *conn
	state      *State
	dictating  bool      // the PC says the owner is dictating
	quietUntil time.Time // last positive signal during a short reconnect or delayed state POST
	waiting    map[string]chan string
}

// New returns a Hub accepting the PC with key.
func New(key string) *Hub {
	return &Hub{Grace: 10 * time.Second, Ping: 15 * time.Second, MaxHold: 2 * time.Hour, key: key, waiting: map[string]chan string{}}
}

// Online reports whether the PC is connected.
func (h *Hub) Online() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cur != nil
}

// Dictating reports whether the owner is dictating on the PC right now.
// Keep a short grace period for a known active round across reconnects.
func (h *Hub) Dictating() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dictating || time.Now().Before(h.quietUntil)
}

// holdPoll is how often a waiting line looks whether the round has ended.
const holdPoll = 100 * time.Millisecond

// hold waits while the owner is dictating, at most MaxHold, and reports
// whether it waited.
func (h *Hub) hold() bool {
	waited := false
	for deadline := time.Now().Add(h.MaxHold); h.Dictating() && time.Now().Before(deadline); {
		waited = true
		time.Sleep(holdPoll)
	}
	return waited
}

// State is the PC's last report; false while it is not connected or has
// not reported yet.
func (h *Hub) State() (State, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cur == nil || h.state == nil {
		return State{}, false
	}
	return *h.state, true
}

// SetVolume sets the PC's system volume. It does not wait behind a line
// being said.
func (h *Hub) SetVolume(ctx context.Context, v int) error {
	err := h.run(ctx, Job{Kind: "volume", Volume: v}, 5*time.Second)
	if err == nil {
		h.mu.Lock()
		h.state = &State{Volume: v}
		h.mu.Unlock()
	}
	return err
}

// Play sends url to the PC and waits until it has played it (length is the
// clip duration). A PC that does not answer is dropped so the next line goes
// to the speaker straight away.
func (h *Hub) Play(ctx context.Context, url string, length time.Duration) error {
	h.play.Lock()
	defer h.play.Unlock()
	return h.run(ctx, Job{Kind: "say", URL: url}, length+h.Grace)
}

// run sends j and waits for the PC's answer for at most limit.
func (h *Hub) run(ctx context.Context, j Job, limit time.Duration) error {
	h.mu.Lock()
	c := h.cur
	if c == nil {
		h.mu.Unlock()
		return ErrOffline
	}
	j.ID = newID()
	done := make(chan string, 1)
	h.waiting[j.ID] = done
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.waiting, j.ID)
		h.mu.Unlock()
	}()
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case c.jobs <- j:
	case <-c.gone:
		return ErrOffline
	case <-t.C:
		h.drop(c)
		return ErrTimeout
	}
	// The PC has the job. It finishes a line even if the stream drops (a
	// release, a network blip) and reports on its next connection, so wait
	// for done rather than giving the line to the speaker too (heard twice).
	select {
	case e := <-done:
		switch e {
		case "":
			return nil
		case Interrupted:
			// A local stop can win the race against the periodic state report.
			// Don't use up all retries and fall through to the physical speaker.
			h.mu.Lock()
			if !h.dictating && time.Until(h.quietUntil) < time.Second {
				h.quietUntil = time.Now().Add(time.Second)
			}
			h.mu.Unlock()
			return ErrInterrupted
		}
		return fmt.Errorf("pcmouth: %s", e)
	case <-t.C:
		h.drop(c)
		return ErrTimeout
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *Hub) drop(c *conn) {
	h.mu.Lock()
	if h.cur == c {
		if h.dictating {
			h.quietUntil = time.Now().Add(5 * time.Second)
		}
		h.cur, h.state, h.dictating = nil, nil, false
	}
	h.mu.Unlock()
	c.close()
}

// Handler serves GET /pc/listen, POST /pc/done and POST /pc/state
// (bearer = the PC key).
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /pc/listen", h.auth(h.listen))
	mux.HandleFunc("POST /pc/done", h.auth(h.done))
	mux.HandleFunc("POST /pc/state", h.auth(h.report))
	return mux
}

// report takes {"volume": 0–100, "dictating": bool}; either may be left out
// (an older PC sends only the volume, and a PC that cannot read it only
// dictating).
func (h *Hub) report(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Volume    *int  `json:"volume"`
		Dictating *bool `json:"dictating"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in)
	if err != nil || in.Volume == nil && in.Dictating == nil || in.Volume != nil && (*in.Volume < 0 || *in.Volume > 100) {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	if h.cur != nil {
		if in.Volume != nil {
			h.state = &State{Volume: *in.Volume}
		}
		if in.Dictating != nil {
			h.dictating = *in.Dictating
			h.quietUntil = time.Time{}
		}
	}
	h.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (h *Hub) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if h.key == "" || subtle.ConstantTimeCompare([]byte(got), []byte(h.key)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (h *Hub) listen(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	c := &conn{jobs: make(chan Job), gone: make(chan struct{})}
	h.mu.Lock()
	old := h.cur
	h.cur = c // the newest PC connection wins
	if h.dictating {
		h.quietUntil = time.Now().Add(5 * time.Second)
	}
	h.dictating = r.Header.Get("X-PC-Dictating") == "1"
	if r.Header.Get("X-PC-Dictating") == "0" {
		h.quietUntil = time.Time{}
	}
	h.mu.Unlock()
	if old != nil {
		old.close()
	}
	defer h.drop(c)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	fmt.Fprint(w, ": hello\n\n")
	fl.Flush()
	ping := time.NewTicker(h.Ping)
	defer ping.Stop()
	for {
		select {
		case j := <-c.jobs:
			if j.Kind == "speech-idle" {
				// Comments need no acknowledgement and older engines skip them.
				if _, err := fmt.Fprint(w, ": speech-idle\n\n"); err != nil {
					return
				}
				fl.Flush()
				continue
			}
			b, _ := json.Marshal(j)
			if _, err := fmt.Fprintf(w, "event: say\ndata: %s\n\n", b); err != nil {
				return
			}
			fl.Flush()
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			fl.Flush()
		case <-c.gone:
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (h *Hub) done(w http.ResponseWriter, r *http.Request) {
	var d struct {
		ID  string `json:"id"`
		Err string `json:"err"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&d); err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	ch := h.waiting[d.ID]
	h.mu.Unlock()
	if ch != nil {
		select {
		case ch <- d.Err:
		default:
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// VoicePC marks a line the owner's PC played.
const VoicePC conductor.Voice = "pc"

// Speaker plays speech on the speaker (conductor.Conductor).
type Speaker interface {
	Speak(conductor.Speech) <-chan conductor.Outcome
}

// Route returns a Speaker that plays every rendered line on the PC while it
// is connected and hands the rest to speaker: lines in Xiao Ai's own voice
// (there is no clip to send) and lines the PC failed to play. Lines are
// said one after another in the order they came; while the owner is
// dictating, every line waits until the round ends.
func (h *Hub) Route(speaker Speaker) Speaker {
	r := &router{h: h, sp: speaker, q: make(chan routed, 256)}
	go r.run()
	return r
}

type routed struct {
	sp  conductor.Speech
	out chan conductor.Outcome
}

type router struct {
	h  *Hub
	sp Speaker
	q  chan routed
}

func (r *router) Speak(sp conductor.Speech) <-chan conductor.Outcome {
	out := make(chan conductor.Outcome, 1)
	r.q <- routed{sp: sp, out: out}
	return out
}

// Send the boundary on the same stream as the jobs, so it cannot arrive
// after the next batch has started. A lost signal is covered by the local
// mix timeout, never block the speech queue indefinitely on it.
func (h *Hub) speechIdle() {
	h.mu.Lock()
	c := h.cur
	h.mu.Unlock()
	if c != nil {
		select {
		case c.jobs <- Job{Kind: "speech-idle"}:
		case <-c.gone:
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (r *router) run() {
	req, ok := <-r.q
	for ok {
		out := r.say(req.sp)
		req.out <- out

		// Only a ready PC clip belongs to the same batch. A native
		// announcement must not hold the Windows mixer until it finishes.
		select {
		case req, ok = <-r.q:
			if ok && req.sp.URL != "" {
				continue
			}
		default:
			ok = false
		}
		if out.Voice == VoicePC {
			r.h.speechIdle()
		}
		if !ok {
			req, ok = <-r.q
		}
	}
}

// maxRetakes bounds how often one line is stopped by dictation and said again.
const maxRetakes = 5

func (r *router) say(sp conductor.Speech) conductor.Outcome {
	for take := 0; ; take++ {
		// A line that waited may have outlived its /a/ link.
		if r.h.hold() && sp.Relink != nil {
			sp.URL = sp.Relink()
		}
		if sp.URL == "" || !r.h.Online() {
			return <-r.sp.Speak(sp)
		}
		err := r.h.Play(context.Background(), sp.URL, sp.Duration)
		switch {
		case err == nil:
			return conductor.Outcome{Voice: VoicePC}
		case errors.Is(err, ErrInterrupted):
			if take >= maxRetakes {
				return conductor.Outcome{Err: err}
			}
			continue // said again once the round ends
		}
		if r.h.Dictating() && take < maxRetakes {
			continue
		}
		return <-r.sp.Speak(sp)
	}
}
