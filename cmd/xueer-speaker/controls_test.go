package main

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hardware661/xueer-speaker/internal/announcer"
	"github.com/hardware661/xueer-speaker/internal/conductor"
	"github.com/hardware661/xueer-speaker/internal/control"
	"github.com/hardware661/xueer-speaker/internal/store"
	"github.com/hardware661/xueer-speaker/internal/voice"
	"github.com/hardware661/xueer-speaker/internal/xiaomi"
)

type nativeOnly struct{}

func (nativeOnly) Render(context.Context, string) (voice.Clip, error) {
	return voice.Clip{}, io.ErrUnexpectedEOF // Edge down: the line goes native
}

type spoken struct{ lines []string }

func (s *spoken) Speak(sp conductor.Speech) <-chan conductor.Outcome {
	s.lines = append(s.lines, sp.Text)
	ch := make(chan conductor.Outcome, 1)
	ch <- conductor.Outcome{Voice: conductor.VoiceNative}
	return ch
}

type nopPub struct{}

func (nopPub) Speech(string) string { return "" }

func newControls(t *testing.T, dir string) (*controls, *spoken) {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	acct, _ := xiaomi.NewAccount(xiaomi.Production, filepath.Join(dir, "none.json")) // no login: Xiao Ai's switch just logs
	sp := &spoken{}
	ann := announcer.New(nativeOnly{}, nopPub{}, sp, nil)
	ann.Quiet = &control.Quiet{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := &controls{dev: &device{acct: acct, store: st, log: log}, quiet: ann.Quiet, ann: ann, store: st, log: log, owner: "主人"}
	c.restore()
	return c, sp
}

func TestDNDKeepsLinesThenReportsOnce(t *testing.T) {
	c, sp := newControls(t, t.TempDir())
	ctx := context.Background()
	d, err := c.DND(ctx, true, "2h")
	if err != nil || !d.On || d.Until == "" {
		t.Fatalf("on = %+v %v", d, err)
	}
	for _, line := range []string{"主人，做完了。", "主人，又做完一个。"} {
		if _, err := c.ann.Say(ctx, announcer.Request{Text: line, Source: "claude"}); err != nil {
			t.Fatal(err)
		}
	}
	if len(sp.lines) != 0 {
		t.Fatalf("spoken while quiet: %v", sp.lines)
	}
	if !c.DNDState().On {
		t.Fatal("state not on")
	}
	d, err = c.DND(ctx, false, "")
	if err != nil || d.Held != 2 {
		t.Fatalf("off = %+v %v", d, err)
	}
	if len(sp.lines) != 1 || !strings.Contains(sp.lines[0], "攒了 2 句") {
		t.Fatalf("report = %v", sp.lines)
	}
	c.DND(ctx, false, "")
	if len(sp.lines) != 1 {
		t.Fatal("reported twice")
	}
}

func TestDNDSurvivesARestart(t *testing.T) {
	dir := t.TempDir()
	c, _ := newControls(t, dir)
	c.DND(context.Background(), true, "3h")
	for _, text := range []string{"test one", "test two"} {
		if _, err := c.ann.Say(context.Background(), announcer.Request{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	c.store.Close()
	c2, _ := newControls(t, dir)

	if !c2.DNDState().On {
		t.Fatal("do-not-disturb lost on restart")
	}
	if u := c2.quiet.Until(); u.Before(time.Now().Add(2 * time.Hour)) {
		t.Fatalf("until = %v", u)
	}
	for _, want := range []int{2, 0} {
		d, err := c2.DND(context.Background(), false, "")
		if err != nil || d.Held != want {
			t.Fatalf("restart held = %d, want %d, err=%v", d.Held, want, err)
		}
	}
}

func TestDoRefusesUnsafeSentences(t *testing.T) {
	c, _ := newControls(t, t.TempDir())
	if err := c.Do(context.Background(), "帮我下单", false); err == nil {
		t.Fatal("unsafe do accepted")
	}
}

func TestDNDExpiredBeforeReenableReportsPreviousSession(t *testing.T) {
	c, sp := newControls(t, t.TempDir())
	ctx := context.Background()
	if _, err := c.DND(ctx, true, "1h"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ann.Say(ctx, announcer.Request{Text: "test"}); err != nil {
		t.Fatal(err)
	}
	deadline := c.quiet.Until()
	c.quiet.Now = func() time.Time { return deadline }
	if _, err := c.DND(ctx, true, "2h"); err != nil {
		t.Fatal(err)
	}
	if len(sp.lines) != 1 || !strings.Contains(sp.lines[0], "攒了 1 句") {
		t.Fatalf("missing expiry report: %v", sp.lines)
	}
	if d, err := c.DND(ctx, false, ""); err != nil || d.Held != 0 {
		t.Fatalf("new session: %+v %v", d, err)
	}
}

func TestDNDLegacyAndConcurrentExpiryAfterRestart(t *testing.T) {
	dir := t.TempDir()
	c, _ := newControls(t, dir)
	ctx := context.Background()
	if err := c.store.SetSetting("dnd_until", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	c.restore()
	if !c.DNDState().On {
		t.Fatal("legacy deadline lost")
	}
	var wg sync.WaitGroup
	for _, text := range []string{"one", "two", "three", "four"} {
		wg.Go(func() {
			if _, err := c.ann.Say(ctx, announcer.Request{Text: text}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if _, err := c.DND(ctx, true, "2h"); err != nil {
		t.Fatal(err)
	}
	deadline := c.quiet.Until()
	c.store.Close()
	r, sp := newControls(t, dir)
	r.quiet.Now = func() time.Time { return deadline }
	if r.DNDState().On {
		t.Fatal("active at deadline")
	}
	wg.Go(func() { r.expire(ctx) })
	wg.Go(func() {
		if _, err := r.DND(ctx, false, ""); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	if len(sp.lines) != 1 || !strings.Contains(sp.lines[0], "攒了 4 句") {
		t.Fatalf("reports: %v", sp.lines)
	}
	r.store.Close()
	after, sp := newControls(t, dir)
	after.expire(ctx)
	if d, err := after.DND(ctx, false, ""); err != nil || d.Held != 0 || len(sp.lines) != 0 {
		t.Fatalf("replayed: %+v %v", d, err)
	}
}
