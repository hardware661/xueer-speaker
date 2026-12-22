// Package voice turns a line of text into an mp3 in Xiaoxiao's voice and
// knows how long it plays. It does not know about speakers or queues.
//
// Text keeps its commas and full stops (the owner chose those pauses,
// 2026-11-14); emoji, "～" and parenthesised stage directions go. Lines over
// MaxRunes are refused, never cut: a half sentence read aloud is worse than
// asking the caller to say it shorter.
package voice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// DefaultVoice is the Edge voice's own id: Xiaoxiao at normal speed.
const DefaultVoice = "zh-CN-XiaoxiaoNeural"

// Option is one voice in the panel's 嗓子 switch: a Fish voice model or the
// Edge Xiaoxiao voice. Every option except native is a synthesized clip.
type Option struct {
	ID     string `json:"id"`     // stored in the setting and sent by /api/settings
	Name   string `json:"name"`   // shown in the panel: 温柔, 嘉岚, 晓晓…
	Engine string `json:"engine"` // fish / edge
	Model  string `json:"-"`      // the engine's voice: Fish reference_id, or the edge-tts --voice value
}

// The four Fish voices the owner picked (2026-12-17), in panel order:
// 温柔 is the default.
const (
	FishGentle  = "faccba1a8ac54016bcfc02761285e67f" // 温柔动听女声
	FishJialan  = "fbe02f8306fc4d3d915e9871722a39d5" // 嘉岚3.0
	FishMoli    = "6ce7ea8ada884bf3889fa7c7fb206691" // 御女茉莉
	FishXuejie  = "7f92f8afb8ec43bf81429cc1c9199cb1" // AD学姐
	EngineFish  = "fish"
	EngineEdge  = "edge"
	VoiceNative = "native"
	VoiceAuto   = "auto"
)

// Options returns the voice choices: the four Fish voices, then Edge
// Xiaoxiao and Xiao Ai's own voice. The catalog is the same wherever the
// service runs; XS_FISH_VOICES only chooses which of the four are offered
// (see ParseFishVoices).
func Options(fishVoices string) []Option {
	out := FishCatalog(fishVoices)
	out = append(out, Option{ID: "edge", Name: "晓晓", Engine: EngineEdge, Model: DefaultVoice})
	out = append(out, Option{ID: VoiceNative, Name: "小爱原声", Engine: "native"})
	return out
}

// FishCatalog is the Fish voices shown in the panel: all four by default;
// fishVoices (XS_FISH_VOICES, comma names or ids) narrows the list.
func FishCatalog(fishVoices string) []Option {
	all := []Option{
		{ID: "fish-" + FishGentle, Name: "温柔", Engine: EngineFish, Model: FishGentle},
		{ID: "fish-" + FishJialan, Name: "嘉岚", Engine: EngineFish, Model: FishJialan},
		{ID: "fish-" + FishMoli, Name: "茉莉", Engine: EngineFish, Model: FishMoli},
		{ID: "fish-" + FishXuejie, Name: "学姐", Engine: EngineFish, Model: FishXuejie},
	}
	pick := ParseFishVoices(fishVoices)
	if len(pick) == 0 {
		return all
	}
	var out []Option
	for _, o := range all {
		for _, p := range pick {
			if p == o.ID || p == o.Name || p == o.Model {
				out = append(out, o)
				break
			}
		}
	}
	if len(out) == 0 {
		return all
	}
	return out
}

