package clickbench

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// NewOpenAIDetector returns a Responses API endpoint using only the most
// recent image. A premature continuation shows up as a stale click.
func NewOpenAIDetector(delay time.Duration) *httptest.Server {
	var calls atomic.Uint64
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []struct {
				Content []struct {
					Image string `json:"image_url"`
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		var image string
		for _, item := range req.Input {
			for _, part := range item.Content {
				if part.Image != "" {
					image = part.Image
				}
			}
		}
		frame, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(image, "data:image/jpeg;base64,"))
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		x, y, err := Detect(frame)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if delay > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(delay):
			}
		}
		fmt.Fprintf(w, `{"status":"completed","output":[{"type":"function_call","name":"click","call_id":"%d","arguments":"{\"x\":%d,\"y\":%d}"}]}`, calls.Add(1), x, y)
	}))
}

type request struct {
	// Gemini
	Setup         *struct{}
	RealtimeInput struct {
		Video struct{ Data []byte }
		Text  string
	}
}

// NewDetector speaks a subset of Gemini Live on loopback.
func NewDetector(delay time.Duration) *httptest.Server {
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
			if msg.Setup != nil && !write(map[string]any{"setupComplete": struct{}{}}) {
				return
			}
			if len(msg.RealtimeInput.Video.Data) != 0 {
				frame = msg.RealtimeInput.Video.Data
			}
			if msg.RealtimeInput.Text != "" {
				started = true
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
			frame = nil
			call := map[string]any{"id": id, "name": "click", "args": map[string]int{"x": x, "y": y}}
			if !write(map[string]any{"toolCall": map[string]any{"functionCalls": []any{call}}}) {
				return
			}
		}
	}))
}
