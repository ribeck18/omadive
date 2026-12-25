package stream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestInworldEndpointDerivation(t *testing.T) {
	cases := []struct {
		name    string
		baseURL string
		want    string
		wantErr bool
	}{
		{
			name:    "empty defaults to OpenRouter",
			baseURL: "",
			want:    "wss://openrouter.ai/api/alpha/realtime?model=inworld%2Finworld-stt-1.5-realtime",
		},
		{
			name:    "OpenRouter api/v1",
			baseURL: "https://openrouter.ai/api/v1",
			want:    "wss://openrouter.ai/api/alpha/realtime?model=inworld%2Finworld-stt-1.5-realtime",
		},
		{
			name:    "OpenRouter api/v1 trailing slash",
			baseURL: "https://openrouter.ai/api/v1/",
			want:    "wss://openrouter.ai/api/alpha/realtime?model=inworld%2Finworld-stt-1.5-realtime",
		},
		{
			name:    "OpenRouter bare host",
			baseURL: "https://openrouter.ai",
			want:    "wss://openrouter.ai/api/alpha/realtime?model=inworld%2Finworld-stt-1.5-realtime",
		},
		{
			name:    "custom loopback http server",
			baseURL: "http://127.0.0.1:18080",
			want:    "ws://127.0.0.1:18080/api/alpha/realtime?model=inworld%2Finworld-stt-1.5-realtime",
		},
		{
			name:    "custom loopback http api/v1",
			baseURL: "http://127.0.0.1:18080/api/v1",
			want:    "ws://127.0.0.1:18080/api/alpha/realtime?model=inworld%2Finworld-stt-1.5-realtime",
		},
		{
			name:    "custom loopback proxy prefix",
			baseURL: "http://127.0.0.1:18080/proxy/api/v1",
			want:    "ws://127.0.0.1:18080/proxy/api/alpha/realtime?model=inworld%2Finworld-stt-1.5-realtime",
		},
		{
			name:    "custom ws realtime URL",
			baseURL: "ws://127.0.0.1:18080/api/alpha/realtime",
			want:    "ws://127.0.0.1:18080/api/alpha/realtime?model=inworld%2Finworld-stt-1.5-realtime",
		},
		{
			name:    "invalid URL never falls back to real provider",
			baseURL: "://bad-url",
			wantErr: true,
		},
		{
			name:    "unsupported scheme rejected",
			baseURL: "ftp://openrouter.ai/api/v1",
			wantErr: true,
		},
		{
			name:    "relative path rejected",
			baseURL: "/api/v1",
			wantErr: true,
		},
		{
			name:    "missing host rejected",
			baseURL: "https:///api/v1",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := inworldEndpoint(tc.baseURL)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("inworldEndpoint(%q) = %q, want error", tc.baseURL, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("inworldEndpoint(%q) unexpected error: %v", tc.baseURL, err)
			}
			if got != tc.want {
				t.Fatalf("inworldEndpoint(%q) = %q, want %q", tc.baseURL, got, tc.want)
			}
		})
	}
}

func TestDialInworldHandshakeAudioAndRedaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	const secretKey = "sk-or-test-secret-987654"
	var gotPath, gotModel, gotAuth, gotQuery string
	firstMsg := make(chan []byte, 1)
	secondMsg := make(chan []byte, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotModel = r.URL.Query().Get("model")
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept websocket: %v", err)
			return
		}
		defer conn.CloseNow()
		_, m1, err := conn.Read(ctx)
		if err != nil {
			return
		}
		firstMsg <- m1
		_, m2, err := conn.Read(ctx)
		if err != nil {
			return
		}
		secondMsg <- m2
		_, _, _ = conn.Read(ctx)
	}))
	defer srv.Close()

	sock, err := dialInworld(ctx, srv.URL+"/api/v1", secretKey)
	if err != nil {
		t.Fatalf("dialInworld: %v", err)
	}
	defer sock.Close()

	if gotPath != "/api/alpha/realtime" {
		t.Fatalf("path = %q, want /api/alpha/realtime", gotPath)
	}
	if gotModel != "inworld/inworld-stt-1.5-realtime" {
		t.Fatalf("model query = %q, want inworld/inworld-stt-1.5-realtime", gotModel)
	}
	if strings.Contains(gotQuery, secretKey) {
		t.Fatalf("API key leaked into query string: %q", gotQuery)
	}
	if gotAuth != "Bearer "+secretKey {
		t.Fatalf("Authorization = %q, want Bearer key", gotAuth)
	}

	var cfg struct {
		TranscribeConfig struct {
			ModelID          string `json:"modelId"`
			AudioEncoding    string `json:"audioEncoding"`
			SampleRateHertz  int    `json:"sampleRateHertz"`
			NumberOfChannels int    `json:"numberOfChannels"`
		} `json:"transcribeConfig"`
	}
	if err := json.Unmarshal(<-firstMsg, &cfg); err != nil {
		t.Fatalf("unmarshal transcribeConfig: %v", err)
	}
	if cfg.TranscribeConfig.ModelID != "inworld/inworld-stt-1.5" ||
		cfg.TranscribeConfig.AudioEncoding != "LINEAR16" ||
		cfg.TranscribeConfig.SampleRateHertz != 16000 ||
		cfg.TranscribeConfig.NumberOfChannels != 1 {
		t.Fatalf("unexpected transcribeConfig: %+v", cfg.TranscribeConfig)
	}

	pcm := []byte{0x01, 0x02, 0x03, 0x04, 0x7f, 0x80}
	if err := sendInworld(ctx, sock, pcm); err != nil {
		t.Fatalf("sendInworld: %v", err)
	}
	var chunk struct {
		AudioChunk struct {
			Content string `json:"content"`
		} `json:"audioChunk"`
	}
	if err := json.Unmarshal(<-secondMsg, &chunk); err != nil {
		t.Fatalf("unmarshal audioChunk: %v", err)
	}
	decoded, err := base64.StdEncoding.DecodeString(chunk.AudioChunk.Content)
	if err != nil {
		t.Fatalf("decode base64 audioChunk: %v", err)
	}
	if !bytes.Equal(decoded, pcm) {
		t.Fatalf("decoded PCM = %x, want %x", decoded, pcm)
	}

	if err := sendInworld(ctx, sock, []byte{0x01}); err == nil {
		t.Fatal("expected error for incomplete PCM16 sample")
	}

	// Missing key fails without dialing.
	if _, err := dialInworld(ctx, srv.URL+"/api/v1", "  "); err == nil {
		t.Fatal("expected error for missing API key")
	}

	// Redirect must never forward Authorization or audio to another host.
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/api/alpha/realtime", http.StatusFound)
	}))
	defer redir.Close()
	if _, err := dialInworld(ctx, redir.URL+"/api/v1", secretKey); err == nil {
		t.Fatal("expected redirect rejection")
	} else if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("error leaked API key: %v", err)
	}
}

func TestInworldWebSocketFullLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	serverSend := make(chan string, 16)
	audioGot := make(chan []byte, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		// Read transcribeConfig.
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		// Pump outgoing server messages concurrently with audio reads.
		go func() {
			for msg := range serverSend {
				if err := conn.Write(ctx, websocket.MessageText, []byte(msg)); err != nil {
					return
				}
			}
		}()
		for {
			_, b, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var chunk struct {
				AudioChunk struct {
					Content []byte `json:"content"`
				} `json:"audioChunk"`
			}
			if json.Unmarshal(b, &chunk) == nil && len(chunk.AudioChunk.Content) > 0 {
				audioGot <- chunk.AudioChunk.Content
			}
		}
	}))
	defer srv.Close()

	sock, err := dialInworld(ctx, srv.URL+"/api/v1", "sk-or-loopback-key")
	if err != nil {
		t.Fatalf("dialInworld: %v", err)
	}

	var looks atomic.Int32
	s := newFastTestSession(t, SessionConfig{
		APIKey: "sk-or-loopback-key",
	})
	s.asr = sock
	s.inworld = true
	s.externalSpeech = true
	s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		looks.Add(1)
		call := Event{Kind: EventToolCall, ID: "done-1", Name: "done", Args: json.RawMessage(`{}`)}
		d.sink.call(call)
		return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
	}
	go s.run()
	t.Cleanup(func() {
		close(serverSend)
		s.Close()
		s.WaitClosed()
	})

	// SendAudio forwards raw 16 kHz PCM16 through sendInworld (no 24 kHz resample).
	rawPCM := []byte{0x10, 0x00, 0x20, 0x00, 0x30, 0x00, 0x40, 0x00}
	if err := s.SendAudio(ctx, rawPCM); err != nil {
		t.Fatalf("SendAudio: %v", err)
	}
	select {
	case got := <-audioGot:
		if !bytes.Equal(got, rawPCM) {
			t.Fatalf("received PCM = %x, want %x", got, rawPCM)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for audio chunk")
	}

	// 1. speechStarted opens segment.
	serverSend <- `{"result":{"speechStarted":{}}}`
	start := fastWaitEvent(t, s, EventSpeechStart)
	if start.ID == "" || start.Continues {
		t.Fatalf("unexpected start event: %+v", start)
	}

	// 2. Interim transcript replaces prior (cumulative, not delta).
	serverSend <- `{"result":{"transcription":{"transcript":"open my","isFinal":false}}}`
	live1 := fastWaitEvent(t, s, EventLiveTranscript)
	if live1.ID != start.ID || live1.Text != "open my" || live1.Words != "open my" {
		t.Fatalf("unexpected first interim: %+v", live1)
	}

	// 3. speechStopped is informational only and MUST NOT finalize.
	serverSend <- `{"result":{"speechStopped":{}}}`
	fastAssertNoEvent(t, s, 60*time.Millisecond)

	// 4. Subsequent speechStarted while segment is still open keeps the same ID,
	//    and cumulative interim replaces prior text.
	serverSend <- `{"result":{"speechStarted":{}}}`
	serverSend <- `{"result":{"transcription":{"transcript":"open my inbox","isFinal":false}}}`
	live2 := fastWaitEvent(t, s, EventLiveTranscript)
	if live2.ID != start.ID || live2.Text != "open my inbox" || live2.Words != "open my inbox" {
		t.Fatalf("unexpected second interim: %+v", live2)
	}

	// RespondLive works on external/Inworld audio without OpenAI's sidecar socket.
	if err := s.RespondLive(ctx, LiveRequest{ID: start.ID, Revision: 1, Text: "open my inbox"}); err != nil {
		t.Fatalf("RespondLive failed: %v", err)
	}
	if err := s.RespondLive(ctx, LiveRequest{ID: start.ID, Revision: 1, Text: "open my inbox"}); !errors.Is(err, ErrLiveStale) {
		t.Fatalf("duplicate revision = %v, want ErrLiveStale", err)
	}
	call := fastWaitEvent(t, s, EventToolCall)
	fastWaitEvent(t, s, EventTurnEnd)
	if err := s.SendToolResult(ctx, call.ID, call.Name, "ok", true); err != nil {
		t.Fatalf("SendToolResult: %v", err)
	}

	// 5. isFinal:true commits ONCE (EventSpeechEnd then EventTranscript{Final:true}).
	serverSend <- `{"result":{"transcription":{"transcript":"open my inbox","isFinal":true}}}`
	end := fastWaitEvent(t, s, EventSpeechEnd)
	if end.ID != start.ID {
		t.Fatalf("EventSpeechEnd ID = %q, want %q", end.ID, start.ID)
	}
	final := fastWaitEvent(t, s, EventTranscript)
	if !final.Final || final.ID != start.ID || final.Text != "open my inbox" || final.Words != "open my inbox" {
		t.Fatalf("unexpected final transcript: %+v", final)
	}

	// 6. speechStopped AFTER isFinal and duplicate isFinal are both no-ops.
	serverSend <- `{"result":{"speechStopped":{}}}`
	serverSend <- `{"result":{"transcription":{"transcript":"open my inbox","isFinal":true}}}`
	fastAssertNoEvent(t, s, 60*time.Millisecond)

	// FinalizeSpeech sees work already settled on matching words -> skipped TurnEnd, no second look.
	if err := s.FinalizeSpeech(ctx, start.ID, "", "open my inbox"); err != nil {
		t.Fatalf("FinalizeSpeech: %v", err)
	}
	te := fastWaitEvent(t, s, EventTurnEnd)
	if !te.Final || te.Decision.Transport != "skipped" {
		t.Fatalf("unexpected final TurnEnd: %+v", te)
	}
	if looks.Load() != 1 {
		t.Fatalf("looks = %d, want 1", looks.Load())
	}
}

func TestInworldOfflineRetractionFinalWithoutPartialAndErrors(t *testing.T) {
	t.Run("final without prior partial or speechStarted does not panic", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"press Tab","isFinal":true}}}`)); err != nil {
			t.Fatalf("handleInworld: %v", err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		end := fastWaitEvent(t, s, EventSpeechEnd)
		final := fastWaitEvent(t, s, EventTranscript)
		if start.ID == "" || end.ID != start.ID || final.ID != start.ID || !final.Final || final.Words != "press Tab" {
			t.Fatalf("unexpected sequence: start=%+v end=%+v final=%+v", start, end, final)
		}
	})

	t.Run("final retraction invalidates live call and re-decides on corrected words", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true
		asked := make(chan string, 4)
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			asked <- d.words
			call := Event{Kind: EventToolCall, ID: "type-" + d.words, Name: "type", Args: json.RawMessage(`{"text":"x"}`)}
			d.sink.call(call)
			return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
		}

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"email Jane","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.RespondLive(s.ctx, LiveRequest{ID: start.ID, Revision: 1, Text: "email Jane"}); err != nil {
			t.Fatal(err)
		}
		firstCall := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		if got := <-asked; got != "email Jane" {
			t.Fatalf("live look asked %q, want email Jane", got)
		}

		// Final transcript corrects Jane -> Jake.
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"email Jake","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		final := fastWaitEvent(t, s, EventTranscript)
		if final.Words != "email Jake" {
			t.Fatalf("final words = %q, want email Jake", final.Words)
		}
		select {
		case <-firstCall.Invalidated:
		default:
			t.Fatal("call for retracted wording was not invalidated before EventTranscript")
		}
		if err := s.SendToolResult(s.ctx, firstCall.ID, firstCall.Name, "ERROR: invalidated", true); err != nil {
			t.Fatal(err)
		}
		if err := s.FinalizeSpeech(s.ctx, start.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		if got := <-asked; got != "email Jake" {
			t.Fatalf("final look asked %q, want email Jake", got)
		}
	})

	t.Run("empty final discards noisy partial without executing", func(t *testing.T) {
		var looks atomic.Int32
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, _ decision) (responseOutput, error) {
			looks.Add(1)
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"open mail","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"   ","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		final := fastWaitEvent(t, s, EventTranscript)
		if !final.Final || final.Text != "" || final.Words != "" {
			t.Fatalf("unexpected empty final: %+v", final)
		}
		if err := s.FinalizeSpeech(s.ctx, start.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		te := fastWaitEvent(t, s, EventTurnEnd)
		if !te.Final {
			t.Fatalf("expected final TurnEnd, got %+v", te)
		}
		if looks.Load() != 0 {
			t.Fatalf("looks = %d, want 0", looks.Load())
		}
	})

	t.Run("inworld error payloads", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		if err := s.handleInworld([]byte(`{"error":{"code":16,"message":"unauthorized"}}`)); err == nil || !strings.Contains(err.Error(), "unauthorized") {
			t.Fatalf("object error = %v", err)
		}
		if err := s.handleInworld([]byte(`{"error":"bad stream"}`)); err == nil || !strings.Contains(err.Error(), "bad stream") {
			t.Fatalf("string error = %v", err)
		}
		if err := s.handleInworld([]byte(`{not json`)); err == nil {
			t.Fatal("expected error for malformed JSON")
		}
	})
}

func TestInworldTypedSupersessionProtectsTypedTurn(t *testing.T) {
	heard := make(chan Heard, 4)
	s := newFastTestSession(t, SessionConfig{
		OnHeard: func(h Heard) { heard <- h },
	})
	s.inworld = true
	s.externalSpeech = true
	asked := make(chan string, 4)
	s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		asked <- d.words
		<-ctx.Done()
		return responseOutput{}, ctx.Err()
	}

	if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
		t.Fatal(err)
	}
	start := fastWaitEvent(t, s, EventSpeechStart)
	if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"delete everything","isFinal":false}}}`)); err != nil {
		t.Fatal(err)
	}
	fastWaitEvent(t, s, EventLiveTranscript)

	// User submits a typed turn; active Inworld utterance must be retired.
	if err := s.SendTextTurn(s.ctx, "open settings"); err != nil {
		t.Fatalf("SendTextTurn: %v", err)
	}
	fastWaitEvent(t, s, EventTextStart)
	if got := <-asked; got != "open settings" {
		t.Fatalf("typed turn asked %q, want open settings", got)
	}

	// Late interims, speechStopped, and late finals from before SendTextTurn
	// must NOT hijack the typed turn.
	for _, msg := range []string{
		`{"result":{"transcription":{"transcript":"delete everything now","isFinal":false}}}`,
		`{"result":{"speechStopped":{}}}`,
		`{"result":{"transcription":{"transcript":"delete everything now","isFinal":true}}}`,
		`{"result":{"transcription":{"transcript":"second late final","isFinal":true}}}`,
	} {
		if err := s.handleInworld([]byte(msg)); err != nil {
			t.Fatalf("handleInworld(%s): %v", msg, err)
		}
	}
	if err := s.RespondLive(s.ctx, LiveRequest{ID: start.ID, Revision: 1, Text: "delete everything now"}); !errors.Is(err, ErrLiveStale) {
		t.Fatalf("stale RespondLive = %v, want ErrLiveStale", err)
	}
	fastAssertNoEvent(t, s, 50*time.Millisecond)

	s.mu.Lock()
	curInstruction := s.turn.instruction
	curID := s.turn.id
	s.mu.Unlock()
	if curID != "" || curInstruction != "open settings" {
		t.Fatalf("typed turn was hijacked: id=%q instruction=%q", curID, curInstruction)
	}

	// Interrupted speech final was still reported via OnHeard.
	var sawTyped, sawInterrupted bool
	for range 2 {
		select {
		case h := <-heard:
			if h.Typed && h.Text == "open settings" {
				sawTyped = true
			}
			if !h.Typed && h.ID == start.ID && h.Text == "delete everything now" {
				sawInterrupted = true
			}
		case <-time.After(time.Second):
			t.Fatal("missing OnHeard notifications")
		}
	}
	if !sawTyped || !sawInterrupted {
		t.Fatalf("sawTyped=%v sawInterrupted=%v", sawTyped, sawInterrupted)
	}

	// A fresh speechStarted after the typed turn clears supersession.
	if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
		t.Fatal(err)
	}
	nextStart := fastWaitEvent(t, s, EventSpeechStart)
	if nextStart.ID == "" || nextStart.ID == start.ID {
		t.Fatalf("expected fresh segment ID after typed turn, got %+v", nextStart)
	}
}