// ParseFishVoices reads XS_FISH_VOICES: comma-separated names (温柔,嘉岚),
// ids or reference ids. "" = the default four.
func ParseFishVoices(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// Lookup returns the option with id from list ("" if absent).
func Lookup(list []Option, id string) (Option, bool) {
	for _, o := range list {
		if o.ID == id {
			return o, true
		}
	}
	return Option{}, false
}

// ForEngine returns the option a stored setting means: the option with
// that id, else the first option (温柔). "auto" — the pre-Fish setting and
// the old clients' word for "the synthesized voice" — is the first option
// too, so an upgraded service starts on the new default voice. With no
// catalogue the service keeps the old auto/native pair.
func ForEngine(list []Option, setting string) Option {
	if len(list) == 0 {
		if setting == VoiceNative {
			return Option{ID: VoiceNative, Name: "小爱原声", Engine: "native"}
		}
		return Option{ID: VoiceAuto, Name: "晓晓", Engine: EngineEdge, Model: DefaultVoice}
	}
	if o, ok := Lookup(list, setting); ok {
		return o
	}
	return list[0]
}

// MaxRunes is the longest line spoken.
const MaxRunes = 80

var (
	ErrTooLong = fmt.Errorf("voice: longer than %d characters, say it shorter", MaxRunes)
	ErrEmpty   = errors.New("voice: nothing left to say after cleaning")
)

// Engine synthesizes text into an mp3 file at out.
type Engine interface {
	Synthesize(ctx context.Context, text, voice, out string) error
}

// Clip is a rendered line.
type Clip struct {
	Path     string
	Duration time.Duration
	Text     string
}

// Voice renders lines with an Engine and caches them under dir.
// Several engines may be registered by name (fish, edge); RenderNamed picks
// one per line, Render uses what SetVoice/SetEngine made current.
type Voice struct {
	cacheMu sync.RWMutex
	dir     string
	engine  Engine
	voice   string

	engines map[string]Engine // engine name → implementation (optional)
	options []Option          // the catalogue; empty = single-engine mode
}

// New returns a Voice caching into dir: one engine, Xiaoxiao's voice.
func New(dir string, e Engine) *Voice {
	return &Voice{dir: dir, engine: e, voice: DefaultVoice}
}

// NewCatalog returns a Voice that routes each option to its engine: fish
// options go to fish, edge to the edge engine. list is the panel catalogue.
func NewCatalog(dir string, fish Fish, edge Engine, list []Option) *Voice {
	v := &Voice{dir: dir, engines: map[string]Engine{EngineFish: fish, EngineEdge: edge}, options: list}
	v.voice = list[0].ID // until the panel says otherwise
	return v
}

// Options returns the catalogue (nil in single-engine mode).
func (v *Voice) Options() []Option { return v.options }

// SetVoice chooses a catalogue option for Render.
func (v *Voice) SetVoice(id string) {
	if len(v.options) != 0 {
		v.voice = ForEngine(v.options, id).ID
	}
}

// CurrentVoice is the option Render uses now.
func (v *Voice) CurrentVoice() Option {
	return ForEngine(v.options, v.voice)
}

// RenderNamed renders text with the option id: its engine and its model.
// Empty or unknown id = the first catalogue option; no catalogue = the
// single engine. The cache key is engine + model + text, so one line said
// in two voices is two clips.
func (v *Voice) RenderNamed(ctx context.Context, text, id string) (Clip, error) {
	if len(v.options) == 0 {
		return v.Render(ctx, text)
	}
	o := ForEngine(v.options, id)
	eng := v.engines[o.Engine]
	if eng == nil {
		return Clip{}, fmt.Errorf("voice: no engine for %q", o.Engine)
	}
	return v.renderWith(ctx, eng, o.Engine+"\x00"+o.Model, text)
}

var (
	stageDirection = regexp.MustCompile(`[（(][^（）()]{0,20}[）)]`)
	tildes         = regexp.MustCompile(`[～~]+`)
	spaces         = regexp.MustCompile(`\s+`)
)

// Clean prepares text for reading aloud.
func Clean(s string) string {
	s = stageDirection.ReplaceAllString(s, "")
	s = tildes.ReplaceAllString(s, "，")
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 0x1F000, r >= 0x2600 && r <= 0x27BF, r == 0xFE0F, r == 0x200D:
			return -1
		case unicode.IsControl(r):
			return ' '
		}
		return r
	}, s)
	s = spaces.ReplaceAllString(strings.TrimSpace(s), " ")
	for _, dup := range []string{"，，", "，。", "，！", "，？"} {
		for strings.Contains(s, dup) {
			s = strings.ReplaceAll(s, dup, dup[len("，"):])
		}
	}
	s = strings.TrimLeft(s, "，")
	return strings.TrimRight(s, "，")
}

