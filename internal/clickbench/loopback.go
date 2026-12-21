package clickbench

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// NewDetector speaks a small subset of Gemini Live on loopback. It exercises
// real WebSocket serialization, tool parsing and dispatch without an API key.
// Close the returned server after closing the provider session.
func NewDetector(delay time.Duration) *httptest.Server { return newDetector(false, delay) }

// NewOpenAIDetector exercises the explicit response.create path.
func NewOpenAIDetector(delay time.Duration) *httptest.Server { return newDetector(true, delay) }

type request struct {
	// Gemini
	Setup         *struct{}
	RealtimeInput struct {
		Video struct{ Data []byte }
		Text  string
	}
	// OpenAI
	Type string
	Item struct {
		Content []struct {
			Type  string
			Image string `json:"image_url"`
			Text  string
		}
	}
}

func newDetector(openAI bool, delay time.Duration) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(8 << 20)
		ctx := r.Context()
		write := func(msg any) bool { return wsjson.Write(ctx, conn, msg) == nil }
		var frame []byte
		started, count := false, 0
		for {
			var msg request
			if err := wsjson.Read(ctx, conn, &msg); err != nil {
				return
			}
			if openAI {
				switch msg.Type {
				case "session.update":
					if !write(map[string]string{"type": "session.updated"}) {
						return
					}
				case "conversation.item.create":
					for _, part := range msg.Item.Content {
						switch part.Type {
						case "input_text":
							started = part.Text != ""
						case "input_image":
							frame, err = base64.StdEncoding.DecodeString(strings.TrimPrefix(part.Image, "data:image/jpeg;base64,"))
							if err != nil {
								return
							}
						}
					}
				}
				if msg.Type != "response.create" {
					continue
				}
			} else {
				if msg.Setup != nil && !write(map[string]any{"setupComplete": struct{}{}}) {
					return
				}
				if len(msg.RealtimeInput.Video.Data) != 0 {
					frame = msg.RealtimeInput.Video.Data
				}
				if msg.RealtimeInput.Text != "" {
					started = true
				}
			}
			if !started || frame == nil {
				continue
			}
			x, y, err := Detect(frame)
			if err != nil {
				_ = conn.Close(websocket.StatusUnsupportedData, err.Error())
				return
			}
			// Delay the decision on the server side. Capture and input still
			// run at full speed, so any stale-frame bugs remain visible.
			if delay > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
			}
			count++
			id := strconv.Itoa(count)
			if openAI {
				response := map[string]any{"id": id}
				if !write(map[string]any{"type": "response.created", "response": response}) {
					return
				}
				response["status"] = "completed"
				response["output"] = []any{map[string]string{
					"type": "function_call", "status": "completed", "name": "click", "call_id": id,
					"arguments": fmt.Sprintf(`{"x":%d,"y":%d}`, x, y),
				}}
				if !write(map[string]any{"type": "response.done", "response": response}) {
					return
				}
				// Keep the last image. A premature continuation should be
				// scored as a stale click, just as it would be remotely.
			} else {
				frame = nil
				call := map[string]any{"id": id, "name": "click", "args": map[string]int{"x": x, "y": y}}
				if !write(map[string]any{"toolCall": map[string]any{"functionCalls": []any{call}}}) {
					return
				}
			}
		}
	}))
}