func TestInworldNoiseDuringRunningActionDiscardsAndResumesTask(t *testing.T) {
	shorten(t, &inworldStopWait, 45*time.Millisecond)
	s := newFastTestSession(t, SessionConfig{})
	s.inworld = true
	s.externalSpeech = true

	var step atomic.Int32
	asked := make(chan string, 4)
	s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		asked <- d.words
		n := step.Add(1)
		if n == 1 {
			call := Event{Kind: EventToolCall, ID: "c1", Name: "click", Args: json.RawMessage(`{"label":"Report"}`)}
			d.sink.call(call)
			return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
		}
		call := Event{Kind: EventToolCall, ID: "c2", Name: "done", Args: json.RawMessage(`{}`)}
		d.sink.call(call)
		return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
	}

	// Start task "open the report and email it" and begin executing step 1.
	if err := s.SendText(s.ctx, "open the report and email it"); err != nil {
		t.Fatal(err)
	}
	if got := <-asked; got != "open the report and email it" {
		t.Fatalf("step 1 asked %q", got)
	}
	c1 := fastWaitEvent(t, s, EventToolCall)
	fastWaitEvent(t, s, EventTurnEnd)

	// While c1 is running, background noise triggers speechStarted then speechStopped without isFinal.
	if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
		t.Fatal(err)
	}
	noiseStart := fastWaitEvent(t, s, EventSpeechStart)
	if !noiseStart.Continues || noiseStart.Words != "open the report and email it" {
		t.Fatalf("unexpected noise start: %+v", noiseStart)
	}
	if err := s.handleInworld([]byte(`{"result":{"speechStopped":{}}}`)); err != nil {
		t.Fatal(err)
	}

	// speechStopped must NOT finalize immediately on silence.
	fastAssertNoEvent(t, s, 10*time.Millisecond)
	s.mu.Lock()
	committedEarly := s.turn.committed
	s.mu.Unlock()
	if committedEarly {
		t.Fatal("speechStopped finalized immediately instead of waiting for bounded watchdog")
	}

	// Action c1 completes while the noise segment is still open.
	if err := s.SendToolResult(s.ctx, c1.ID, c1.Name, "ok", true); err != nil {
		t.Fatal(err)
	}

	// Bounded watchdog discards the empty noise segment cleanly.
	end := fastWaitEvent(t, s, EventSpeechEnd)
	if end.ID != noiseStart.ID {
		t.Fatalf("EventSpeechEnd ID = %q, want %q", end.ID, noiseStart.ID)
	}
	final := fastWaitEvent(t, s, EventTranscript)
	if !final.Final || final.ID != noiseStart.ID || final.Text != "" || final.Words != "open the report and email it" {
		t.Fatalf("unexpected discard transcript: %+v", final)
	}

	// Handoff resumes the interrupted previous task and completes step 2.
	if err := s.FinalizeSpeech(s.ctx, noiseStart.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := <-asked; got != "open the report and email it" {
		t.Fatalf("resumed step 2 asked %q, want open the report and email it", got)
	}
	c2 := fastWaitEvent(t, s, EventToolCall)
	if c2.Name != "done" {
		t.Fatalf("step 2 call = %+v, want done", c2)
	}
	fastWaitEvent(t, s, EventTurnEnd)
	if err := s.SendToolResult(s.ctx, c2.ID, c2.Name, "ok", true); err != nil {
		t.Fatal(err)
	}
}

func TestInworldQuickPauseCancelsStopWatchdog(t *testing.T) {
	shorten(t, &inworldStopWait, 50*time.Millisecond)
	s := newFastTestSession(t, SessionConfig{})
	s.inworld = true
	s.externalSpeech = true

	if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
		t.Fatal(err)
	}
	start := fastWaitEvent(t, s, EventSpeechStart)
	if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"open the report","isFinal":false}}}`)); err != nil {
		t.Fatal(err)
	}
	fastWaitEvent(t, s, EventLiveTranscript)

	// Brief pause (speechStopped), then user resumes within inworldStopWait.
	if err := s.handleInworld([]byte(`{"result":{"speechStopped":{}}}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(15 * time.Millisecond)
	if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
		t.Fatal(err)
	}

	// Wait past original inworldStopWait; cancelled watchdog must NOT commit.
	fastAssertNoEvent(t, s, 70*time.Millisecond)
	s.mu.Lock()
	committed := s.turn.committed
	s.mu.Unlock()
	if committed {
		t.Fatal("quick pause was prematurely committed by cancelled watchdog")
	}

	if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"open the report and email it","isFinal":false}}}`)); err != nil {
		t.Fatal(err)
	}
	live2 := fastWaitEvent(t, s, EventLiveTranscript)
	if live2.ID != start.ID || live2.Text != "open the report and email it" {
		t.Fatalf("unexpected resumed partial: %+v", live2)
	}
	if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"open the report and email it","isFinal":true}}}`)); err != nil {
		t.Fatal(err)
	}
	end := fastWaitEvent(t, s, EventSpeechEnd)
	final := fastWaitEvent(t, s, EventTranscript)
	if end.ID != start.ID || !final.Final || final.Words != "open the report and email it" {
		t.Fatalf("unexpected final after quick pause: end=%+v final=%+v", end, final)
	}
}

