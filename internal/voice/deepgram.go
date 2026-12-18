package voice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const (
	defaultDeepgramURL    = "wss://api.deepgram.com/v1/listen"
	defaultDeepgramModel  = "nova-3"
	defaultDeepgramLang   = "en"
	deepgramDialTimeout   = 5 * time.Second
	deepgramFinishTimeout = 4 * time.Second
	deepgramChunkSamples  = sampleRate // 1s max per WebSocket frame
)

type deepgramConfig struct {
	URL      string
	APIKey   string
	Model    string
	Language string
	Keyterms []string
}

func buildDeepgramURL(cfg deepgramConfig) (string, error) {
	raw := strings.TrimSpace(cfg.URL)
	if raw == "" {
		raw = defaultDeepgramURL
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid deepgram url: %w", err)
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = defaultDeepgramModel
	}
	q := u.Query()
	q.Set("model", model)
	if lang := strings.TrimSpace(cfg.Language); lang != "" {
		q.Set("language", lang)
	}
	q.Set("encoding", "linear16")
	q.Set("sample_rate", fmt.Sprintf("%d", sampleRate))
	q.Set("channels", "1")
	q.Set("interim_results", "true")
	q.Set("smart_format", "true")
	q.Set("punctuate", "true")
	if strings.HasPrefix(strings.ToLower(model), "nova-3") {
		seen := map[string]bool{}
		for _, term := range cfg.Keyterms {
			term = strings.TrimSpace(term)
			if term == "" || seen[term] {
				continue
			}
			seen[term] = true
			q.Add("keyterm", term)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// float32ToPCM16 converts normalized [-1, 1] float32 samples to signed 16-bit
// little-endian PCM (Deepgram's linear16 encoding).
func float32ToPCM16(samples []float32) []byte {
	out := make([]byte, len(samples)*2)
	for i, v := range samples {
		if v > 1 {
			v = 1
		} else if v < -1 {
			v = -1
		}
		s := int16(math.Round(float64(v) * 32767))
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

type dgMessage struct {
	Type         string `json:"type"`
	IsFinal      bool   `json:"is_final"`
	SpeechFinal  bool   `json:"speech_final"`
	FromFinalize bool   `json:"from_finalize"`
	Channel      struct {
		Alternatives []struct {
			Transcript string `json:"transcript"`
		} `json:"alternatives"`
	} `json:"channel"`
	ErrMsg      string `json:"err_msg"`
	Description string `json:"description"`
	Message     string `json:"message"`
}

func joinTranscript(committed []string, interim string) string {
	interim = strings.TrimSpace(interim)
	if len(committed) == 0 {
		return interim
	}
	base := strings.Join(committed, " ")
	if interim == "" {
		return base
	}
	return base + " " + interim
}

// deepgramStream owns one utterance's live WebSocket session to Deepgram.
// Creating it returns immediately; dialing and streaming run in the background
// so the microphone processor never blocks.
type deepgramStream struct {
	cfg       deepgramConfig
	onPartial func(string)

	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	audioCh   chan []float32
	closed    bool
	sentPos   int64 // ring position through which audio has been queued
	finishing atomic.Bool

	done      chan struct{}
	finalText string
	err       error
}

func newDeepgramStream(parent context.Context, cfg deepgramConfig, preRoll []float32, sentPos int64, onPartial func(string)) *deepgramStream {
	ctx, cancel := context.WithCancel(parent)
	s := &deepgramStream{
		cfg:       cfg,
		onPartial: onPartial,
		ctx:       ctx,
		cancel:    cancel,
		audioCh:   make(chan []float32, 400),
		sentPos:   sentPos,
		done:      make(chan struct{}),
	}
	cp := append([]float32(nil), preRoll...)
	go s.run(cp)
	return s
}

// Send queues PCM samples to be streamed to Deepgram. Non-blocking and safe to
// call concurrently with Finish or Cancel.
func (s *deepgramStream) Send(samples []float32) {
	if len(samples) == 0 {
		return
	}
	cp := append([]float32(nil), samples...)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.audioCh <- cp:
	default:
	}
}

// SendFromRing slices any audio from the ring buffer newer than the last queued
// position up to pos, queuing it without gaps or duplicates.
func (s *deepgramStream) SendFromRing(r *ring, pos int64) {
	s.mu.Lock()
	if s.closed || pos <= s.sentPos {
		s.mu.Unlock()
		return
	}
	from := s.sentPos
	s.sentPos = pos
	s.mu.Unlock()
	s.Send(r.Slice(from, pos))
}

// Finish flushes queued audio, tells Deepgram to finalize and close the stream,
// and waits for the complete transcript.
func (s *deepgramStream) Finish(ctx context.Context) (string, error) {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.audioCh)
	}
	s.mu.Unlock()
	select {
	case <-s.done:
		return s.finalText, s.err
	case <-ctx.Done():
		s.cancel()
		<-s.done
		return s.finalText, ctx.Err()
	}
}

// Cancel aborts the stream immediately without waiting for finalization.
func (s *deepgramStream) Cancel() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.audioCh)
	}
	s.mu.Unlock()
	s.cancel()
}