// Render returns the clip for text, synthesizing it on a cache miss.
func (v *Voice) Render(ctx context.Context, text string) (Clip, error) {
	if len(v.options) != 0 {
		return v.RenderNamed(ctx, text, v.voice)
	}
	return v.renderWith(ctx, v.engine, DefaultVoice, text)
}

// renderWith synthesizes with one engine and a cache key; the key holds
// the engine, its model (the setting's voice) and the text.
func (v *Voice) renderWith(ctx context.Context, eng Engine, key, text string) (Clip, error) {
	text = Clean(text)
	if text == "" {
		return Clip{}, ErrEmpty
	}
	if utf8.RuneCountInString(text) > MaxRunes {
		return Clip{}, ErrTooLong
	}
	v.cacheMu.RLock()
	defer v.cacheMu.RUnlock()
	sum := sha256.Sum256([]byte(key + "\x00" + text))
	path := filepath.Join(v.dir, hex.EncodeToString(sum[:16])+".mp3")
	if _, err := os.Stat(path); err != nil {
		tmp := path + ".part"
		if err := eng.Synthesize(ctx, text, keyModel(key), tmp); err != nil {
			os.Remove(tmp)
			return Clip{}, fmt.Errorf("voice: %w", err)
		}
		if err := os.Rename(tmp, path); err != nil {
			return Clip{}, err
		}
	} else {
		now := time.Now()
		os.Chtimes(path, now, now) // keeps it out of the next Prune
	}
	d, err := MP3Duration(path)
	if err != nil {
		os.Remove(path)
		return Clip{}, err
	}
	return Clip{Path: path, Duration: d, Text: text}, nil
}

// keyModel pulls the engine's model back out of a cache key
// ("engine\x00model"); the engine takes it as its voice argument.
func keyModel(key string) string {
	if i := strings.IndexByte(key, 0); i >= 0 {
		return key[i+1:]
	}
	return key
}

var clipName = regexp.MustCompile(`^[0-9a-f]{32}\.mp3(\.part)?$`)

// ClearCache removes only generated speech files, including interrupted writes.
func (v *Voice) ClearCache() error { return v.removeClips(time.Time{}) }

// Prune deletes cached clips not used for maxAge.
func (v *Voice) Prune(maxAge time.Duration) { _ = v.removeClips(time.Now().Add(-maxAge)) }

func (v *Voice) removeClips(before time.Time) error {
	v.cacheMu.Lock()
	defer v.cacheMu.Unlock()
	entries, err := os.ReadDir(v.dir)
	if err != nil {
		return err
	}
	var result error
	for _, e := range entries {
		if !clipName.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err == nil && info.Mode().IsRegular() && (before.IsZero() || info.ModTime().Before(before)) {
			err = os.Remove(filepath.Join(v.dir, e.Name()))
		}
		if err != nil && !os.IsNotExist(err) {
			result = err
		}
	}
	return result
}

// EdgeCLI runs the upstream edge-tts command (ADR 0001).
type EdgeCLI struct {
	Bin string // path to edge-tts
}

// Synthesize implements Engine.
func (e EdgeCLI) Synthesize(ctx context.Context, text, voice, out string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.Bin, "--voice", voice, "--text", text, "--write-media", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(b))
		if len(msg) > 200 {
			msg = msg[len(msg)-200:]
		}
		return fmt.Errorf("edge-tts: %w: %s", err, msg)
	}
	return nil
}
