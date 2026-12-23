package stream

import (
	"fmt"
	"strings"
	"testing"
)

func TestSteerFailureRetriesUpdatedInput(t *testing.T) {
	for _, mode := range []string{"failure after completion", "disconnect during continuation"} {
		t.Run(mode, func(t *testing.T) {
			p, ws, s := startSteeredSelection(t)
			latest := LiveRequest{ID: "speech", Revision: 1, Text: "Select all and press Return", JPEG: []byte("two")}
			ws.send(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r1"}}`)
			if mode == "failure after completion" {
				// The failure belongs to r1 even though r1 has finished and
				// the client is now waiting for the automatic continuation.
				ws.send(`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[]}}`)
				ws.send(`{"type":"response.steer.failed","steer":{"id":"s1","previous_response_id":"r1"},"error":{"code":"response_not_found"}}`)
			} else {
				ws.send(`{"type":"response.incomplete","response":{"id":"r1","incomplete_details":{"reason":"steered"}}}`)
				ws.send(`{"type":"response.created","response":{"id":"r2"}}`)
				// A newer caption can arrive after the only steer was used.
				latest.Text += " then close the menu"
				latest.JPEG = []byte("three")
				s.UpdateLive(p.ctx, latest)
				ws.conn.CloseNow()
			}
			retry := p.next()
			if strings.Contains(retry.body, "previous_response_id") ||
				strings.Count(retry.body, latest.Text) != 1 ||
				strings.Count(retry.body, "input_image") != 1 || !strings.Contains(retry.body, imageURL(latest.JPEG)) {
				t.Fatal("HTTP recovery lost the latest speech or screen", retry.body)
			}
			retry.respond <- completedCall("enter", "key", `{"combo":"Return"}`)
			if e := p.event(EventToolCall); e.ID != "enter" || e.Live != 1 || e.LiveText != latest.Text {
				t.Fatal(e)
			}
			if e := p.event(EventTurnEnd); e.Decision.Transport != "http-fallback" {
				t.Fatal(e)
			}
		})
	}
}

func TestQueuedSteerAtSpeechHandoff(t *testing.T) {
	for _, tc := range []struct {
		name, final string
		keepParent  bool
	}{
		{"confirmed", "Select all and press Return", true},
		{"withdrawn", "Select all", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ws, s := startSteeredSelection(t)
			ws.send(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r1"}}`)
			call := completedCall("select", "key", `{"combo":"ctrl+a"}`)
			ws.send(fmt.Sprintf(`{"type":"response.completed","response":{"id":"r1",%s}`, call[1:]))
			ws.send(`{"type":"response.steer.pending","steer":{"id":"s1","previous_response_id":"r1"}}`)
			if e := p.event(EventToolCall); e.ID != "select" {
				t.Fatal(e)
			}
			p.event(EventTurnEnd)
			p.send(`{"type":"input_audio_buffer.committed","item_id":"speech"}`)
			p.event(EventSpeechEnd)
			p.final("speech", tc.final)
			p.must(s.SendToolResult(p.ctx, "select", "key", "selected", true))
			p.must(s.FinalizeSpeech(p.ctx, "speech", "", ""))
			b := ws.readResponse("response.create")
			if strings.Count(b, "function_call_output") != 1 || !strings.Contains(b, "selected") || strings.Contains(b, "press Return") {
				t.Fatal("expected the real tool result without repeating queued input", b)
			}
			if tc.keepParent {
				if !strings.Contains(b, `"previous_response_id":"r1"`) || strings.Contains(b, "Select all") {
					t.Fatal("confirmation should extend the queued steer", b)
				}
			} else if strings.Contains(b, "previous_response_id") || !strings.Contains(b, tc.final) || !strings.Contains(b, "ctrl+a") {
				t.Fatal("withdrawal should reconstruct the completed work without the queued steer", b)
			}
			ws.send(`{"type":"response.completed","response":{"id":"r3","status":"completed","output":[]}}`)
			if e := p.event(EventTurnEnd); e.Live != 0 {
				t.Fatal(e)
			}
		})
	}
}
