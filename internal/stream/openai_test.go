package stream

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Inspect requests as received by a real WebSocket peer, including order.
type openAIRequest struct {
	Type    string
	Session struct {
		Type, Instructions string
		Modalities         []string `json:"output_modalities"`
		Audio              struct {
			Input struct {
				Format struct {
					Type string
					Rate int
				}
				VAD           json.RawMessage `json:"turn_detection"`
				Transcription struct{ Model, Delay string }
			}
			Output struct{ Format struct{ Rate int } }
		}
		Reasoning struct{ Effort string }
		Tools     []struct {
			Type string
			ToolDecl
		}
	}
	Audio []byte
	Item  struct {
		ID, Type, Role, Output string
		CallID                 string `json:"call_id"`
		Content                []struct {
			Type, Text string
			ImageURL   string `json:"image_url"`
		}
	}
	ItemID       string `json:"item_id"`
	AudioEnd     *int64 `json:"audio_end_ms"`
	ContentIndex *int   `json:"content_index"`
	Response     struct {
		Metadata            map[string]string
		Modalities          []string `json:"output_modalities"`
		ToolChoice          string   `json:"tool_choice"`
		Conversation, Input json.RawMessage
		Tools, Instructions json.RawMessage
	}
}

type openAIPeer struct {
	t    *testing.T
	ctx  context.Context
	conn *websocket.Conn
	Session
	setup openAIRequest
	live  <-chan *openAIPeer
}

func connectOpenAITest(t *testing.T, cfg SessionConfig, ack string) (*openAIPeer, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	cfg.APIKey = "test-key"
	model := cfg.Model
	if model == "" {
		model = "gpt-realtime"
	}
	ready := make(chan *openAIPeer, 1)
	live := make(chan *openAIPeer, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		transcription := r.URL.Query().Get("intent") == "transcription"
		validModel := r.URL.Query().Get("model") == model
		if transcription {
			validModel = cfg.LiveTranscription && !r.URL.Query().Has("model")
		}
		if r.Header.Get("Authorization") != "Bearer test-key" || !validModel || r.Header.Get("OpenAI-Beta") != "" {
			t.Error("incorrect WebSocket headers or model")
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		p := &openAIPeer{t: t, ctx: ctx, conn: conn, live: live}
		if transcription {
			live <- p
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.created"}`)); err != nil {
			t.Error(err)
		}
		if err := wsjson.Read(ctx, conn, &p.setup); err != nil {
			t.Error(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(ack)); err != nil {
			t.Error(err)
		}
		ready <- p
	}))
	t.Cleanup(server.Close)
	s, err := (OpenAI{URL: server.URL}).Connect(ctx, cfg)
	select {
	case p := <-ready:
		t.Cleanup(func() { p.conn.CloseNow() })
		if s != nil {
			t.Cleanup(func() { s.Close() })
		}
		p.Session = s
		return p, err
	case <-ctx.Done():
		t.Fatal("setup timed out", err)
		return nil, err
	}
}

func newOpenAIPeer(t *testing.T, cfg SessionConfig) *openAIPeer {
	t.Helper()
	p, err := connectOpenAITest(t, cfg, `{"type":"session.updated"}`)
	if err != nil {
		t.Fatal(err)
	}
	if p.setup.Type != "session.update" || p.setup.Session.Type != "realtime" {
		t.Fatalf("unexpected setup %+v", p.setup)
	}
	return p
}

func (p *openAIPeer) send(msg string) {
	p.t.Helper()
	p.must(p.conn.Write(p.ctx, websocket.MessageText, []byte(msg)))
}

func (p *openAIPeer) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatal(err)
	}
}

func (p *openAIPeer) read(kind string) openAIRequest {
	p.t.Helper()
	var v openAIRequest
	p.must(wsjson.Read(p.ctx, p.conn, &v))
	if v.Type != kind {
		p.t.Fatalf("expected %s, got %s", kind, v.Type)
	}
	return v
}

