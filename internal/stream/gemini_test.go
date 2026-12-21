package stream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const geminiTestKey = "test+key?/secret="

// geminiPeer is the server side of a real loopback WebSocket. The handler
// passes it to the test so all protocol checks run on the test goroutine.
type geminiPeer struct {
	*websocket.Conn
	ctx   context.Context
	t     *testing.T
	setup []byte
}

func geminiServer(t *testing.T, ack string) (Gemini, <-chan geminiPeer) {
	t.Helper()
	peers := make(chan geminiPeer, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("key") != geminiTestKey {
			t.Error("missing or malformed key")
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		c.SetReadLimit(1 << 20)
		_, setup, err := c.Read(ctx)
		if err == nil {
			err = c.Write(ctx, websocket.MessageText, []byte(ack))
		}
		if err != nil {
			c.CloseNow()
			t.Error(err)
			return
		}
		peers <- geminiPeer{c, ctx, t, setup}
		<-ctx.Done()
		c.CloseNow()
	}))
	t.Cleanup(srv.Close)
	return Gemini{URL: srv.URL}, peers
}

func (p geminiPeer) expect(want string) {
	p.t.Helper()
	_, data, err := p.Read(p.ctx)
	if err != nil {
		p.t.Fatal(err)
	}
	checkGeminiJSON(p.t, data, want)
}

func checkGeminiJSON(t *testing.T, data []byte, expected string) {
	t.Helper()
	var got, want any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("message mismatch\ngot  %s\nwant %s", data, expected)
	}
}

func (p geminiPeer) send(msg string) {
	p.t.Helper()
	if err := p.Write(p.ctx, websocket.MessageBinary, []byte(msg)); err != nil {
		p.t.Fatal(err)
	}
}

func (p geminiPeer) event(s Session, want Event) {
	p.t.Helper()
	select {
	case got, ok := <-s.Events():
		if !ok || !reflect.DeepEqual(got, want) {
			p.t.Fatalf("got %#v, want %#v", got, want)
		}
	case <-p.ctx.Done():
		p.t.Fatalf("waiting for event %v: %v", want.Kind, p.ctx.Err())
	}
}