func (s *deepgramStream) run(preRoll []float32) {
	defer close(s.done)

	wsURL, err := buildDeepgramURL(s.cfg)
	if err != nil {
		s.err = err
		return
	}
	dialCtx, dialCancel := context.WithTimeout(s.ctx, deepgramDialTimeout)
	ws, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Token " + s.cfg.APIKey},
		},
	})
	dialCancel()
	if err != nil {
		s.err = formatDeepgramDialErr(resp, err)
		return
	}
	ws.SetReadLimit(1 << 20)

	var (
		readText string
		readErr  error
	)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		var committed []string
		var interim string
		var lastEmitted string
		for {
			_, data, err := ws.Read(s.ctx)
			if err != nil {
				if !isNormalWSClose(err) && s.ctx.Err() == nil {
					readErr = err
				}
				break
			}
			var msg dgMessage
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			switch msg.Type {
			case "Error":
				desc := msg.Description
				if desc == "" {
					desc = msg.ErrMsg
				}
				if desc == "" {
					desc = msg.Message
				}
				if desc == "" {
					desc = "unknown error"
				}
				readErr = fmt.Errorf("deepgram: %s", desc)
				return
			case "Metadata":
				// Sent by Deepgram right after CloseStream finishes flushing.
				readText = joinTranscript(committed, "")
				if readText == "" {
					readText = interim
				}
				return
			case "Results":
				tr := ""
				if len(msg.Channel.Alternatives) > 0 {
					tr = strings.TrimSpace(msg.Channel.Alternatives[0].Transcript)
				}
				if msg.IsFinal {
					if tr != "" {
						committed = append(committed, tr)
					}
					interim = ""
				} else {
					interim = tr
				}
				full := joinTranscript(committed, interim)
				if full != "" && full != lastEmitted && !s.finishing.Load() && s.onPartial != nil {
					lastEmitted = full
					s.onPartial(full)
				}
			}
		}
		readText = joinTranscript(committed, "")
		if readText == "" {
			readText = interim
		}
	}()

	sendSamples := func(samples []float32) error {
		for len(samples) > 0 {
			n := min(len(samples), deepgramChunkSamples)
			b := float32ToPCM16(samples[:n])
			samples = samples[n:]
			if err := ws.Write(s.ctx, websocket.MessageBinary, b); err != nil {
				return err
			}
		}
		return nil
	}

	var writeErr error
	audioClosed := false
	if len(preRoll) > 0 {
		writeErr = sendSamples(preRoll)
	}
	if writeErr == nil {
	writeLoop:
		for {
			select {
			case <-s.ctx.Done():
				break writeLoop
			case <-readDone:
				break writeLoop
			case chunk, ok := <-s.audioCh:
				if !ok {
					audioClosed = true
					break writeLoop
				}
				if err := sendSamples(chunk); err != nil {
					writeErr = err
					break writeLoop
				}
			}
		}
	}

	if audioClosed && writeErr == nil && s.ctx.Err() == nil {
		s.finishing.Store(true)
		finCtx, finCancel := context.WithTimeout(s.ctx, deepgramFinishTimeout)
		_ = ws.Write(finCtx, websocket.MessageText, []byte(`{"type":"Finalize"}`))
		_ = ws.Write(finCtx, websocket.MessageText, []byte(`{"type":"CloseStream"}`))
		select {
		case <-readDone:
		case <-finCtx.Done():
			ws.CloseNow()
			<-readDone
		}
		finCancel()
	} else {
		ws.CloseNow()
		<-readDone
	}

	s.finalText = strings.TrimSpace(readText)
	switch {
	case s.ctx.Err() != nil && !audioClosed:
		s.err = s.ctx.Err()
	case readErr != nil && s.finalText == "":
		s.err = readErr
	case writeErr != nil && s.finalText == "":
		s.err = writeErr
	}
}

func isNormalWSClose(err error) bool {
	if errors.Is(err, io.EOF) {
		return true
	}
	st := websocket.CloseStatus(err)
	return st == websocket.StatusNormalClosure || st == websocket.StatusGoingAway
}

func formatDeepgramDialErr(resp *http.Response, err error) error {
	if resp == nil {
		return fmt.Errorf("deepgram connect: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := strings.TrimSpace(string(body))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("deepgram rejected the API key (HTTP %d)", resp.StatusCode)
	}
	if msg != "" {
		return fmt.Errorf("deepgram HTTP %d: %s", resp.StatusCode, msg)
	}
	return fmt.Errorf("deepgram HTTP %d: %w", resp.StatusCode, err)
}