func (p *openAIPeer) event(kind EventKind) Event {
	p.t.Helper()
	select {
	case e := <-p.Events():
		if e.Kind != kind {
			p.t.Fatalf("expected event kind %d, got %+v", kind, e)
		}
		return e
	case <-p.ctx.Done():
		p.t.Fatalf("timed out waiting for event kind %d", kind)
		return Event{}
	}
}

func checkOpenAIVAD(t *testing.T, raw []byte) {
	t.Helper()
	var v struct {
		Type      string
		Create    bool `json:"create_response"`
		Interrupt bool `json:"interrupt_response"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.Type != "server_vad" || !v.Create || !v.Interrupt {
		t.Fatalf("unexpected VAD settings %s", raw)
	}
}

func TestOpenAIStreaming(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{
		SystemPrompt: "desktop", Tools: []ToolDecl{{Name: "click", Parameters: map[string]any{"type": "object"}}},
	})
	ctx := p.ctx
	setup := p.setup.Session
	if setup.Instructions != "desktop" || !slices.Equal(setup.Modalities, []string{"text"}) || setup.Reasoning.Effort != "" {
		t.Fatalf("unexpected setup %+v", setup)
	}
	if len(setup.Tools) != 1 || setup.Tools[0].Type != "function" || setup.Tools[0].Name != "click" || setup.Tools[0].Parameters["type"] != "object" {
		t.Fatalf("unexpected tools %+v", setup.Tools)
	}
	input := setup.Audio.Input
	if input.Format.Type != "audio/pcm" || input.Format.Rate != 24000 || input.Transcription.Model == "" {
		t.Fatalf("unexpected audio %+v", input)
	}
	checkOpenAIVAD(t, input.VAD)
	p.must(p.SendAudio(ctx, make([]byte, 640)))
	if got := len(p.read("input_audio_buffer.append").Audio); got != 960 {
		t.Fatalf("resampled %d bytes, want 960", got)
	}
	if err := p.SendAudio(ctx, []byte{0}); err == nil {
		t.Fatal("accepted truncated PCM16")
	}
	p.must(p.SendFrame(ctx, []byte{0xff, 0xd8, 0xff}))
	first := p.read("conversation.item.create").Item
	if first.Type != "message" || first.Role != "user" || first.ID == "" || len(first.Content) != 1 || first.Content[0].Type != "input_image" || first.Content[0].ImageURL != "data:image/jpeg;base64,/9j/" {
		t.Fatalf("unexpected image %+v", first)
	}
	p.must(p.SendText(ctx, "click twice"))
	item := p.read("conversation.item.create").Item
	if item.Role != "user" || item.Content[0].Type != "input_text" || item.Content[0].Text != "click twice" {
		t.Fatalf("unexpected text %+v", item)
	}
	p.read("response.create")
	p.send(`{"type":"response.created","response":{"id":"r1"}}`)
	p.send(`{"type":"response.function_call_arguments.done","name":"click","call_id":"a","arguments":"{\"x\":1}"}`)
	p.send(`{"type":"response.done","response":{"id":"r1","status":"completed","output":[
		{"type":"function_call","status":"completed","name":"click","call_id":"a","arguments":"{\"x\":1}"},
		{"type":"function_call","status":"completed","name":"click","call_id":"b","arguments":"{\"x\":2}"}
	]}}`)
	for _, id := range []string{"a", "b"} {
		call := p.event(EventToolCall)
		if call.ID != id || call.Name != "click" || !json.Valid(call.Args) || call.MoreInBatch != (id == "a") {
			t.Fatalf("unexpected call %+v", call)
		}
		p.must(p.SendToolResult(ctx, id, "click", "ok", true))
		output := p.read("conversation.item.create").Item
		if output.Type != "function_call_output" || output.CallID != id || output.Output != "ok" {
			t.Fatalf("unexpected tool output %+v", output)
		}
		p.must(p.SendFrame(ctx, []byte{1}))
		p.read("conversation.item.create")
		if id == "b" {
			if got := p.read("conversation.item.delete").ItemID; got != first.ID {
				t.Fatalf("deleted %q, expected first image %q", got, first.ID)
			}
		}
		p.must(p.Session.(Continuer).Continue(ctx))
	}
	p.event(EventTurnEnd)
	p.read("response.create")
	p.must(p.Session.(Continuer).Continue(ctx))
	p.must(p.UpdateContext(ctx, "new bindings"))
	if got := p.read("session.update").Session; got.Type != "realtime" || got.Instructions != "new bindings" {
		t.Fatalf("unexpected context update %+v", got)
	}
	p.send(`{"type":"response.output_text.delta","delta":"Done"}`)
	if e := p.event(EventReply); e.Text != "Done" {
		t.Fatalf("unexpected text %+v", e)
	}
}

func TestOpenAIVoiceInterruption(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{VoiceReply: true})
	p.send(`{"type":"response.created","response":{"id":"speaking"}}`)
	p.must(wsjson.Write(p.ctx, p.conn, map[string]any{
		"type": "response.output_audio.delta", "item_id": "assistant", "delta": make([]byte, 48000),
	}))
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"user"}`)
	p.send(`{"type":"response.output_audio.delta","item_id":"assistant","delta":"AQI="}`)
	p.send(`{"type":"response.done","response":{"id":"speaking","status":"cancelled"}}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"user"}`)
	p.event(EventAudioOut)
	p.event(EventSpeechStart)
	msg := p.read("conversation.item.truncate")
	if msg.ItemID != "assistant" || msg.AudioEnd == nil || *msg.AudioEnd < 0 || *msg.AudioEnd >= 1000 ||
		msg.ContentIndex == nil || *msg.ContentIndex != 0 {
		t.Fatalf("invalid playback truncation %+v", msg)
	}
	p.event(EventSpeechEnd) // the late audio packet was discarded
}

