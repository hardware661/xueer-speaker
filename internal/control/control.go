// Package control holds the speaker's rules shared by the service and the
// serverless CLI: which sentences Xiao Ai may be told to carry out, how a
// do-not-disturb "until" is read, and the do-not-disturb hold itself.
package control

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ErrRefused: the sentence is not something an AI may make Xiao Ai do.
var ErrRefused = errors.New("这句不能让小爱执行：只用于闹钟、提醒、查信息和家里的设备，不能买东西、付款、打电话或发消息")

// refused are words that make a directive spend money or reach other
// people; an AI must never have Xiao Ai do those on the owner's behalf.
var refused = []string{"买", "下单", "付款", "支付", "转账", "充值", "打电话", "拨打", "呼叫", "发短信", "发消息", "发微信", "视频通话"}

// CheckDirective returns ErrRefused for an empty or unsafe sentence.
func CheckDirective(text string) error {
	t := strings.TrimSpace(text)
	if t == "" {
		return fmt.Errorf("%w（空的）", ErrRefused)
	}
	for _, w := range refused {
		if strings.Contains(t, w) {
			return ErrRefused
		}
	}
	return nil
}

// MaxDND is the longest do-not-disturb: an AI that forgets to switch it off
// does not silence the speaker for days.
const MaxDND = 12 * time.Hour

// ParseUntil reads "08:00" (the next time the clock shows it, at most a day
// away), "2h" / "90m" (from now, at most MaxDND) or "" (MaxDND).
func ParseUntil(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	var t time.Time
	switch {
	case s == "":
		t = now.Add(MaxDND)
	case strings.Contains(s, ":"):
		hm, err := time.Parse("15:04", s)
		if err != nil {
			return time.Time{}, fmt.Errorf("到几点要写成 08:00 这样: %w", err)
		}
		t = time.Date(now.Year(), now.Month(), now.Day(), hm.Hour(), hm.Minute(), 0, 0, now.Location())
		if !t.After(now) {
			t = t.AddDate(0, 0, 1)
		}
		return t, nil // the owner named the time: keep it
	default:
		d, err := time.ParseDuration(s)
		if err != nil || d <= 0 {
			return time.Time{}, fmt.Errorf("到几点要写成 08:00 或 2h 这样")
		}
		t = now.Add(d)
	}
	if t.After(now.Add(MaxDND)) {
		t = now.Add(MaxDND)
	}
	return t, nil
}

// QuietState contains no line contents. A zero Until means off.
type QuietState struct {
	Started, Until time.Time
	Held           int
}

// Quiet is our own do-not-disturb: while it is on, lines are kept but not
// spoken. Safe for concurrent use.
type Quiet struct {
	Now func() time.Time

	mu    sync.Mutex
	state QuietState
	save  func(QuietState) error
}

func (q *Quiet) now() time.Time {
	if q.Now != nil {
		return q.Now()
	}
	return time.Now()
}

// Restore installs a snapshot and its writer before serving requests.
func (q *Quiet) Restore(state QuietState, save func(QuietState) error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.state, q.save = state, save
}

// commit runs under mu so an older hold cannot overwrite a stop.
func (q *Quiet) commit(next QuietState) error {
	if q.save != nil {
		if err := q.save(next); err != nil {
			return err
		}
	}
	q.state = next
	return nil
}

// Start extends an active session without resetting its start or count.
// An expired session not yet collected by the watcher is returned for reporting.
func (q *Quiet) Start(t time.Time) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	next := q.state
	now := q.now()
	expired := 0
	if !now.Before(next.Until) {
		expired = next.Held
		next = QuietState{Started: now}
	}
	next.Until = t
	if err := q.commit(next); err != nil {
		return 0, err
	}
	return expired, nil
}

func (q *Quiet) On() bool { return !q.Until().IsZero() }

func (q *Quiet) Until() time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.now().Before(q.state.Until) {
		return time.Time{}
	}
	return q.state.Until
}

// Hold checks the deadline and counts a line in one operation.
func (q *Quiet) Hold() (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	next := q.state
	if !q.now().Before(next.Until) {
		return false, nil
	}
	next.Held++
	if err := q.commit(next); err != nil {
		return false, err
	}
	return true, nil
}

// Stop consumes the count exactly once. Automatic stops only claim expired sessions.
func (q *Quiet) Stop(onlyExpired bool) (int, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.state.Until.IsZero() || (onlyExpired && q.now().Before(q.state.Until)) {
		return 0, false, nil
	}
	n := q.state.Held
	if err := q.commit(QuietState{}); err != nil {
		return 0, false, err
	}
	return n, true, nil
}
