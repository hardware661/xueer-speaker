//go:build windows

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/ebitengine/oto/v3"
	"github.com/hajimehoshi/go-mp3"
)

// output plays mp3 clips on the default Windows output device. The device
// is opened on the first clip and suspended between clips, so an idle PC is
// not holding the Bluetooth link open with silence.
//
// Clips do not all share one sample rate: Xiaoxiao is 24 kHz, Fish Audio
// voices are 32 kHz. One oto context plays one rate, so a clip of another
// rate gets its own context, kept per rate (the window's output device
// accepts both resamples in WASAPI shared mode).
type output struct {
	mu   sync.Mutex
	ctxs map[int]*oto.Context
}

// leadIn: a Bluetooth link that was idle eats the first few hundred ms.
const leadIn = 300 * time.Millisecond

func (o *output) Play(ctx context.Context, clip []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	d, err := mp3.NewDecoder(bytes.NewReader(clip))
	if err != nil {
		return err
	}
	rate := d.SampleRate()
	if o.ctxs == nil {
		o.ctxs = map[int]*oto.Context{}
	}
	c := o.ctxs[rate]
	if c == nil {
		var ready chan struct{}
		c, ready, err = oto.NewContext(&oto.NewContextOptions{SampleRate: rate, ChannelCount: 2, Format: oto.FormatSignedInt16LE})
		if err != nil {
			return fmt.Errorf("open output: %w", err)
		}
		<-ready
		o.ctxs[rate] = c
	} else if err := c.Resume(); err != nil {
		return fmt.Errorf("resume output: %w", err)
	}
	defer c.Suspend()
	silence := make([]byte, int(leadIn.Seconds()*float64(rate))*4)
	p := c.NewPlayer(io.MultiReader(bytes.NewReader(silence), d))
	defer p.Close()
	p.Play()
	for p.IsPlaying() {
		select {
		case <-ctx.Done():
			p.Pause()
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return c.Err()
}
