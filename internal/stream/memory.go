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
	version uint64 // changes when an entry already sent to the model is rewritten
}

type pastRequest struct {
	id       string // speech item still waiting for its final transcript
	at       time.Time
	text     string
	finished bool
	items    []any
	bytes    int
}

const (
	memoryAge      = 30 * time.Minute
	memoryBytes    = 256 << 10
	memoryRequests = 24
)

func NewMemory() *Memory { return &Memory{} }

func (m *Memory) add(p pastRequest) {
	b, _ := json.Marshal(p.items)
	p.bytes = len(b) + len(p.text)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, p)
	// Evict whole requests, never a call without its result.
	total := 0
	for i := len(m.entries) - 1; i >= 0; i-- {
		total += m.entries[i].bytes
		if i < len(m.entries)-1 && (total > memoryBytes || len(m.entries)-i > memoryRequests) {
			m.entries = slices.Delete(m.entries, 0, i+1)
			return
		}
	}
}

// amend supplies the final words of a request that was interrupted before
// its transcript arrived, e.g. by a short pause in the middle of a sentence.
func (m *Memory) amend(id, text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.entries {
		p := &m.entries[i]
		if id == "" || p.id != id {
			continue
		}
		p.id = ""
		if text = strings.TrimSpace(text); text != "" && text != p.text {
			p.text = text
			m.version++
		}
		return
	}
}

// items renders the requests that are still recent, oldest first.
func (m *Memory) items() ([]any, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = slices.DeleteFunc(m.entries, func(p pastRequest) bool { return time.Since(p.at) > memoryAge })
	var out []any
	for _, p := range m.entries {
		if p.text == "" && len(p.items) == 0 {
			continue // no words yet
		}
		state := "finished"
		if !p.finished {
			state = "interrupted before it finished"
		}
		out = append(out, userMessage(fmt.Sprintf("[Earlier request at %s, %s] %q", clock(p.at), state, p.text), ""))
		out = append(out, p.items...)
	}
	return out, m.version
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
