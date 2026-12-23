//go:build windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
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
// oto allows only one context per process. Upsample both Xiaoxiao (24 kHz)
// and Fish (32 kHz) to a common device rate without changing pitch.
type output struct {
	mu       sync.Mutex
	device   *oto.Context
	duckPath string
}

const outputRate = 48000

// leadIn: a Bluetooth link that was idle eats the first few hundred ms.
const leadIn = 300 * time.Millisecond

func (o *output) Play(ctx context.Context, clip []byte) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	d, err := mp3.NewDecoder(bytes.NewReader(clip))
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c := o.device
	if c == nil {
		var ready chan struct{}
		c, ready, err = oto.NewContext(&oto.NewContextOptions{SampleRate: outputRate, ChannelCount: 2, Format: oto.FormatSignedInt16LE})
		if err != nil {
			return fmt.Errorf("open output: %w", err)
		}
		<-ready
		o.device = c
	} else if err := c.Resume(); err != nil {
		return fmt.Errorf("resume output: %w", err)
	}
	defer c.Suspend()
	silence := make([]byte, outputRate*leadIn/time.Second*4)
	p := c.NewPlayer(io.MultiReader(bytes.NewReader(silence), devicePCM(d, d.SampleRate())))
	defer p.Close()
	// Start only once the clip and output are ready. The lead-in covers
	// the mixer setup. Pause/cancel uses the same restore path as success.
	p.Play()
	mix := startDuck(ctx, o.duckPath, backgroundAudio)
	defer mix.close()
	refresh := time.NewTicker(500 * time.Millisecond)
	defer refresh.Stop()
	for p.IsPlaying() {
		select {
		case <-ctx.Done():
			p.Pause()
			return ctx.Err()
		case <-refresh.C:
			mix.refresh()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if err := p.Err(); err != nil {
		return err
	}
	return c.Err()
}

// go-mp3 emits stereo signed 16-bit little-endian frames. All MP3 rates
// are <= 48 kHz. Keep one frame of lookahead, not a whole decoded clip.
func devicePCM(src io.Reader, rate int) io.Reader {
	if rate == outputRate {
		return src
	}
	return &upsampler{src: bufio.NewReader(src), rate: rate}
}

type upsampler struct {
	src         *bufio.Reader
	rate, phase int
	frame       [4]byte
	pending     []byte
}

func (u *upsampler) Read(dst []byte) (int, error) {
	n := 0
	for n < len(dst) {
		if len(u.pending) == 0 {
			pair, err := u.src.Peek(8)
			if len(pair) < 4 {
				if len(pair) != 0 && err == io.EOF {
					err = io.ErrUnexpectedEOF
				}
				return n, err
			}
			a, b := pair[:4], pair[:4]
			if len(pair) == 8 {
				b = pair[4:]
			}
			for _, i := range []int{0, 2} {
				left := int(int16(binary.LittleEndian.Uint16(a[i:])))
				right := int(int16(binary.LittleEndian.Uint16(b[i:])))
				sample := (left*(outputRate-u.phase) + right*u.phase) / outputRate
				binary.LittleEndian.PutUint16(u.frame[i:], uint16(sample))
			}
			// Carry the fractional source position across reads to avoid drift.
			u.phase += u.rate
			if u.phase >= outputRate {
				u.phase -= outputRate
				u.src.Discard(4)
			}
			u.pending = u.frame[:]
		}
		k := copy(dst[n:], u.pending)
		u.pending = u.pending[k:]
		n += k
	}
	return n, nil
}
