package stream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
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
