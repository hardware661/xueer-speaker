//go:build windows

package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"

	"github.com/go-ole/go-ole"
	"github.com/moutend/go-wca/pkg/wca"
	"golang.org/x/sys/windows"
)

// One volume owner at a time. An Ear interruption cancels playback, which
// restores the mix and gives the waiting dictation thread its turn.
const duckMutex = `Local\Xueer.AudioDuck`
const duckRatio = 0.2

type audioSession struct {
	id             string
	pid            uint32
	active, system bool
	level          float32
}

func backgroundAudio(s audioSession) bool {
	return s.active && !s.system && s.pid != 0 && s.pid != uint32(os.Getpid()) && s.level > 0
}

type ducking struct {
	lock   windows.Handle
	path   string
	wanted func(audioSession) bool
	saved  map[string]float32
}

// Windows mutex ownership follows the thread, not the goroutine. Keep the
// lock through restore, including on cancel and decoder/device errors.
func acquireDuck(path string) *ducking {
	if path == "" {
		return nil
	}
	runtime.LockOSThread()
	name, _ := windows.UTF16PtrFromString(duckMutex)
	h, err := windows.CreateMutex(nil, false, name)
	if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		runtime.UnlockOSThread()
		return nil
	}
	state, err := windows.WaitForSingleObject(h, 0)
	if err != nil || (state != windows.WAIT_OBJECT_0 && state != windows.WAIT_ABANDONED) {
		windows.CloseHandle(h)
		runtime.UnlockOSThread()
		return nil
	}
	return &ducking{lock: h, path: path, saved: make(map[string]float32)}
}

func (d *ducking) unlock() {
	windows.ReleaseMutex(d.lock)
	windows.CloseHandle(d.lock)
	runtime.UnlockOSThread()
}

func (d *ducking) recover() bool {
	data, err := os.ReadFile(d.path)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || json.Unmarshal(data, &d.saved) != nil || d.saved == nil {
		return false
	}
	return d.restore()
}

func recoverDuck(path string) {
	if d := acquireDuck(path); d != nil {
		defer d.unlock()
		d.recover()
	}
}

func startDuck(ctx context.Context, path string, wanted func(audioSession) bool) *ducking {
	if ctx.Err() != nil {
		return nil
	}
	d := acquireDuck(path)
	if d == nil {
		return nil
	}
	if !d.recover() {
		d.unlock()
		return nil
	}
	d.wanted = wanted
	d.refresh()
	return d
}

// Remember the original level before changing it, so an engine restart
// cannot strand a quiet mixer. Store only opaque instance hashes and levels.
func (d *ducking) refresh() {
	if d == nil {
		return
	}
	_ = audioSessions(func(s audioSession, v *wca.ISimpleAudioVolume) {
		if _, seen := d.saved[s.id]; seen || !d.wanted(s) {
			return
		}
		d.saved[s.id] = s.level
		body, err := json.Marshal(d.saved)
		if err != nil || os.WriteFile(d.path+".tmp", body, 0600) != nil || os.Rename(d.path+".tmp", d.path) != nil {
			delete(d.saved, s.id)
			return
		}
		if v.SetMasterVolume(s.level*duckRatio, nil) != nil {
			delete(d.saved, s.id)
		}
	})
}

func (d *ducking) close() {
	if d == nil {
		return
	}
	defer d.unlock()
	if len(d.saved) > 0 {
		d.restore()
	}
}

func (d *ducking) restore() bool {
	failed := false
	err := visitSessions(true, func(s audioSession, v *wca.ISimpleAudioVolume) {
		original, ok := d.saved[s.id]
		if !ok || original <= 0 || original > 1 {
			return
		}
		// Manual changes during the announcement win.
		if math.Abs(float64(s.level-original*duckRatio)) < 0.0001 {
			if err := v.SetMasterVolume(original, nil); err != nil {
				failed = true
			}
		}
	})
	if err != nil || failed {
		return false
	}
	clear(d.saved)
	return os.Remove(d.path) == nil
}

// Lower only the endpoint oto plays through. Restore also on a previous
// endpoint if the default device changed mid-utterance.
type sessionVisitor func(audioSession, *wca.ISimpleAudioVolume)

func audioSessions(visit sessionVisitor) error { return visitSessions(false, visit) }
func visitSessions(all bool, visit sessionVisitor) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil {
		if oe, ok := err.(*ole.OleError); !ok || oe.Code() != 1 {
			return err
		}
	}
	defer ole.CoUninitialize()
	var mm *wca.IMMDeviceEnumerator
	if err := wca.CoCreateInstance(wca.CLSID_MMDeviceEnumerator, 0, wca.CLSCTX_ALL, wca.IID_IMMDeviceEnumerator, &mm); err != nil {
		return err
	}
	defer mm.Release()
	var dev *wca.IMMDevice
	if !all {
		if err := mm.GetDefaultAudioEndpoint(wca.ERender, wca.EConsole, &dev); err != nil {
			return err
		}
		defer dev.Release()
		return endpointSessions(dev, visit)
	}
	var outputs *wca.IMMDeviceCollection
	if err := mm.EnumAudioEndpoints(wca.ERender, wca.DEVICE_STATE_ACTIVE, &outputs); err != nil {
		return err
	}
	defer outputs.Release()
	var count uint32
	if err := outputs.GetCount(&count); err != nil {
		return err
	}
	var first error
	for i := range count {
		if err := outputs.Item(i, &dev); err != nil {
			continue
		}
		if err := endpointSessions(dev, visit); err != nil && first == nil {
			first = err
		}
		dev.Release()
	}
	return first
}

func endpointSessions(dev *wca.IMMDevice, visit sessionVisitor) error {
	var manager *wca.IAudioSessionManager2
	if err := dev.Activate(wca.IID_IAudioSessionManager2, wca.CLSCTX_ALL, nil, &manager); err != nil {
		return err
	}
	defer manager.Release()
	var list *wca.IAudioSessionEnumerator
	if err := manager.GetSessionEnumerator(&list); err != nil {
		return err
	}
	defer list.Release()
	var count int
	if err := list.GetCount(&count); err != nil {
		return err
	}
	for i := 0; i < count; i++ {
		var c *wca.IAudioSessionControl
		if list.GetSession(i, &c) != nil {
			continue
		}
		inspectSession(c, visit)
		c.Release()
	}
	return nil
}

func inspectSession(c *wca.IAudioSessionControl, visit sessionVisitor) {
	var state uint32
	if c.GetState(&state) != nil || state == wca.AudioSessionStateExpired {
		return
	}
	var details *wca.IAudioSessionControl2
	if c.PutQueryInterface(wca.IID_IAudioSessionControl2, &details) != nil {
		return
	}
	defer details.Release()
	var id string
	var s audioSession
	if details.GetProcessId(&s.pid) != nil || details.GetSessionInstanceIdentifier(&id) != nil || id == "" {
		return
	}
	var v *wca.ISimpleAudioVolume
	if c.PutQueryInterface(wca.IID_ISimpleAudioVolume, &v) != nil {
		return
	}
	defer v.Release()
	if v.GetMasterVolume(&s.level) != nil {
		return
	}
	s.id = fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	s.active = state == wca.AudioSessionStateActive
	s.system = details.IsSystemSoundsSession() == nil
	visit(s, v)
}