func TestInworldLostFinalAfterPartialAndLatePartialRearm(t *testing.T) {
	t.Run("late partial after speechStopped rearms finalTranscriptWait, resolves via liveStandsIn, and drops late replay", func(t *testing.T) {
		shorten(t, &inworldStopWait, 35*time.Millisecond)
		shorten(t, &finalTranscriptWait, 60*time.Millisecond)
		var looks atomic.Int32
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true
		s.inferFn = doneAfterTab(&looks)

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"speechStopped":{}}}`)); err != nil {
			t.Fatal(err)
		}

		// Late partial arrives after speechStopped (before inworldStopWait) and
		// must rearm using finalTranscriptWait without prematurely committing.
		time.Sleep(15 * time.Millisecond)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"press Tab","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)

		// Must still be open past the old 35ms noise threshold.
		fastAssertNoEvent(t, s, 35*time.Millisecond)
		s.mu.Lock()
		committedEarly := s.turn.committed
		s.mu.Unlock()
		if committedEarly {
			t.Fatal("non-empty speech committed at noise inworldStopWait instead of finalTranscriptWait")
		}

		// When finalTranscriptWait expires, commit and liveStandsIn happen together.
		end := fastWaitEvent(t, s, EventSpeechEnd)
		if end.ID != start.ID {
			t.Fatalf("EventSpeechEnd ID = %q, want %q", end.ID, start.ID)
		}
		final := fastWaitEvent(t, s, EventTranscript)
		if !final.Final || final.ID != start.ID || final.Words != "press Tab" {
			t.Fatalf("expected liveStandsIn final transcript, got %+v", final)
		}
		if err := s.FinalizeSpeech(s.ctx, start.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		done := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(s.ctx, done.ID, done.Name, "ok", true); err != nil {
			t.Fatal(err)
		}

		// A very late expired isFinal for the same words must NOT replay.
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"Press Tab.","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		fastAssertNoEvent(t, s, 40*time.Millisecond)
		if looks.Load() != 1 {
			t.Fatalf("looks = %d, want 1", looks.Load())
		}
	})

	t.Run("unusable partial with lost final reports timeout error at finalTranscriptWait", func(t *testing.T) {
		shorten(t, &inworldStopWait, 25*time.Millisecond)
		shorten(t, &finalTranscriptWait, 55*time.Millisecond)
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"Open my","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.handleInworld([]byte(`{"result":{"speechStopped":{}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		errEv := fastWaitEvent(t, s, EventError)
		if errEv.Err == nil || !strings.Contains(errEv.Err.Error(), "timed out") {
			t.Fatalf("got %+v, want final transcription timed out error", errEv)
		}
	})

	t.Run("pause longer than noise stop threshold keeps single live ID for cumulative final", func(t *testing.T) {
		// P2 variant 1: partial "email Jane" -> speechStopped -> wait > inworldStopWait ->
		// speechStarted -> cumulative final "email Jane about lunch" must NOT duplicate "email Jane".
		shorten(t, &inworldStopWait, 25*time.Millisecond)
		shorten(t, &finalTranscriptWait, 400*time.Millisecond)
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"email Jane","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.handleInworld([]byte(`{"result":{"speechStopped":{}}}`)); err != nil {
			t.Fatal(err)
		}

		// Pause exceeds inworldStopWait (old 2s threshold) but stays under finalTranscriptWait.
		fastAssertNoEvent(t, s, 45*time.Millisecond)

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"email Jane about lunch","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		end := fastWaitEvent(t, s, EventSpeechEnd)
		final := fastWaitEvent(t, s, EventTranscript)
		if end.ID != start.ID || final.ID != start.ID || !final.Final || final.Words != "email Jane about lunch" {
			t.Fatalf("got end=%+v final=%+v, want single ID %q and words %q", end, final, start.ID, "email Jane about lunch")
		}
	})

	t.Run("pause longer than noise stop threshold followed by late old final then continuation", func(t *testing.T) {
		// P2 variant 2: partial "email Jane" -> speechStopped -> wait > inworldStopWait ->
		// speechStarted -> late old final "email Jane" -> new speech "about lunch" must NOT
		// duplicate "email Jane" or close "about lunch" early.
		shorten(t, &inworldStopWait, 25*time.Millisecond)
		shorten(t, &finalTranscriptWait, 400*time.Millisecond)
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		seg1 := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"email Jane","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.handleInworld([]byte(`{"result":{"speechStopped":{}}}`)); err != nil {
			t.Fatal(err)
		}

		// Wait past noise inworldStopWait; segment stays open on single ID.
		fastAssertNoEvent(t, s, 45*time.Millisecond)

		// User starts continuing; server emits speechStarted, then late old final "email Jane".
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"email Jane","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		end1 := fastWaitEvent(t, s, EventSpeechEnd)
		final1 := fastWaitEvent(t, s, EventTranscript)
		if end1.ID != seg1.ID || final1.ID != seg1.ID || !final1.Final || final1.Words != "email Jane" {
			t.Fatalf("unexpected seg1 finish: end=%+v final=%+v", end1, final1)
		}

		// New speech segment carries "about lunch" and remains open until its own isFinal.
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		seg2 := fastWaitEvent(t, s, EventSpeechStart)
		if !seg2.Continues || seg2.ID == seg1.ID || seg2.Words != "email Jane" {
			t.Fatalf("unexpected seg2 start: %+v", seg2)
		}
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"about","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		live2 := fastWaitEvent(t, s, EventLiveTranscript)
		if live2.ID != seg2.ID || live2.Words != "email Jane about" {
			t.Fatalf("unexpected seg2 partial: %+v", live2)
		}
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"about lunch","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		end2 := fastWaitEvent(t, s, EventSpeechEnd)
		final2 := fastWaitEvent(t, s, EventTranscript)
		if end2.ID != seg2.ID || final2.ID != seg2.ID || !final2.Final || final2.Words != "email Jane about lunch" {
			t.Fatalf("got end2=%+v final2=%+v, want words %q", end2, final2, "email Jane about lunch")
		}
	})
}