func TestGeminiLive(t *testing.T) {
	g, peers := geminiServer(t, `{"setupComplete":{}}`)
	cfg := SessionConfig{
		APIKey:       geminiTestKey,
		SystemPrompt: "Use shortcuts",
		Tools:        []ToolDecl{{Name: "click", Description: "Click", Parameters: map[string]any{"type": "object"}}},
	}
	s, err := g.Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := <-peers
	checkGeminiJSON(t, p.setup, `{"setup":{
		"model":"models/gemini-4-live",
		"generationConfig":{"responseModalities":["AUDIO"],"thinkingConfig":{"thinkingLevel":"MINIMAL"}},
		"systemInstruction":{"parts":[{"text":"Use shortcuts"}]},
		"realtimeInputConfig":{"turnCoverage":"TURN_INCLUDES_AUDIO_ACTIVITY_AND_ALL_VIDEO"},
		"proactivity":{"proactiveVideo":true},
		"inputAudioTranscription":{}, "outputAudioTranscription":{},
		"contextWindowCompression":{"slidingWindow":{}}, "sessionResumption":{},
		"tools":[{"functionDeclarations":[{
			"name":"click","description":"Click","behavior":"NON_BLOCKING","parametersJsonSchema":{"type":"object"}
		}]}]
	}}`)
	if err := s.SendAudio(p.ctx, []byte{0, 1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"realtimeInput":{"audio":{"mimeType":"audio/pcm;rate=16000","data":"AAECAw=="}}}`)
	if err := s.SendFrame(p.ctx, []byte{0xff, 0xd8, 0xff}); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"realtimeInput":{"video":{"mimeType":"image/jpeg","data":"/9j/"}}}`)
	if err := s.SendText(p.ctx, "click"); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"realtimeInput":{"text":"click"}}`)
	if err := s.UpdateContext(p.ctx, "new binds"); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"contextUpdate":{"systemInstruction":{"parts":[{"text":"new binds"}]}}}`)
	p.send(`{"voiceActivity":{"type":"ACTIVITY_START","audioOffset":"0.1s"}}`)
	p.event(s, Event{Kind: EventSpeechStart})
	p.send(`{"serverContent":{"inputTranscription":{"text":"click"}}}`)
	p.event(s, Event{Kind: EventTranscript, Text: "click"})
	p.send(`{"voiceActivity":{"type":"ACTIVITY_END","audioOffset":"0.6s"}}`)
	p.event(s, Event{Kind: EventSpeechEnd})
	p.send(`{"toolCall":{"functionCalls":[{"name":"click","id":"a","args":{"x":2,"y":3}},{"name":"done","id":"b"}]}}`)
	p.event(s, Event{Kind: EventToolCall, ID: "a", Name: "click", MoreInBatch: true, Args: json.RawMessage(`{"x":2,"y":3}`)})
	p.event(s, Event{Kind: EventToolCall, ID: "b", Name: "done", Args: json.RawMessage(`{}`)})
	if err := s.SendToolResult(p.ctx, "a", "click", "ok", true); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"toolResponse":{"functionResponses":[{"id":"a","name":"click","response":{"result":"ok"},"scheduling":"SILENT"}]}}`)
	p.send(`{"toolCallCancellation":{"ids":["b"]}}`)
	p.event(s, Event{Kind: EventToolCancel, IDs: []string{"b"}})
	p.send(`{"serverContent":{"modelTurn":{"parts":[{"thought":true,"text":"ignored"},{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"AQI="}}]},"outputTranscription":{"text":"ok"},"turnComplete":true}}`)
	p.event(s, Event{Kind: EventReply, Text: "ok"})
	p.event(s, Event{Kind: EventTurnEnd})
	p.send(`{"serverContent":{"interrupted":true}}`)
	p.event(s, Event{Kind: EventToolCancel})
	if err := s.SendToolResult(p.ctx, "c", "browser", "elements", false); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"toolResponse":{"functionResponses":[{"id":"c","name":"browser","response":{"result":"elements"},"scheduling":"WHEN_IDLE"}]}}`)
}

func TestGeminiResumeAfterGoAway(t *testing.T) {
	g, peers := geminiServer(t, `{"setupComplete":{}}`)
	cfg := SessionConfig{APIKey: geminiTestKey}
	s, err := g.Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := <-peers
	p.send(`{"sessionResumptionUpdate":{"resumable":true,"newHandle":"one"}}`)
	p.event(s, Event{Kind: EventResume, ResumeHandle: "one"})
	p.send(`{"sessionResumptionUpdate":{"resumable":false}}`)
	p.event(s, Event{Kind: EventResume})
	p.send(`{"sessionResumptionUpdate":{"resumable":true,"newHandle":"two"}}`)
	p.event(s, Event{Kind: EventResume, ResumeHandle: "two"})
	p.send(`{"goAway":{"timeLeft":"5s"}}`)
	p.event(s, Event{Kind: EventGoAway, ResumeHandle: "two"})
	s.Close()
	cfg.ResumeHandle = "two"
	next, err := g.Connect(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	p = <-peers
	if !strings.Contains(string(p.setup), `"sessionResumption":{"handle":"two"}`) {
		t.Fatalf("missing handle in %s", p.setup)
	}
}

func TestGeminiPTTWithVoiceAndThinking(t *testing.T) {
	g, peers := geminiServer(t, `{"setupComplete":{}}`)
	s, err := g.Connect(t.Context(), SessionConfig{APIKey: geminiTestKey, Model: "models/gemini-4-live", ManualPTT: true, VoiceReply: true, Thinking: "low"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := <-peers
	for _, want := range []string{`"model":"models/gemini-4-live"`, `"thinkingLevel":"LOW"`, `"automaticActivityDetection":{"disabled":true}`} {
		if !strings.Contains(string(p.setup), want) {
			t.Fatalf("missing %s in %s", want, p.setup)
		}
	}
	if err := s.StartTurn(p.ctx); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"realtimeInput":{"activityStart":{}}}`)
	if err := s.EndTurn(p.ctx); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"realtimeInput":{"activityEnd":{}}}`)
	if err := s.SendText(p.ctx, "type"); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"clientContent":{"turns":[{"role":"user","parts":[{"text":"type"}]}],"turnComplete":true}}`)
	if err := s.SendToolResult(p.ctx, "a", "click", "ok", true); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"toolResponse":{"functionResponses":[{"id":"a","name":"click","response":{"result":"ok"}}]}}`)
	p.send(`{"serverContent":{"turnComplete":true,"interactionStatus":"IN_PROGRESS"}}`)
	p.send(`{"serverContent":{"modelTurn":{"parts":[{"text":"answer"},{"inlineData":{"mimeType":"audio/pcm;rate=24000","data":"AQI="}}]}}}`)
	p.event(s, Event{Kind: EventReply, Text: "answer"})
	p.event(s, Event{Kind: EventAudioOut, Audio: []byte{1, 2}})
	p.send(`{"serverContent":{"turnComplete":true,"interactionStatus":"IDLE"}}`)
	p.event(s, Event{Kind: EventTurnEnd})
}

