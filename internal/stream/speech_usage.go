package stream

import (
	"encoding/json"
	"sync/atomic"
	"time"
)

const (
	finalTranscriber = "gpt-transcribe"
	liveTranscriber  = "gpt-live-transcribe"
	asrBytesPerMS    = 24000 * 2 / 1000 // mono PCM16
)

// speechEvent holds the accounting fields of a transcription event. Those are
// optional, so they are decoded apart from the events that transcription needs.
type speechEvent struct {
	Type   string
	ItemID string          `json:"item_id"`
	Start  json.RawMessage `json:"audio_start_ms"`
	End    json.RawMessage `json:"audio_end_ms"`
	Usage  json.RawMessage
}

// A Realtime transcription completion may report usage in audio seconds.
// Negative means that it did not.
func speechDuration(raw json.RawMessage) time.Duration {
	var u struct {
		Type    string
		Seconds *float64
	}
	if len(raw) == 0 || json.Unmarshal(raw, &u) != nil || u.Type != "duration" ||
		u.Seconds == nil || *u.Seconds < 0 || *u.Seconds > (24*time.Hour).Seconds() {
		return -1
	}
	return time.Duration(*u.Seconds * float64(time.Second))
}

// A live socket carries one utterance, including its VAD pre-roll. We normally
// close it as soon as live captions have served their purpose. In that case
// use only audio actually written, excluding queued packets and standby time.
type liveSpeechUsage struct {
	sent     int64
	reported atomic.Int64 // the socket reader can finish after cancellation
}

func newLiveSpeechUsage() *liveSpeechUsage {
	u := new(liveSpeechUsage)
	u.reported.Store(-1)
	return u
}

func (u *liveSpeechUsage) completed(raw []byte) {
	var e speechEvent
	_ = json.Unmarshal(raw, &e)
	u.reported.Store(int64(speechDuration(e.Usage)))
}

func (u *liveSpeechUsage) finish(report func(string, time.Duration)) {
	if report == nil {
		return
	}
	if d := time.Duration(u.reported.Load()); d >= 0 {
		report(liveTranscriber, d)
	} else if u.sent > 0 {
		report(liveTranscriber, time.Duration(u.sent)*time.Millisecond/asrBytesPerMS)
	}
}

// The main socket transcribes committed turns. Counting all submitted PCM
// would include the idle audio used for voice detection. Keep only recent
// item IDs and boundaries, as finals can arrive late, repeated or out of order.
// The socket reader owns everything except the microphone's byte counter.
type speechUsage struct {
	report func(string, time.Duration)
	sent   atomic.Int64
	items  [32]speechItem
	next   int
}

type speechItem struct {
	id                       string
	start, end               time.Duration
	started, committed, done bool
}

func (u *speechUsage) boundary(raw json.RawMessage) time.Duration {
	var ms *int64
	if json.Unmarshal(raw, &ms) != nil {
		ms = nil
	}
	// The read can beat the microphone recording its latest write.
	if ms != nil && *ms >= 0 && *ms <= u.sent.Load()/asrBytesPerMS+1000 {
		return time.Duration(*ms) * time.Millisecond
	}
	return time.Duration(u.sent.Load()) * time.Millisecond / asrBytesPerMS
}

func (u *speechUsage) observe(raw []byte) {
	var e speechEvent
	if u.report == nil || json.Unmarshal(raw, &e) != nil || e.ItemID == "" {
		return
	}
	switch e.Type {
	case "input_audio_buffer.speech_started", "input_audio_buffer.speech_stopped", "input_audio_buffer.committed",
		"conversation.item.input_audio_transcription.completed", "conversation.item.input_audio_transcription.failed":
	default:
		return
	}
	var item *speechItem
	for i := range u.items {
		if u.items[i].id == e.ItemID {
			item = &u.items[i]
			break
		}
	}
	if item == nil {
		// The primary transcriber begins work on a commit. A final for an
		// unknown item can be a replay after we settled and evicted it.
		if e.Type != "input_audio_buffer.speech_started" && e.Type != "input_audio_buffer.committed" {
			return
		}
		item = &u.items[u.next]
		u.next = (u.next + 1) % len(u.items)
		if item.committed && !item.done {
			u.complete(item, -1)
		}
		*item = speechItem{id: e.ItemID}
	}
	if item.done {
		return
	}
	switch e.Type {
	case "input_audio_buffer.speech_started":
		if !item.started {
			item.started, item.start = true, u.boundary(e.Start)
		}
	case "input_audio_buffer.speech_stopped":
		item.end = u.boundary(e.End)
	case "input_audio_buffer.committed":
		if !item.committed && item.end == 0 {
			item.end = u.boundary(nil)
		}
		item.committed = true
	default:
		if item.committed {
			u.complete(item, speechDuration(e.Usage))
		}
	}
}

func (u *speechUsage) complete(item *speechItem, d time.Duration) {
	item.done = true
	if d < 0 && item.started && item.end > item.start {
		d = item.end - item.start
	}
	u.report(finalTranscriber, d)
}

func (u *speechUsage) finish() {
	if u.report == nil {
		return
	}
	for i := range u.items {
		if item := &u.items[i]; item.committed && !item.done {
			u.complete(item, -1)
		}
	}
}
