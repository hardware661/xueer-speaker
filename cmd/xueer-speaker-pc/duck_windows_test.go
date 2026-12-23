//go:build windows

package main

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ebitengine/oto/v3"
	"github.com/moutend/go-wca/pkg/wca"
)

// Never block the installed speaker or dictation process during tests.
func init() { duckMutex = fmt.Sprintf(`Local\Xueer.AudioDuck.TestPC.%d`, os.Getpid()) }

func TestDuckFilter(t *testing.T) {
	own := uint32(os.Getpid())
	for _, s := range []audioSession{
		{pid: own, active: true, level: 1}, {pid: 0, active: true, level: 1},
		{pid: own + 1, level: 1}, {pid: own + 1, active: true, level: 0},
		{pid: own + 1, active: true, level: 1, system: true},
	} {
		if backgroundAudio(s) {
			t.Fatalf("must leave alone: %+v", s)
		}
	}
	if !backgroundAudio(audioSession{pid: own + 1, active: true, level: 0.8}) {
		t.Fatal("music not selected")
	}
}

// Only adjust our own silent test stream, never a real application.
func TestDuckingSilentSession(t *testing.T) {
	c, ready, err := oto.NewContext(&oto.NewContextOptions{SampleRate: outputRate, ChannelCount: 2, Format: oto.FormatSignedInt16LE})
	if err != nil {
		t.Skip("no audio output")
	}
	<-ready
	p := c.NewPlayer(bytes.NewReader(make([]byte, outputRate*4*12)))
	defer p.Close()
	p.Play()
	time.Sleep(200 * time.Millisecond)
	path := filepath.Join(t.TempDir(), "duck.json")
	own := func(s audioSession) bool { return s.pid == uint32(os.Getpid()) && s.active }
	access := func(level float32) float32 {
		t.Helper()
		got := float32(-1)
		err := audioSessions(func(s audioSession, v *wca.ISimpleAudioVolume) {
			if !own(s) {
				return
			}
			got = s.level
			if level >= 0 {
				if err := v.SetMasterVolume(level, nil); err != nil {
					t.Fatal(err)
				}
			}
		})
		if err != nil || got < 0 {
			t.Fatalf("test stream unavailable: %v", err)
		}
		return got
	}
	orig := access(0.75)
	defer access(orig)
	check := func(expected float32) {
		t.Helper()
		if got := access(-1); math.Abs(float64(got-expected)) > 0.002 {
			t.Fatalf("got %v want %v", got, expected)
		}
	}
	play := func(ctx context.Context) *ducking {
		return startDuck(ctx, path, own)
	}
	d := play(context.Background())
	check(.15)
	d.refresh()
	check(.15)
	d.close()
	check(.75)
	d = play(context.Background())
	access(.4)
	d.refresh()
	d.close()
	check(.4)
	d = play(context.Background())
	check(.08)
	d.unlock() // process died without restoring
	recoverDuck(path)
	check(.4)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d = play(ctx)
	d.close()
	check(.4)

	// Drive two clips through one worker. Even a manual change in the gap
	// must not be ducked again by the second clip.
	var talking atomic.Bool
	mix := newSpeechMix(path, own, talking.Load, 550*time.Millisecond)
	defer mix.shutdown()
	mix.begin(context.Background())
	check(.08)
	mix.gap()
	time.Sleep(210 * time.Millisecond)
	check(.08)
	access(.6)
	mix.begin(context.Background())
	check(.6)
	mix.gap()
	mix.idle()
	check(.6)
	mix.begin(context.Background())
	mix.gap()
	check(.12)
	talking.Store(true)
	time.Sleep(350 * time.Millisecond)
	check(.6)
	talking.Store(false)
	mix.begin(context.Background())
	mix.gap()
	time.Sleep(700 * time.Millisecond)
	check(.6) // lost end marker
	mix.begin(context.Background())
	mix.gap()
	mix.idle()
	check(.6)
}
