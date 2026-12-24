package stream

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// Memory holds recent requests, their calls and their results. The daemon
// owns it, so a spoken stop, a pause or a lost connection doesn't make the
// next request start from nothing. It is never written to disk.
type Memory struct {
	mu      sync.Mutex
	entries []pastRequest
	version uint64 // advances whenever rendered memory items change
}

type pastRequest struct {
	id       string // speech item still waiting for its final transcript
	at       time.Time
	text     string
	finished bool
	items    []any
	bytes    int
}

func (p pastRequest) visible() bool {
	return p.text != "" || len(p.items) != 0
}

func entryBytes(p pastRequest) int {
	b, _ := json.Marshal(p.items)
	return len(b) + len(p.text)
}

const (
	memoryAge      = 30 * time.Minute
	memoryBytes    = 256 << 10
	memoryRequests = 24
)

func NewMemory() *Memory { return &Memory{} }

func (m *Memory) evictExpiredLocked(now time.Time) bool {
	evictedVisible := false
	m.entries = slices.DeleteFunc(m.entries, func(p pastRequest) bool {
		if now.Sub(p.at) <= memoryAge {
			return false
		}
		if p.visible() {
			evictedVisible = true
		}
		return true
	})
	return evictedVisible
}

func trimCut(entries []pastRequest) int {
	// Evict whole requests, never a call without its result. Keep the newest
	// request even if it alone exceeds memoryBytes.
	total := 0
	for i := len(entries) - 1; i >= 0; i-- {
		total += entries[i].bytes
		if i < len(entries)-1 && (total > memoryBytes || len(entries)-i > memoryRequests) {
			return i + 1
		}
	}
	return 0
}

func anyVisible(entries []pastRequest) bool {
	for _, p := range entries {
		if p.visible() {
			return true
		}
	}
	return false
}

func (m *Memory) add(p pastRequest) {
	p.text = strings.TrimSpace(p.text)
	if (!p.visible() && p.id == "") || time.Since(p.at) > memoryAge {
		return
	}
	p.items = slices.Clone(p.items)
	p.bytes = entryBytes(p)
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	changed := m.evictExpiredLocked(now)
	if now.Sub(p.at) <= memoryAge {
		m.entries = append(m.entries, p)
		if p.visible() {
			changed = true
		}
		if cut := trimCut(m.entries); cut > 0 {
			if anyVisible(m.entries[:cut]) {
				changed = true
			}
			m.entries = slices.Delete(m.entries, 0, cut)
		}
	}
	if changed {
		m.version++
	}
}

// amend supplies the final words of a request that was interrupted before
// its transcript arrived, e.g. by a short pause in the middle of a sentence.
func (m *Memory) amend(id, text string) {
	if id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	changed := m.evictExpiredLocked(now)
	for i := range m.entries {
		p := &m.entries[i]
		if p.id != id {
			continue
		}
		p.id = ""
		text = strings.TrimSpace(text)
		if text != "" && text != p.text {
			wasVisible := p.visible()
			p.text = text
			p.bytes = entryBytes(*p)
			if cut := trimCut(m.entries); cut > 0 {
				if i >= cut {
					changed = true
				} else {
					for j := range cut {
						if (j == i && wasVisible) || (j != i && m.entries[j].visible()) {
							changed = true
							break
						}
					}
				}
				m.entries = slices.Delete(m.entries, 0, cut)
			} else {
				changed = true
			}
		} else if !p.visible() {
			m.entries = slices.Delete(m.entries, i, i+1)
		}
		break
	}
	if changed {
		m.version++
	}
}

// items renders the requests that are still recent, oldest first.
func (m *Memory) items() ([]any, uint64) {
	out, _, version := m.render()
	return out, version
}

// render also returns where the newest request starts.
func (m *Memory) render() (out []any, last int, version uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.evictExpiredLocked(time.Now()) {
		m.version++
	}
	for _, p := range m.entries {
		if !p.visible() {
			continue // no words yet
		}
		last = len(out)
		state := "finished"
		if !p.finished {
			state = "interrupted before it finished"
		}
		out = append(out, userMessage(fmt.Sprintf("[Earlier request at %s, %s] %q", clock(p.at), state, p.text), ""))
		out = append(out, p.items...)
	}
	return out, last, m.version
}

func clock(t time.Time) string { return t.Format("15:04:05") }

// Called under session.mu. Keep the words even if no action was completed.
func (s *openAISession) archive(t *desktopTurn) {
	if t == nil || t.archived {
		return
	}
	t.archived = true
	if s.FastLoop() {
		s.archiveFast(t)
		return
	}
	p := pastRequest{at: t.started, text: t.instruction, finished: t.finished && t.inflight == nil && len(t.pending) == 0}
	if t.committed && !t.transcribed {
		p.id = t.id
	}
	for _, x := range t.history {
		p.items = append(p.items, x.items...)
	}
	// Every call needs an output. An interrupted one may still have acted.
	p.items = append(p.items, t.batch...)
	ids := make([]string, 0, len(t.pending))
	for id := range t.pending {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		p.items = append(p.items, map[string]string{"type": "function_call_output", "call_id": id,
			"output": "Interrupted by the user. It may or may not have taken effect."})
	}
	if p.text != "" || p.id != "" || len(p.items) != 0 {
		s.memory.add(p)
	}
}

// archiveFast saves plaintext turns using brief normal assistant/user messages
// (never function_call / function_call_output) and omits configuration_update
// items so archived memory never carries an effort override into later turns.
func (s *openAISession) archiveFast(t *desktopTurn) {
	p := pastRequest{
		at:       t.started,
		text:     t.instruction,
		finished: t.finished && t.round == nil && t.fastBatch == nil && len(t.pending) == 0,
	}
	if t.committed && !t.transcribed {
		p.id = t.id
	}
	for _, x := range t.history {
		for _, item := range x.items {
			if isConfigUpdate(item) {
				continue
			}
			p.items = append(p.items, item)
		}
	}
	if t.fastBatch != nil || len(t.pending) > 0 {
		p.items = append(p.items, formatInterruptedFastBatch(t.fastBatch, t.pending)...)
	}
	if p.text != "" || p.id != "" || len(p.items) != 0 {
		s.memory.add(p)
	}
}
