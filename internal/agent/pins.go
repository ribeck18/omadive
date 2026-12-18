package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// ProviderPins keeps each model on the provider that served it first.
// OpenRouter may otherwise route consecutive calls to different providers,
// and every switch means a cold prompt cache and a slow call. The pin is a
// preference, not a lock: fallbacks stay on, and when another provider
// serves pinMoveAfter calls in a row (the pinned one keeps failing) the pin
// moves to it.
type ProviderPins struct {
	mu     sync.Mutex
	path   string            // where pins are saved ("" = memory only)
	pins   map[string]string // model -> provider slug
	misses map[string]int
	other  map[string]string // model -> provider of the recent misses
}

const pinMoveAfter = 3

// LoadPins reads saved pins from path (missing file: none yet).
func LoadPins(path string) *ProviderPins {
	p := &ProviderPins{path: path, pins: map[string]string{}, misses: map[string]int{}, other: map[string]string{}}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(b, &p.pins)
		}
	}
	return p
}

// Get returns the model's pinned provider slug, if any.
func (p *ProviderPins) Get(model string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.pins[model]
}

// Observe records which provider served a call. It reports whether the pin
// changed (set for the first time, or moved).
func (p *ProviderPins) Observe(model, slug string) bool {
	if slug == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	cur, ok := p.pins[model]
	switch {
	case !ok:
	case cur == slug:
		p.misses[model] = 0
		return false
	default:
		if p.other[model] != slug {
			p.other[model], p.misses[model] = slug, 0
		}
		p.misses[model]++
		if p.misses[model] < pinMoveAfter {
			return false
		}
	}
	p.pins[model], p.misses[model], p.other[model] = slug, 0, ""
	p.saveLocked()
	return true
}

func (p *ProviderPins) saveLocked() {
	if p.path == "" {
		return
	}
	b, err := json.MarshalIndent(p.pins, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(p.path), 0o755)
	tmp := p.path + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, p.path)
	}
}