func TestInworldQuarantineAcrossVADRestartAndRelease(t *testing.T) {
	t.Run("typed replacement quarantines speechStopped + speechStarted + final and releases for fresh speech", func(t *testing.T) {
		heard := make(chan Heard, 8)
		s := newFastTestSession(t, SessionConfig{
			OnHeard: func(h Heard) { heard <- h },
		})
		s.inworld = true
		s.externalSpeech = true

		asked := make(chan string, 4)
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			asked <- d.words
			call := Event{Kind: EventToolCall, ID: "done-" + d.words, Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(call)
			return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
		}

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		oldStart := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"delete everything","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)

		// Typed turn replaces active Inworld utterance.
		if err := s.SendTextTurn(s.ctx, "open settings"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)
		if got := <-asked; got != "open settings" {
			t.Fatalf("typed turn asked %q", got)
		}
		typedCall := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)

		// Exact bug #2 sequence while typed turn is still open:
		// speechStopped -> speechStarted (VAD restart!) -> final "delete everything now".
		for _, msg := range []string{
			`{"result":{"speechStopped":{}}}`,
			`{"result":{"speechStarted":{}}}`,
			`{"result":{"transcription":{"transcript":"delete everything now","isFinal":false}}}`,
			`{"result":{"transcription":{"transcript":"delete everything now","isFinal":true}}}`,
		} {
			if err := s.handleInworld([]byte(msg)); err != nil {
				t.Fatalf("handleInworld(%s): %v", msg, err)
			}
		}

		// Nothing from the quarantined utterance may merge into "open settings".
		fastAssertNoEvent(t, s, 40*time.Millisecond)
		s.mu.Lock()
		curID, curInstr := s.turn.id, s.turn.instruction
		s.mu.Unlock()
		if curID != "" || curInstr != "open settings" {
			t.Fatalf("quarantined speech merged into typed turn: id=%q instruction=%q", curID, curInstr)
		}

		// Finish typed turn cleanly.
		if err := s.SendToolResult(s.ctx, typedCall.ID, typedCall.Name, "ok", true); err != nil {
			t.Fatal(err)
		}

		// Quarantine was released by the replaced utterance's isFinal: a fresh
		// voice request must now start and execute normally.
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		fresh := fastWaitEvent(t, s, EventSpeechStart)
		if fresh.ID == "" || fresh.ID == oldStart.ID || fresh.Continues {
			t.Fatalf("unexpected fresh start after quarantine release: %+v", fresh)
		}
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"scroll down","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		finalFresh := fastWaitEvent(t, s, EventTranscript)
		if !finalFresh.Final || finalFresh.Words != "scroll down" {
			t.Fatalf("unexpected fresh final: %+v", finalFresh)
		}
		if err := s.FinalizeSpeech(s.ctx, fresh.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		if got := <-asked; got != "scroll down" {
			t.Fatalf("fresh voice request asked %q, want scroll down", got)
		}
		freshCall := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(s.ctx, freshCall.ID, freshCall.Name, "ok", true); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("quarantine releases on bounded timeout when superseded final never arrives", func(t *testing.T) {
		shorten(t, &inworldQuarantineWait, 45*time.Millisecond)
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			call := Event{Kind: EventToolCall, ID: "done-" + d.words, Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(call)
			return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
		}

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		oldStart := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"delete everything","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)

		if err := s.SendTextTurn(s.ctx, "open settings"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)
		typedCall := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(s.ctx, typedCall.ID, typedCall.Name, "ok", true); err != nil {
			t.Fatal(err)
		}

		// VAD restart during quarantine is ignored even without isFinal.
		if err := s.handleInworld([]byte(`{"result":{"speechStopped":{}}}`)); err != nil {
			t.Fatal(err)
		}
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		fastAssertNoEvent(t, s, 15*time.Millisecond)

		// After bounded quarantine timeout, fresh speech is accepted again.
		time.Sleep(55 * time.Millisecond)
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		fresh := fastWaitEvent(t, s, EventSpeechStart)
		if fresh.ID == "" || fresh.ID == oldStart.ID || fresh.Continues {
			t.Fatalf("expected fresh start after quarantine timeout, got %+v", fresh)
		}
	})

	t.Run("stale stop watchdog timer cannot execute obsolete partial after typed turn or close", func(t *testing.T) {
		shorten(t, &inworldStopWait, 30*time.Millisecond)
		shorten(t, &finalTranscriptWait, 30*time.Millisecond)
		asked := make(chan string, 4)
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			asked <- d.words
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"delete everything","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.handleInworld([]byte(`{"result":{"speechStopped":{}}}`)); err != nil {
			t.Fatal(err)
		}

		// Replace with typed turn before watchdog fires.
		if err := s.SendTextTurn(s.ctx, "open settings"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)
		if got := <-asked; got != "open settings" {
			t.Fatalf("asked %q, want open settings", got)
		}

		// Wait past both inworldStopWait and finalTranscriptWait.
		fastAssertNoEvent(t, s, 90*time.Millisecond)
		select {
		case extra := <-asked:
			t.Fatalf("stale watchdog executed obsolete wording %q", extra)
		default:
		}
		s.mu.Lock()
		curID, curInstr := s.turn.id, s.turn.instruction
		s.mu.Unlock()
		if curID != "" || curInstr != "open settings" {
			t.Fatalf("typed turn mutated by stale timer: id=%q instr=%q", curID, curInstr)
		}

		// Shutdown with armed timers leaves no late events.
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s.closeSpeech()
		time.Sleep(50 * time.Millisecond)
	})

	t.Run("typing during empty noise does not quarantine fresh spoken stop", func(t *testing.T) {
		shorten(t, &inworldQuarantineWait, time.Minute)
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, _ decision) (responseOutput, error) {
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}

		// Background noise starts with no words yet, then user types a command.
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechStart)
		if err := s.SendTextTurn(s.ctx, "open settings"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)

		// Fresh spoken "stop" must go through immediately without waiting for any quarantine timeout.
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		stopStart := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"stop","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		end := fastWaitEvent(t, s, EventSpeechEnd)
		final := fastWaitEvent(t, s, EventTranscript)
		if end.ID != stopStart.ID || !final.Final || final.Text != "stop" {
			t.Fatalf("fresh spoken stop after noise was swallowed: end=%+v final=%+v", end, final)
		}
	})

	t.Run("exact stop phrase breaks through active quarantine without executing stale text", func(t *testing.T) {
		shorten(t, &inworldQuarantineWait, time.Minute)
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, _ decision) (responseOutput, error) {
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"delete everything","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)

		if err := s.SendTextTurn(s.ctx, "open settings"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)

		// While quarantined, stale partial is ignored, but an exact stop phrase goes through.
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"delete everything stop","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastAssertNoEvent(t, s, 20*time.Millisecond)

		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"Stop.","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		stopStart := fastWaitEvent(t, s, EventSpeechStart)
		stopEnd := fastWaitEvent(t, s, EventSpeechEnd)
		stopFinal := fastWaitEvent(t, s, EventTranscript)
		if stopEnd.ID != stopStart.ID || !stopFinal.Final || stopFinal.Text != "Stop." {
			t.Fatalf("exact stop phrase failed to break quarantine: start=%+v end=%+v final=%+v", stopStart, stopEnd, stopFinal)
		}
		if strings.Contains(stopFinal.Words, "delete everything") {
			t.Fatalf("stale wording leaked into stop transcript: %+v", stopFinal)
		}
	})

	t.Run("utterance starting during quarantine and ending after timeout processes fresh while still blocking stale wording", func(t *testing.T) {
		shorten(t, &inworldQuarantineWait, 45*time.Millisecond)
		asked := make(chan string, 4)
		s := newFastTestSession(t, SessionConfig{})
		s.inworld = true
		s.externalSpeech = true
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			asked <- d.words
			call := Event{Kind: EventToolCall, ID: "done-" + d.words, Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(call)
			return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
		}

		// Active spoken partial replaced by typed turn -> quarantine armed.
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"delete everything","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.SendTextTurn(s.ctx, "open settings"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)
		if got := <-asked; got != "open settings" {
			t.Fatalf("typed turn asked %q", got)
		}
		typedCall := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(s.ctx, typedCall.ID, typedCall.Name, "ok", true); err != nil {
			t.Fatal(err)
		}

		// Fresh utterance starts BEFORE quarantine timeout, ends AFTER timeout.
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(60 * time.Millisecond)

		// Even after timeout, stale "delete everything now" must NOT execute.
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"delete everything now","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		fastAssertNoEvent(t, s, 25*time.Millisecond)

		// Now test the clean fresh final straddling quarantine timeout:
		// re-arm quarantine with "delete everything", start fresh speech before timeout, finish after timeout.
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechStart)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"delete everything","isFinal":false}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.SendTextTurn(s.ctx, "open notes"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)
		if got := <-asked; got != "open notes" {
			t.Fatalf("second typed turn asked %q", got)
		}
		typedCall2 := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(s.ctx, typedCall2.ID, typedCall2.Name, "ok", true); err != nil {
			t.Fatal(err)
		}

		// User starts speaking "scroll down" BEFORE quarantine timeout; final arrives AFTER timeout.
		if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(60 * time.Millisecond)
		if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"scroll down","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		freshStart := fastWaitEvent(t, s, EventSpeechStart)
		freshEnd := fastWaitEvent(t, s, EventSpeechEnd)
		freshFinal := fastWaitEvent(t, s, EventTranscript)
		if freshEnd.ID != freshStart.ID || !freshFinal.Final || freshFinal.Words != "scroll down" {
			t.Fatalf("straddling fresh utterance failed: start=%+v end=%+v final=%+v", freshStart, freshEnd, freshFinal)
		}
		if err := s.FinalizeSpeech(s.ctx, freshStart.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		if got := <-asked; got != "scroll down" {
			t.Fatalf("straddling fresh utterance asked %q, want scroll down", got)
		}
		freshCall := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(s.ctx, freshCall.ID, freshCall.Name, "ok", true); err != nil {
			t.Fatal(err)
		}
	})
}

