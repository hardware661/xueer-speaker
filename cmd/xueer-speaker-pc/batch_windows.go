//go:build windows

package main

import (
	"context"
	"time"
)

// A batch spans several Play calls (different goroutines). The same worker
// must acquire and release Windows' thread-owned mutex for the whole batch.
type speechMix struct {
	requests chan mixRequest
	stopped  chan struct{}
}
type mixRequest struct {
	action mixAction
	ctx    context.Context
	done   chan struct{}
}
type mixAction int

const (
	beginClip mixAction = iota
	betweenClips
	endBatch
	shutdownMix
)

func newSpeechMix(path string, wanted func(audioSession) bool, dictating func() bool, limit time.Duration) *speechMix {
	m := &speechMix{requests: make(chan mixRequest), stopped: make(chan struct{})}
	go m.run(path, wanted, dictating, limit)
	return m
}

func (m *speechMix) begin(ctx context.Context) { m.send(beginClip, ctx) }
func (m *speechMix) gap()                      { m.send(betweenClips, nil) }
func (m *speechMix) idle()                     { m.send(endBatch, nil) }
func (m *speechMix) shutdown()                 { m.send(shutdownMix, nil) }

func (m *speechMix) send(action mixAction, ctx context.Context) {
	if m == nil {
		return
	}
	done := make(chan struct{})
	select {
	case m.requests <- mixRequest{action, ctx, done}:
		<-done
	case <-m.stopped:
	}
}

func (m *speechMix) run(path string, wanted func(audioSession) bool, dictating func() bool, limit time.Duration) {
	defer close(m.stopped)
	var mix *ducking
	var refresh, expire, listen <-chan time.Time
	release := func() {
		mix.close()
		mix, refresh, expire, listen = nil, nil, nil, nil
	}
	for {
		select {
		case req := <-m.requests:
			switch req.action {
			case beginClip:
				expire, listen = nil, nil
				if mix == nil {
					mix = startDuck(req.ctx, path, wanted)
				} else {
					mix.refresh()
				}
				if mix != nil {
					refresh = time.After(500 * time.Millisecond)
				}
			case betweenClips:
				if mix != nil {
					// The server normally ends this wait immediately after the last
					// acknowledgement. Never strand the mix on a broken connection.
					expire = time.After(limit)
					listen = time.After(100 * time.Millisecond)
				}
			case endBatch:
				if expire != nil {
					release()
				}
			case shutdownMix:
				release()
				close(req.done)
				return
			}
			close(req.done)
		case <-refresh:
			mix.refresh()
			refresh = time.After(500 * time.Millisecond)
		case <-listen:
			if dictating() {
				release()
			} else {
				listen = time.After(100 * time.Millisecond)
			}
		case <-expire:
			release()
		}
	}
}