func TestOpenAIPlaybackCountsOnlyAudibleSamples(t *testing.T) {
	now := time.Now()
	var p openAIPlayback
	p.queue("a", 2400, now)
	p.queue("a", 2400, now.Add(time.Second))
	if id, ms := p.interrupt(now.Add(1050 * time.Millisecond)); id != "a" || ms != 150 {
		t.Fatalf("interrupted %q at %dms, want a at 150ms", id, ms)
	}
	p.queue("b", 2400, now)
	if id, _ := p.interrupt(now.Add(200 * time.Millisecond)); id != "" {
		t.Fatal("truncated an already played message")
	}
	p.queue("c", 2400, now)
	p.queue("d", 2400, now)
	if id, ms := p.interrupt(now.Add(20 * time.Millisecond)); id != "d" || ms != 0 {
		t.Fatalf("played estimate underflow for queued item %q at %dms", id, ms)
	}
}

func TestOpenAIManualPTTAndFollowUp(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{Model: "gpt-realtime-2.1", ManualPTT: true, VoiceReply: true})
	ctx := p.ctx
	s := p.setup.Session
	if !slices.Equal(s.Modalities, []string{"audio"}) || s.Audio.Output.Format.Rate != 24000 || string(s.Audio.Input.VAD) != "null" || s.Reasoning.Effort != "minimal" {
		t.Fatalf("unexpected audio setup %+v", s)
	}
	p.must(p.StartTurn(ctx))
	p.read("input_audio_buffer.clear")
	p.must(p.SendAudio(ctx, make([]byte, 640)))
	p.must(p.EndTurn(ctx))
	n := len(p.read("input_audio_buffer.append").Audio) + len(p.read("input_audio_buffer.append").Audio)
	if n != 4800 {
		t.Fatalf("short press uploaded %d bytes", n)
	}
	p.read("input_audio_buffer.commit")
	p.read("response.create")
	checkOpenAIVAD(t, p.read("session.update").Session.Audio.Input.VAD)
	p.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"q","delta":"Go"}`)
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"q","transcript":"Go now"}`)
	if e := p.event(EventTranscript); e.ID != "q" || e.Text != "Go" || e.Final {
		t.Fatalf("unexpected partial %+v", e)
	}
	if e := p.event(EventTranscript); e.ID != "q" || e.Text != "Go now" || !e.Final {
		t.Fatalf("unexpected final %+v", e)
	}
	p.send(`{"type":"response.output_audio.delta","delta":"AQI="}`)
	p.send(`{"type":"response.output_audio_transcript.delta","delta":"Okay"}`)
	if e := p.event(EventAudioOut); !bytes.Equal(e.Audio, []byte{1, 2}) {
		t.Fatalf("unexpected audio %+v", e)
	}
	if e := p.event(EventReply); e.Text != "Okay" {
		t.Fatalf("unexpected reply %+v", e)
	}
	p.must(p.StartTurn(ctx))
	p.read("response.cancel")
	if got := string(p.read("session.update").Session.Audio.Input.VAD); got != "null" {
		t.Fatalf("VAD not disabled on press: %s", got)
	}
	p.read("input_audio_buffer.clear")
	p.must(p.EndTurn(ctx)) // no audio, no empty commit
	checkOpenAIVAD(t, p.read("session.update").Session.Audio.Input.VAD)
}