func TestInworldWatchdogAndQuarantineConcurrentRaces(t *testing.T) {
	shorten(t, &inworldStopWait, 5*time.Millisecond)
	shorten(t, &inworldQuarantineWait, 8*time.Millisecond)
	shorten(t, &finalTranscriptWait, 8*time.Millisecond)

	s := newFastTestSession(t, SessionConfig{})
	s.inworld = true
	s.externalSpeech = true
	s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, _ decision) (responseOutput, error) {
		<-ctx.Done()
		return responseOutput{}, ctx.Err()
	}

	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			select {
			case e := <-s.Events():
				if e.Kind == EventSpeechEnd {
					_ = s.FinalizeSpeech(s.ctx, e.ID, "", "")
				}
			case <-s.ctx.Done():
				return
			}
		}
	}()

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 25 {
			_ = s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`))
			if i%2 == 0 {
				_ = s.handleInworld([]byte(fmt.Sprintf(`{"result":{"transcription":{"transcript":"open item %d","isFinal":false}}}`, i)))
			}
			_ = s.handleInworld([]byte(`{"result":{"speechStopped":{}}}`))
			if i%3 == 0 {
				time.Sleep(2 * time.Millisecond)
				_ = s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`))
			}
			if i%4 != 0 {
				_ = s.handleInworld([]byte(fmt.Sprintf(`{"result":{"transcription":{"transcript":"open item %d final","isFinal":true}}}`, i)))
			} else {
				time.Sleep(7 * time.Millisecond)
			}
		}
	})
	wg.Go(func() {
		for i := range 20 {
			_ = s.SendTextTurn(s.ctx, fmt.Sprintf("typed %d", i))
			time.Sleep(3 * time.Millisecond)
		}
	})
	wg.Wait()
	_ = s.Close()
	s.closeSpeech()
	<-drainDone
}