func TestGeminiBadSetup(t *testing.T) {
	for _, msg := range []string{`{"error":{"code":401,"message":"bad test+key?/secret="}}`, `{"serverContent":{}}`, `null`, `garbage`} {
		g, _ := geminiServer(t, msg)
		if s, err := g.Connect(t.Context(), SessionConfig{APIKey: geminiTestKey}); s != nil || err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("invalid setup returned session %v, error %v", s, err)
		}
	}
}

func TestGeminiFrameRate(t *testing.T) {
	for _, tc := range []struct {
		provider    string
		input, want float64
	}{{"gemini", 0, 1}, {"gemini", 5, 1}, {"gemini", 0.5, 0.5}, {"openai", 5, 5}} {
		if got := FrameRate(tc.provider, tc.input); got != tc.want {
			t.Errorf("FrameRate(%q, %g) = %g, want %g", tc.provider, tc.input, got, tc.want)
		}
	}
}

func TestGeminiSilentFollowUp(t *testing.T) {
	g, peers := geminiServer(t, `{"setupComplete":{}}`)
	s, err := g.Connect(t.Context(), SessionConfig{APIKey: geminiTestKey, Tools: Tools(), SystemPrompt: "original"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p := <-peers
	if !strings.Contains(string(p.setup), "Use the reply tool") {
		t.Fatal("missing instruction to keep the audio-only model silent")
	}
	if err := s.UpdateContext(p.ctx, "changed"); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"contextUpdate":{"systemInstruction":{"parts":[{"text":"changed\nStay silent. Use the reply tool for messages to the user."}]}}}`)
	if err := s.StartTurn(p.ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.SendAudio(p.ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SendAudio(p.ctx, []byte{1}); err == nil {
		t.Fatal("accepted partial PCM")
	}
	if err := s.SendAudio(p.ctx, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"realtimeInput":{"audio":{"mimeType":"audio/pcm;rate=16000","data":"AQI="}}}`)
	if err := s.EndTurn(p.ctx); err != nil {
		t.Fatal(err)
	}
	p.expect(`{"realtimeInput":{"audioStreamEnd":true}}`)
}

func TestGeminiRejectsBadEvents(t *testing.T) {
	for _, msg := range []string{
		`{"toolCall":{"functionCalls":[{"name":"click","args":{"x":12,"y":45}}]}}`,
		`{"error":{"code":403,"message":"rejected test+key?/secret="}}`,
		`{"serverContent":`,
	} {
		g, peers := geminiServer(t, `{"setupComplete":{}}`)
		s, err := g.Connect(t.Context(), SessionConfig{APIKey: geminiTestKey})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		p := <-peers
		p.send(msg)
		select {
		case e := <-s.Events():
			if e.Kind != EventError || e.Err == nil || strings.Contains(e.Err.Error(), "secret") {
				t.Fatalf("expected sanitized protocol error, got %#v", e)
			}
		case <-p.ctx.Done():
			t.Fatal("no error received")
		}
	}
}