func TestOpenAICancelAndReplace(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{})
	ctx := p.ctx
	p.must(p.SendText(ctx, "first"))
	p.read("conversation.item.create")
	p.read("response.create")
	p.must(p.SendText(ctx, "replacement"))
	p.read("response.cancel")
	p.read("conversation.item.create")
	p.must(p.UpdateContext(ctx, "bindings"))
	p.read("session.update") // replacement has to wait for response.done
	p.send(`{"type":"response.function_call_arguments.done","call_id":"old","name":"click","arguments":"{}"}`)
	p.send(`{"type":"response.done","response":{"id":"old","status":"cancelled","output":[{"type":"function_call","call_id":"old","name":"click","arguments":"{}"}]}}`)
	p.read("response.create")
	p.send(`{"type":"response.done","response":{"id":"new","status":"completed","output":[{"type":"function_call","call_id":"new","name":"key","arguments":"{}"}]}}`)
	if e := p.event(EventToolCall); e.ID != "new" {
		t.Fatalf("cancelled tool leaked %+v", e)
	}
	p.event(EventTurnEnd)
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"q"}`)
	if e := p.event(EventSpeechStart); e.ID != "q" {
		t.Fatalf("unexpected speech start %+v", e)
	}
	p.must(p.SendToolResult(ctx, "new", "key", "stale", false))
	p.must(p.Session.(Continuer).Continue(ctx))
	p.must(p.UpdateContext(ctx, "bindings"))
	p.read("session.update") // neither stale result nor continuation sent
	p.send(`{"type":"input_audio_buffer.speech_stopped","item_id":"q"}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"q"}`)
	if e := p.event(EventSpeechEnd); e.ID != "q" {
		t.Fatalf("unexpected speech end %+v", e)
	}
	p.send(`{"type":"response.created","response":{"id":"after"}}`)
	p.send(`{"type":"response.done","response":{"id":"after","status":"completed","output":[{"type":"function_call","call_id":"next","name":"click","arguments":"{}"}]}}`)
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"q","transcript":"click"}`)
	if e := p.event(EventToolCall); e.ID != "next" {
		t.Fatalf("unexpected tool following VAD %+v", e)
	}
	p.event(EventTurnEnd)
	if e := p.event(EventTranscript); e.ID != "q" || !e.Final {
		t.Fatalf("unexpected final transcript %+v", e)
	}
}

