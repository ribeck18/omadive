package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	defaultInworldBaseURL = "https://openrouter.ai/api/v1"
	inworldRealtimeModel  = "inworld/inworld-stt-1.5-realtime"
	inworldConfigModelID  = "inworld/inworld-stt-1.5"
	inworldAudioEncoding  = "LINEAR16"
	inworldSampleRateHz   = 16000
	inworldChannels       = 1
)

var (
	// Tunable in tests.
	// inworldStopWait bounds how long an open Inworld segment waits after
	// speechStopped before discarding noise or falling back on partial speech.
	inworldStopWait = 2 * time.Second
	// inworldQuarantineWait bounds how long a typed-replaced Inworld cumulative
	// utterance stays quarantined if its isFinal frame never arrives.
	inworldQuarantineWait = 5 * time.Second
)

type inworldConfigMsg struct {
	TranscribeConfig inworldTranscribeConfig `json:"transcribeConfig"`
}

type inworldTranscribeConfig struct {
	ModelID          string `json:"modelId"`
	AudioEncoding    string `json:"audioEncoding"`
	SampleRateHertz  int    `json:"sampleRateHertz"`
	NumberOfChannels int    `json:"numberOfChannels"`
}

type inworldAudioMsg struct {
	AudioChunk inworldAudioChunk `json:"audioChunk"`
}

type inworldAudioChunk struct {
	Content []byte `json:"content"`
}

type inworldResponse struct {
	Result *inworldResult  `json:"result"`
	Error  json.RawMessage `json:"error"`
}

type inworldResult struct {
	SpeechStarted json.RawMessage       `json:"speechStarted"`
	SpeechStopped json.RawMessage       `json:"speechStopped"`
	Transcription *inworldTranscription `json:"transcription"`
}

type inworldTranscription struct {
	Transcript string `json:"transcript"`
	IsFinal    bool   `json:"isFinal"`
}

type inworldError struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
}

func (e inworldError) Error() string {
	code := strings.Trim(strings.TrimSpace(string(e.Code)), `"`)
	msg := strings.TrimSpace(e.Message)
	switch {
	case code != "" && msg != "":
		return fmt.Sprintf("Inworld transcription %s: %s", code, msg)
	case msg != "":
		return fmt.Sprintf("Inworld transcription: %s", msg)
	case code != "":
		return fmt.Sprintf("Inworld transcription %s", code)
	default:
		return "Inworld transcription error"
	}
}

func parseInworldError(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var obj inworldError
	if json.Unmarshal(trimmed, &obj) == nil && (len(bytes.TrimSpace(obj.Code)) > 0 || strings.TrimSpace(obj.Message) != "") {
		return obj
	}
	var msg string
	if json.Unmarshal(trimmed, &msg) == nil && strings.TrimSpace(msg) != "" {
		return inworldError{Message: msg}
	}
	return inworldError{Message: string(trimmed)}
}

func inworldFlagPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte("false"))
}

// inworldEndpoint derives the OpenRouter Inworld STT-1.5 realtime WebSocket URL
// from baseURL. An empty baseURL uses https://openrouter.ai/api/v1. Invalid
// custom URLs fail explicitly instead of silently sending audio elsewhere.
func inworldEndpoint(baseURL string) (string, error) {
	raw := strings.TrimSpace(baseURL)
	if raw == "" {
		raw = defaultInworldBaseURL
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", errors.New("invalid Inworld transcription endpoint")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "wss", "ws":
		u.Scheme = strings.ToLower(u.Scheme)
	default:
		return "", errors.New("invalid Inworld transcription endpoint scheme")
	}
	p := strings.TrimRight(u.Path, "/")
	switch {
	case strings.HasSuffix(p, "/api/alpha/realtime"), strings.HasSuffix(p, "/realtime"):
		u.Path = p
	case strings.HasSuffix(p, "/api/v1"):
		u.Path = strings.TrimSuffix(p, "/api/v1") + "/api/alpha/realtime"
	case strings.HasSuffix(p, "/v1"):
		u.Path = strings.TrimSuffix(p, "/v1") + "/api/alpha/realtime"
	default:
		u.Path = p + "/api/alpha/realtime"
	}
	q := u.Query()
	if q.Get("model") == "" {
		q.Set("model", inworldRealtimeModel)
	}
	u.RawQuery = q.Encode()
	u.Fragment = ""
	return u.String(), nil
}

// dialInworld opens the OpenRouter Inworld STT-1.5 realtime WebSocket using
// only the OpenRouter Bearer key and sends the initial transcribeConfig frame.
func dialInworld(ctx context.Context, baseURL, key string) (*socket, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, errors.New("missing OpenRouter API key")
	}
	endpoint, err := inworldEndpoint(baseURL)
	if err != nil {
		return nil, err
	}
	sock, err := dial(ctx, endpoint, http.Header{"Authorization": {"Bearer " + key}})
	if err != nil {
		return nil, redactKey(err, key)
	}
	setup, done := context.WithTimeout(ctx, 10*time.Second)
	defer done()
	cfg := inworldConfigMsg{
		TranscribeConfig: inworldTranscribeConfig{
			ModelID:          inworldConfigModelID,
			AudioEncoding:    inworldAudioEncoding,
			SampleRateHertz:  inworldSampleRateHz,
			NumberOfChannels: inworldChannels,
		},
	}
	if err := sock.send(setup, cfg); err != nil {
		sock.Close()
		return nil, redactKey(err, key)
	}
	return sock, nil
}

// sendInworld streams one 16 kHz mono PCM16 chunk over an open Inworld socket.
func sendInworld(ctx context.Context, sock *socket, pcm []byte) error {
	if len(pcm)%2 != 0 {
		return errors.New("incomplete PCM16 sample")
	}
	if len(pcm) == 0 || sock == nil {
		return nil
	}
	return sock.send(ctx, inworldAudioMsg{
		AudioChunk: inworldAudioChunk{Content: pcm},
	})
}

// handleInworld processes one JSON message from the Inworld STT-1.5 WebSocket
// using the session's shared turn, correction, and fast-loop state.
func (s *openAISession) handleInworld(b []byte) error {
	var msg inworldResponse
	if err := json.Unmarshal(b, &msg); err != nil {
		return err
	}
	if err := parseInworldError(msg.Error); err != nil {
		return err
	}
	if msg.Result == nil {
		return nil
	}
	if inworldFlagPresent(msg.Result.SpeechStarted) {
		if err := s.routerSpeechStart(true); err != nil {
			return err
		}
	}
	if inworldFlagPresent(msg.Result.SpeechStopped) {
		if err := s.routerSpeechStopped(); err != nil {
			return err
		}
	}
	if tr := msg.Result.Transcription; tr != nil {
		if tr.IsFinal {
			return s.routerSpeechFinal(tr.Transcript, true)
		}
		return s.routerSpeechPartial(tr.Transcript, true)
	}
	return nil
}