func TestSpeechSocketDropKeepsRunningTaskAndReconnects(t *testing.T) {
	shorten(t, &asrReconnectBackoff, 10*time.Millisecond)
	t.Run("inworld drop during typed task reconnects without cancelling task", func(t *testing.T) {
		conns := make(chan *websocket.Conn, 4)
		lookStarted := make(chan struct{}, 2)
		releaseLook := make(chan struct{})
		lookCancelled := make(chan error, 2)
		var respCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/responses") {
				_, _ = io.Copy(io.Discard, r.Body)
				n := respCalls.Add(1)
				if n == 1 {
					lookStarted <- struct{}{}
					select {
					case <-r.Context().Done():
						lookCancelled <- r.Context().Err()
						return
					case <-releaseLook:
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, `data: {"type":"response.completed","response":{"id":"r%d","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done\n"}]}]}}`+"\n\n", n)
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			var cfg inworldConfigMsg
			if err := wsjson.Read(r.Context(), conn, &cfg); err != nil {
				return
			}
			conns <- conn
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := (OpenRouter{BaseURL: srv.URL + "/api/v1", HTTPClient: srv.Client()}).Connect(ctx, SessionConfig{
			APIKey:            "test-key",
			Model:             "test/model",
			LiveTranscription: true,
			STTProvider:       "inworld",
			ParseCommand:      testFastParser,
		})
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer sess.Close()
		s := sess.(*openAISession)

		conn1 := receive(t, conns)
		_ = s.SendFrame(ctx, []byte("f1"))
		if err := s.SendTextTurn(ctx, "draw a cat"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)
		<-lookStarted

		// Drop the speech socket mid-task and keep streaming audio chunks.
		conn1.CloseNow()
		if err := s.SendAudio(ctx, []byte{1, 0, 2, 0}); err != nil {
			t.Fatalf("SendAudio during reconnect failed: %v", err)
		}
		conn2 := receive(t, conns)
		defer conn2.CloseNow()

		select {
		case cerr := <-lookCancelled:
			t.Fatalf("speech socket drop cancelled running typed task: %v", cerr)
		default:
		}

		// Running typed task finishes cleanly.
		close(releaseLook)
		ev := fastWaitEvent(t, s, EventToolCall)
		if ev.Name != "done" {
			t.Fatalf("got %+v, want done", ev)
		}
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(ctx, ev.ID, ev.Name, "ok", true); err != nil {
			t.Fatal(err)
		}

		// Reconnected speech socket still delivers new spoken requests.
		if err := conn2.Write(ctx, websocket.MessageText, []byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if start.Continues {
			t.Fatalf("unexpected continuation: %+v", start)
		}
		if err := conn2.Write(ctx, websocket.MessageText, []byte(`{"result":{"transcription":{"transcript":"open terminal","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		fastWaitEvent(t, s, EventTranscript)
		if err := s.FinalizeSpeech(ctx, start.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		ev2 := fastWaitEvent(t, s, EventToolCall)
		if ev2.Name != "done" {
			t.Fatalf("post-reconnect spoken task got %+v, want done", ev2)
		}
	})

	t.Run("inworld drop during already-heard spoken task keeps task running", func(t *testing.T) {
		conns := make(chan *websocket.Conn, 4)
		lookStarted := make(chan struct{}, 2)
		releaseLook := make(chan struct{})
		lookCancelled := make(chan error, 2)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/responses") {
				_, _ = io.Copy(io.Discard, r.Body)
				lookStarted <- struct{}{}
				select {
				case <-r.Context().Done():
					lookCancelled <- r.Context().Err()
					return
				case <-releaseLook:
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done\n"}]}]}}`+"\n\n")
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			var cfg inworldConfigMsg
			if err := wsjson.Read(r.Context(), conn, &cfg); err != nil {
				return
			}
			conns <- conn
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := (OpenRouter{BaseURL: srv.URL + "/api/v1", HTTPClient: srv.Client()}).Connect(ctx, SessionConfig{
			APIKey:            "test-key",
			Model:             "test/model",
			LiveTranscription: true,
			STTProvider:       "inworld",
			ParseCommand:      testFastParser,
		})
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer sess.Close()
		s := sess.(*openAISession)

		conn1 := receive(t, conns)
		_ = s.SendFrame(ctx, []byte("f1"))
		if err := conn1.Write(ctx, websocket.MessageText, []byte(`{"result":{"speechStarted":{}}}`)); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := conn1.Write(ctx, websocket.MessageText, []byte(`{"result":{"transcription":{"transcript":"open files","isFinal":true}}}`)); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		fastWaitEvent(t, s, EventTranscript)
		if err := s.FinalizeSpeech(ctx, start.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		<-lookStarted

		conn1.CloseNow()
		conn2 := receive(t, conns)
		defer conn2.CloseNow()

		select {
		case cerr := <-lookCancelled:
			t.Fatalf("speech socket drop cancelled already-heard spoken task: %v", cerr)
		default:
		}
		close(releaseLook)
		ev := fastWaitEvent(t, s, EventToolCall)
		if ev.Name != "done" {
			t.Fatalf("got %+v, want done", ev)
		}
	})

	t.Run("openai transcription drop during typed task reconnects without cancelling task", func(t *testing.T) {
		conns := make(chan *websocket.Conn, 4)
		lookStarted := make(chan struct{}, 2)
		releaseLook := make(chan struct{})
		lookCancelled := make(chan error, 2)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/responses" {
				_, _ = io.Copy(io.Discard, r.Body)
				lookStarted <- struct{}{}
				select {
				case <-r.Context().Done():
					lookCancelled <- r.Context().Err()
					return
				case <-releaseLook:
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done\n"}]}]}}`+"\n\n")
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			var setup openAIRequest
			if err := wsjson.Read(r.Context(), conn, &setup); err != nil {
				return
			}
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(liveAck))
			if len(setup.Session.Audio.Input.VAD) > 0 && string(setup.Session.Audio.Input.VAD) != "null" {
				conns <- conn
			}
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := (OpenAI{URL: srv.URL, ResponsesURL: srv.URL + "/v1/responses"}).Connect(ctx, SessionConfig{
			APIKey:            "test-key",
			LiveTranscription: true,
			ParseCommand:      testFastParser,
		})
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer sess.Close()
		s := sess.(*openAISession)

		conn1 := receive(t, conns)
		_ = s.SendFrame(ctx, []byte("f1"))
		if err := s.SendTextTurn(ctx, "draw a cat"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)
		<-lookStarted

		conn1.CloseNow()
		conn2 := receive(t, conns)
		defer conn2.CloseNow()

		select {
		case cerr := <-lookCancelled:
			t.Fatalf("speech socket drop cancelled running OpenAI typed task: %v", cerr)
		default:
		}
		close(releaseLook)
		ev := fastWaitEvent(t, s, EventToolCall)
		if ev.Name != "done" {
			t.Fatalf("got %+v, want done", ev)
		}
	})

	t.Run("permanent speech rejection still ends session immediately", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			var cfg inworldConfigMsg
			if err := wsjson.Read(r.Context(), conn, &cfg); err != nil {
				return
			}
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"error":{"code":401,"message":"unauthorized"}}`))
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := (OpenRouter{BaseURL: srv.URL + "/api/v1", HTTPClient: srv.Client()}).Connect(ctx, SessionConfig{
			APIKey:            "test-key",
			Model:             "test/model",
			LiveTranscription: true,
			STTProvider:       "inworld",
			ParseCommand:      testFastParser,
		})
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		defer sess.Close()
		ev := fastWaitEvent(t, sess.(*openAISession), EventError)
		if _, ok := ProviderRejection("openrouter", ev.Err); !ok {
			t.Fatalf("expected permanent rejection error, got %v", ev.Err)
		}
	})
}

func TestDroppedSpeechSocketCutOffRules(t *testing.T) {
	shorten(t, &asrReconnectBackoff, 10*time.Millisecond)

	t.Run("inworld uncommitted utterance is discarded with notice and never runs", func(t *testing.T) {
		conns := make(chan *websocket.Conn, 4)
		var looks atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/responses") {
				_, _ = io.Copy(io.Discard, r.Body)
				looks.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done\n"}]}]}}`+"\n\n")
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			var cfg inworldConfigMsg
			if err := wsjson.Read(r.Context(), conn, &cfg); err != nil {
				return
			}
			conns <- conn
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := (OpenRouter{BaseURL: srv.URL + "/api/v1", HTTPClient: srv.Client()}).Connect(ctx, SessionConfig{
			APIKey: "test-key", Model: "test/model", LiveTranscription: true, STTProvider: "inworld", ParseCommand: testFastParser,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		s := sess.(*openAISession)
		conn1 := receive(t, conns)
		_ = s.SendFrame(ctx, []byte("f1"))

		_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"result":{"speechStarted":{}}}`))
		start := fastWaitEvent(t, s, EventSpeechStart)
		_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"result":{"transcription":{"transcript":"Send it to Jake","isFinal":false}}}`))
		fastWaitEvent(t, s, EventLiveTranscript)

		// Socket drops mid-sentence before speech is committed/final.
		conn1.CloseNow()
		conn2 := receive(t, conns)
		defer conn2.CloseNow()

		fastWaitEvent(t, s, EventSpeechEnd)
		tr := fastWaitEvent(t, s, EventTranscript)
		if !tr.Final || tr.Text != "" || tr.Words != "" {
			t.Fatalf("expected empty discarded transcript, got %+v", tr)
		}
		rep := fastWaitEvent(t, s, EventReply)
		if strings.TrimSpace(rep.Text) == "" {
			t.Fatalf("expected short notice reply, got %+v", rep)
		}
		if err := s.FinalizeSpeech(ctx, start.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		end := fastWaitEvent(t, s, EventTurnEnd)
		if !end.Final {
			t.Fatalf("expected final TurnEnd, got %+v", end)
		}
		if looks.Load() != 0 {
			t.Fatalf("cut-off utterance executed %d model look(s), want 0", looks.Load())
		}
	})

	t.Run("openai uncommitted utterance is discarded with notice and never runs", func(t *testing.T) {
		conns := make(chan *websocket.Conn, 4)
		var looks atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/responses" {
				_, _ = io.Copy(io.Discard, r.Body)
				looks.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done\n"}]}]}}`+"\n\n")
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			var setup openAIRequest
			if err := wsjson.Read(r.Context(), conn, &setup); err != nil {
				return
			}
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(liveAck))
			if len(setup.Session.Audio.Input.VAD) > 0 && string(setup.Session.Audio.Input.VAD) != "null" {
				conns <- conn
			}
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := (OpenAI{URL: srv.URL, ResponsesURL: srv.URL + "/v1/responses"}).Connect(ctx, SessionConfig{
			APIKey: "test-key", LiveTranscription: true, ParseCommand: testFastParser,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		s := sess.(*openAISession)
		conn1 := receive(t, conns)
		_ = s.SendFrame(ctx, []byte("f1"))

		_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"type":"input_audio_buffer.speech_started","item_id":"u1"}`))
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("u1", "Send it to Jake")

		// Drop before input_audio_buffer.committed.
		conn1.CloseNow()
		conn2 := receive(t, conns)
		defer conn2.CloseNow()

		fastWaitEvent(t, s, EventSpeechEnd)
		tr := fastWaitEvent(t, s, EventTranscript)
		if !tr.Final || tr.Text != "" || tr.Words != "" {
			t.Fatalf("expected empty discarded transcript, got %+v", tr)
		}
		rep := fastWaitEvent(t, s, EventReply)
		if strings.TrimSpace(rep.Text) == "" {
			t.Fatalf("expected short notice reply, got %+v", rep)
		}
		if err := s.FinalizeSpeech(ctx, "u1", "", ""); err != nil {
			t.Fatal(err)
		}
		end := fastWaitEvent(t, s, EventTurnEnd)
		if !end.Final {
			t.Fatalf("expected final TurnEnd, got %+v", end)
		}
		if looks.Load() != 0 {
			t.Fatalf("cut-off utterance executed %d model look(s), want 0", looks.Load())
		}
	})

	t.Run("continuation cut off keeps earlier task running with its old words", func(t *testing.T) {
		conns := make(chan *websocket.Conn, 4)
		lookStarted := make(chan struct{}, 2)
		releaseLook := make(chan struct{})
		lookCancelled := make(chan error, 2)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/responses") {
				_, _ = io.Copy(io.Discard, r.Body)
				lookStarted <- struct{}{}
				select {
				case <-r.Context().Done():
					lookCancelled <- r.Context().Err()
					return
				case <-releaseLook:
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done\n"}]}]}}`+"\n\n")
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			var cfg inworldConfigMsg
			if err := wsjson.Read(r.Context(), conn, &cfg); err != nil {
				return
			}
			conns <- conn
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := (OpenRouter{BaseURL: srv.URL + "/api/v1", HTTPClient: srv.Client()}).Connect(ctx, SessionConfig{
			APIKey: "test-key", Model: "test/model", LiveTranscription: true, STTProvider: "inworld", ParseCommand: testFastParser,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		s := sess.(*openAISession)
		conn1 := receive(t, conns)
		_ = s.SendFrame(ctx, []byte("f1"))

		// First task is heard and running.
		_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"result":{"speechStarted":{}}}`))
		seg1 := fastWaitEvent(t, s, EventSpeechStart)
		_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"result":{"transcription":{"transcript":"open settings","isFinal":true}}}`))
		fastWaitEvent(t, s, EventSpeechEnd)
		fastWaitEvent(t, s, EventTranscript)
		if err := s.FinalizeSpeech(ctx, seg1.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		<-lookStarted

		// User starts adding words to the running task, then socket drops mid-sentence.
		_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"result":{"speechStarted":{}}}`))
		seg2 := fastWaitEvent(t, s, EventSpeechStart)
		if !seg2.Continues {
			t.Fatalf("expected continuation, got %+v", seg2)
		}
		_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"result":{"transcription":{"transcript":"and turn off wifi","isFinal":false}}}`))
		fastWaitEvent(t, s, EventLiveTranscript)

		conn1.CloseNow()
		conn2 := receive(t, conns)
		defer conn2.CloseNow()

		fastWaitEvent(t, s, EventSpeechEnd)
		tr := fastWaitEvent(t, s, EventTranscript)
		if !tr.Final || tr.Text != "" || tr.Words != "open settings" {
			t.Fatalf("expected discarded continuation preserving old words, got %+v", tr)
		}
		rep := fastWaitEvent(t, s, EventReply)
		if strings.TrimSpace(rep.Text) == "" {
			t.Fatalf("expected short notice reply, got %+v", rep)
		}
		if err := s.FinalizeSpeech(ctx, seg2.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		select {
		case cerr := <-lookCancelled:
			t.Fatalf("earlier running task was cancelled: %v", cerr)
		default:
		}
		close(releaseLook)
		ev := fastWaitEvent(t, s, EventToolCall)
		if ev.Name != "done" || ev.Asked != "open settings" {
			t.Fatalf("earlier task got %+v, want done for open settings", ev)
		}
	})

	t.Run("committed openai utterance still uses live caption when final is lost", func(t *testing.T) {
		conns := make(chan *websocket.Conn, 4)
		gotBody := make(chan string, 2)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/responses" {
				b, _ := io.ReadAll(r.Body)
				gotBody <- string(b)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done\n"}]}]}}`+"\n\n")
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			var setup openAIRequest
			if err := wsjson.Read(r.Context(), conn, &setup); err != nil {
				return
			}
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(liveAck))
			if len(setup.Session.Audio.Input.VAD) > 0 && string(setup.Session.Audio.Input.VAD) != "null" {
				conns <- conn
			}
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := (OpenAI{URL: srv.URL, ResponsesURL: srv.URL + "/v1/responses"}).Connect(ctx, SessionConfig{
			APIKey: "test-key", LiveTranscription: true, ParseCommand: testFastParser,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		s := sess.(*openAISession)
		conn1 := receive(t, conns)
		_ = s.SendFrame(ctx, []byte("f1"))

		_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"type":"input_audio_buffer.speech_started","item_id":"u1"}`))
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("u1", "open calculator")
		_ = conn1.Write(ctx, websocket.MessageText, []byte(`{"type":"input_audio_buffer.committed","item_id":"u1"}`))
		fastWaitEvent(t, s, EventSpeechEnd)

		// Socket drops after commit while waiting for the final transcript.
		conn1.CloseNow()
		conn2 := receive(t, conns)
		defer conn2.CloseNow()

		tr := fastWaitEvent(t, s, EventTranscript)
		if !tr.Final || tr.Text != "open calculator" {
			t.Fatalf("committed utterance did not keep caption: %+v", tr)
		}
		if err := s.FinalizeSpeech(ctx, "u1", "", ""); err != nil {
			t.Fatal(err)
		}
		body := receive(t, gotBody)
		if !strings.Contains(body, "open calculator") {
			t.Fatalf("missing committed caption in model request: %s", body)
		}
	})
}

func TestASRReconnectGraceAndActiveTaskSurvival(t *testing.T) {
	shorten(t, &asrReconnectBackoff, 10*time.Millisecond)
	shorten(t, &asrReconnectGrace, 50*time.Millisecond)

	t.Run("idle session ends with EventError after reconnect grace", func(t *testing.T) {
		conns := make(chan *websocket.Conn, 2)
		var dialDown atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if dialDown.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			var cfg inworldConfigMsg
			if err := wsjson.Read(r.Context(), conn, &cfg); err != nil {
				return
			}
			conns <- conn
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := (OpenRouter{BaseURL: srv.URL + "/api/v1", HTTPClient: srv.Client()}).Connect(ctx, SessionConfig{
			APIKey: "test-key", Model: "test/model", LiveTranscription: true, STTProvider: "inworld", ParseCommand: testFastParser,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		s := sess.(*openAISession)
		conn1 := receive(t, conns)

		dialDown.Store(true)
		conn1.CloseNow()

		select {
		case ev := <-s.Events():
			if ev.Kind != EventError || ev.Err == nil {
				t.Fatalf("got %+v, want EventError after grace", ev)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("idle session stayed silently deaf instead of emitting EventError")
		}
	})

	t.Run("running request keeps retrying past grace then ends once idle", func(t *testing.T) {
		conns := make(chan *websocket.Conn, 2)
		lookStarted := make(chan struct{}, 2)
		releaseLook := make(chan struct{})
		var dialDown atomic.Bool
		var failedDials atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/responses") {
				_, _ = io.Copy(io.Discard, r.Body)
				lookStarted <- struct{}{}
				select {
				case <-r.Context().Done():
					return
				case <-releaseLook:
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"done\n"}]}]}}`+"\n\n")
				return
			}
			if dialDown.Load() {
				failedDials.Add(1)
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			var cfg inworldConfigMsg
			if err := wsjson.Read(r.Context(), conn, &cfg); err != nil {
				return
			}
			conns <- conn
			<-r.Context().Done()
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sess, err := (OpenRouter{BaseURL: srv.URL + "/api/v1", HTTPClient: srv.Client()}).Connect(ctx, SessionConfig{
			APIKey: "test-key", Model: "test/model", LiveTranscription: true, STTProvider: "inworld", ParseCommand: testFastParser,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()
		s := sess.(*openAISession)
		conn1 := receive(t, conns)
		_ = s.SendFrame(ctx, []byte("f1"))
		if err := s.SendTextTurn(ctx, "finish task"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)
		<-lookStarted

		dialDown.Store(true)
		conn1.CloseNow()

		// Wait well past asrReconnectGrace while the request is still running.
		time.Sleep(150 * time.Millisecond)
		if s.ctx.Err() != nil {
			t.Fatalf("session ended while request was still running: %v", s.ctx.Err())
		}
		if failedDials.Load() == 0 {
			t.Fatal("expected reconnect attempts while running")
		}

		// Complete the running request.
		close(releaseLook)
		ev := fastWaitEvent(t, s, EventToolCall)
		if ev.Name != "done" {
			t.Fatalf("got %+v, want done", ev)
		}
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(ctx, ev.ID, ev.Name, "ok", true); err != nil {
			t.Fatal(err)
		}

		// Now idle with network still down: session must emit EventError instead of staying deaf.
		select {
		case ev := <-s.Events():
			if ev.Kind != EventError || ev.Err == nil {
				t.Fatalf("got %+v, want EventError once idle", ev)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("session stayed silently deaf after running request finished")
		}
	})
}

func TestRunASRResetsStateWhenSendAudioDropsSocket(t *testing.T) {
	shorten(t, &asrReconnectBackoff, 10*time.Millisecond)
	shorten(t, &inworldStopWait, time.Hour)
	shorten(t, &finalTranscriptWait, time.Hour)

	conns := make(chan *websocket.Conn, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		var cfg inworldConfigMsg
		if err := wsjson.Read(r.Context(), conn, &cfg); err != nil {
			return
		}
		conns <- conn
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sock1, err := dialInworld(ctx, srv.URL+"/api/v1", "test-key")
	if err != nil {
		t.Fatal(err)
	}
	conn1 := receive(t, conns)

	s := newFastTestSession(t, SessionConfig{APIKey: "test-key"})
	s.ctx, s.cancel = context.WithCancel(ctx)
	t.Cleanup(s.cancel)
	s.asr = sock1
	s.inworld = true
	s.externalSpeech = true
	s.dialASR = func(dctx context.Context) (*socket, error) {
		return dialInworld(dctx, srv.URL+"/api/v1", "test-key")
	}

	// Simulate an open uncommitted utterance with an armed watchdog right as
	// SendAudio hits a write error and nils s.asr before runASR's next loop check.
	if err := s.handleInworld([]byte(`{"result":{"speechStarted":{}}}`)); err != nil {
		t.Fatal(err)
	}
	fastWaitEvent(t, s, EventSpeechStart)
	if err := s.handleInworld([]byte(`{"result":{"transcription":{"transcript":"Send it to Jake","isFinal":false}}}`)); err != nil {
		t.Fatal(err)
	}
	fastWaitEvent(t, s, EventLiveTranscript)
	if err := s.handleInworld([]byte(`{"result":{"speechStopped":{}}}`)); err != nil {
		t.Fatal(err)
	}

	conn1.CloseNow()
	_ = sock1.Close()
	if err := s.SendAudio(ctx, []byte{1, 0, 2, 0}); err != nil {
		t.Fatalf("SendAudio failed: %v", err)
	}
	s.audioMu.Lock()
	nilled := s.asr == nil
	s.audioMu.Unlock()
	if !nilled {
		t.Fatal("expected SendAudio write error to nil s.asr")
	}

	// Start runASR with s.asr already nilled by SendAudio: it must still run
	// resetDroppedASR (clearing activeID and watchdog) before reconnecting.
	go s.run()
	defer s.Close()

	conn2 := receive(t, conns)
	defer conn2.CloseNow()

	fastWaitEvent(t, s, EventSpeechEnd)
	tr := fastWaitEvent(t, s, EventTranscript)
	if !tr.Final || tr.Text != "" {
		t.Fatalf("expected discarded transcript after SendAudio drop, got %+v", tr)
	}
	s.audioMu.Lock()
	activeID := s.routerSpeech.activeID
	watchdog := s.routerSpeech.watchdog
	s.audioMu.Unlock()
	if activeID != "" || watchdog != nil {
		t.Fatalf("stale speech state left behind: activeID=%q watchdog=%v", activeID, watchdog != nil)
	}
}