func TestOpenAIErrors(t *testing.T) {
	if _, err := (OpenAI{}).Connect(t.Context(), SessionConfig{}); err == nil {
		t.Fatal("accepted empty key")
	}
	bad := `{"type":"error","error":{"code":"invalid_request_error","message":"rejected test-key"}}`
	_, err := connectOpenAITest(t, SessionConfig{}, bad)
	if err == nil || strings.Contains(err.Error(), "test-key") || !strings.Contains(err.Error(), "invalid_request_error") {
		t.Fatalf("expected redacted setup failure, got %v", err)
	}
	p := newOpenAIPeer(t, SessionConfig{})
	p.send(`{"type":"response.done","response":{"id":"r","status":"failed","status_details":{"error":{"code":"server_error","message":"bad test-key"}}}}`)
	if e := p.event(EventError); e.Err == nil || strings.Contains(e.Err.Error(), "test-key") || !strings.Contains(e.Err.Error(), "server_error") {
		t.Fatalf("unexpected response error %+v", e)
	}
}

func TestOpenAIResampleAcrossOddChunks(t *testing.T) {
	samples := func(data ...int16) []byte {
		var buf []byte
		for _, v := range data {
			buf = binary.LittleEndian.AppendUint16(buf, uint16(v))
		}
		return buf
	}
	src := samples(-6, -3, 0, 3, 6, 9)
	want := samples(-6, -5, -3, -1, 1, 3, 5, 7, 9)
	for cut := 0; cut <= len(src); cut += 2 {
		var p pcm24
		got := append(p.resample(src[:cut]), p.resample(src[cut:])...)
		if !bytes.Equal(got, want) {
			t.Fatalf("split at byte %d: got %x want %x", cut, got, want)
		}
	}
}

func TestOpenAINeverDispatchesFailedOrDuplicateCalls(t *testing.T) {
	const item = `{"type":"function_call","name":"click","call_id":"id","arguments":"{}"}`
	for _, tc := range []struct {
		name, payload string
		want          EventKind
	}{
		{"cancelled", `{"status":"cancelled","output":[` + item + `]}`, EventToolCancel},
		{"incomplete", `{"status":"incomplete","output":[` + item + `]}`, EventError},
		{"malformed", `{"status":"completed","output":[` + item + `,` + item + `]}`, EventError},
		{"partial item", `{"status":"completed","output":[{"type":"function_call","status":"incomplete","call_id":"id","name":"click","arguments":"{}"}]}`, EventTurnEnd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newOpenAIPeer(t, SessionConfig{})
			p.send(`{"type":"response.output_item.done","item":` + item + `}`)
			p.send(`{"type":"response.done","response":` + tc.payload + `}`)
			p.event(tc.want)
		})
	}
}

func TestOpenAIConcurrentMediaDuringToolCall(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{})
	ctx := p.ctx
	const done = `{"type":"response.done","response":{"id":"r1","status":"completed","output":[
		{"type":"function_call","call_id":"id","name":"key","arguments":"{}"}]}}`
	p.send(done)
	p.event(EventToolCall)
	p.event(EventTurnEnd)
	p.send(done) // replay mustn't arm a second call
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","transcript":"hello"}`)
	p.event(EventTranscript)

	const chunks = 16
	errs := make(chan error, 3)
	go func() {
		for range chunks {
			if err := p.SendAudio(ctx, make([]byte, 640)); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}()
	go func() {
		for range chunks {
			if err := p.SendFrame(ctx, []byte{0xff, 0xd8, 0xff}); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}()
	go func() { errs <- p.SendToolResult(ctx, "id", "key", "ok", false) }()
	var frames, audio, deletes, results, responses int
	for range 3 * chunks {
		var req openAIRequest
		p.must(wsjson.Read(ctx, p.conn, &req))
		switch req.Type {
		case "conversation.item.create":
			if req.Item.Type == "function_call_output" {
				results++
			} else {
				frames++
			}
		case "conversation.item.delete":
			deletes++
		case "response.create":
			if results != 1 {
				t.Fatal("response requested before result")
			}
			responses++
		case "input_audio_buffer.append":
			audio++
		default:
			t.Fatalf("unexpected %s", req.Type)
		}
	}
	for range 3 {
		p.must(<-errs)
	}
	if frames != chunks || audio != chunks || deletes != chunks-2 || results != 1 || responses != 1 {
		t.Fatalf("frames=%d audio=%d deletes=%d results=%d responses=%d", frames, audio, deletes, results, responses)
	}
}
