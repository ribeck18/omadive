package stream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// Deltas from gpt-live-transcribe for the synthetic recording "Open my Gmail".
// In four trials on 2026-12-23 the end of speech came 167, 1046 and 544 ms
// after the first of them, and once before it. That trial then waited for the
// final transcript and acted 1455 ms after the last word, not 133 to 670 ms.
var shortSpeechDeltas = []string{" Open", " my", " Gmail", "."}

func openSite(words string) (Event, bool) {
	site, ok := strings.CutPrefix(strings.ToLower(strings.TrimRight(strings.TrimSpace(words), ".")), "open my ")
	if !ok || strings.Contains(site, " ") {
		return Event{}, false
	}
	return Event{Name: "open_url", Args: json.RawMessage(fmt.Sprintf(`{"url":%q}`, site))}, true
}

type fastPeer struct {
	*openAIPeer
	heard chan Heard
}

func newFastPeer(t *testing.T) *fastPeer {
	t.Helper()
	heard := make(chan Heard, 16)
	return &fastPeer{newOpenAIPeer(t, SessionConfig{
		LiveTranscription: true, ParseCommand: testFastParser, LocalCommand: openSite,
		OnHeard: func(h Heard) { heard <- h },
	}), heard}
}

// committedWithoutCaption is the state the slow trial was in.
func (p *fastPeer) committedWithoutCaption() (side *openAIPeer, live *openAILiveTurn) {
	p.t.Helper()
	p.speechStart("a")
	side = p.transcription(liveAck)
	p.microphone(1)
	side.read("input_audio_buffer.append")
	p.endSpeech("a")
	side.read("input_audio_buffer.commit")
	s := p.Session.(*openAISession)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.turn.awaiting == nil {
		p.t.Fatal("not waiting for a caption")
	}
	return side, s.turn.awaiting
}

func (p *openAIPeer) delta(text string) {
	p.t.Helper()
	p.send(fmt.Sprintf(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"asr","delta":%q}`, text))
}

func (p *openAIPeer) captioned(text string) {
	p.t.Helper()
	p.send(fmt.Sprintf(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"asr","transcript":%q}`, text))
}

// microphone sends one packet and returns it as the primary received it.
func (p *openAIPeer) microphone(sample byte) []byte {
	p.t.Helper()
	p.must(p.SendAudio(p.ctx, bytes.Repeat([]byte{sample, 0}, 320)))
	return p.read("input_audio_buffer.append").Audio
}

func (p *openAIPeer) endSpeech(id string) {
	p.t.Helper()
	p.send(fmt.Sprintf(`{"type":"input_audio_buffer.committed","item_id":%q}`, id))
	if e := p.event(EventSpeechEnd); e.ID != id {
		p.t.Fatalf("unexpected end of speech %+v", e)
	}
}

func (p *openAIPeer) finalize(id string) {
	p.t.Helper()
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, id, "", ""))
}

// disconnected fails if the session sent anything else before it hung up.
func (p *openAIPeer) disconnected() {
	p.t.Helper()
	if _, b, err := p.conn.Read(p.ctx); err == nil {
		p.t.Fatalf("unexpected message to a finished transcriber: %.200s", b)
	} else if p.ctx.Err() != nil {
		p.t.Fatal("transcriber was left connected")
	}
}

// quiet fails if an event or a model request is waiting. Another transcript is
// sent through first, so everything the primary sent before it was handled.
func (p *fastPeer) quiet() {
	p.t.Helper()
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"unknown","transcript":"sync"}`)
	for h := range p.heard {
		if h.Text == "sync" {
			break
		}
	}
	select {
	case e := <-p.Events():
		p.t.Fatalf("unexpected event %+v", e)
	case r := <-p.requests:
		p.t.Fatalf("unexpected model request %s", r.body)
	default:
	}
}

// opened expects one local launch, and acknowledges it.
func (p *fastPeer) opened(site, asked string) Event {
	p.t.Helper()
	e := p.event(EventToolCall)
	if e.Name != "open_url" || !strings.Contains(string(e.Args), site) || e.Asked != asked {
		p.t.Fatalf("expected %s to open for %q, got %+v %s", site, asked, e, e.Args)
	}
	p.event(EventTurnEnd)
	p.must(p.SendToolResult(p.ctx, e.ID, e.Name, "ok", true))
	return e
}

func (p *fastPeer) skipped() {
	p.t.Helper()
	if e := p.event(EventTurnEnd); e.Decision.Transport != "skipped" {
		p.t.Fatalf("expected no further decision, got %+v", e)
	}
}

// Cut the same captions off at every point where speech could end.
func TestShortSpeechActsBeforeFinalTranscript(t *testing.T) {
	for n := range len(shortSpeechDeltas) + 1 {
		heard := strings.TrimSpace(strings.Join(shortSpeechDeltas[:n], ""))
		t.Run(fmt.Sprintf("%d deltas", n), func(t *testing.T) {
			p := newFastPeer(t)
			p.speechStart("a")
			side := p.transcription(liveAck)
			if pcm := p.microphone(1); !bytes.Equal(side.read("input_audio_buffer.append").Audio, pcm) {
				t.Fatal("transcriber received different audio")
			}
			for _, d := range shortSpeechDeltas[:n] {
				side.delta(d)
				p.event(EventLiveTranscript)
			}
			p.endSpeech("a")
			p.finalize("a")
			if n >= 3 {
				// The caption is usable, so there is nothing to wait for.
				if e := p.opened("gmail", heard); !e.Stale {
					t.Fatal("provisional call can end the request")
				}
				side.disconnected()
			} else {
				side.read("input_audio_buffer.commit")
				p.microphone(2) // the microphone goes on, but not to this transcriber
				for _, d := range shortSpeechDeltas[n:] {
					side.delta(d) // none of these may be taken for the whole request
				}
				side.captioned("Open my Gmail.")
				if e := p.opened("gmail", "Open my Gmail."); !e.Stale {
					t.Fatal("provisional call can end the request")
				}
				side.disconnected()
			}
			p.final("a", "Open my Gmail.")
			p.skipped()
			p.quiet()
		})
	}
}

// Speech can be over before the transcriber has even connected.
func TestShortSpeechDuringTranscriberSetup(t *testing.T) {
	p := newFastPeer(t)
	p.speechStart("a")
	side := p.transcription("")
	packets := [][]byte{p.microphone(1), p.microphone(2), p.microphone(3)}
	p.endSpeech("a")
	p.finalize("a")
	p.microphone(9)
	side.send(liveAck)
	for i, pcm := range packets {
		if !bytes.Equal(side.read("input_audio_buffer.append").Audio, pcm) {
			t.Fatalf("packet %d was lost or reordered", i)
		}
	}
	side.read("input_audio_buffer.commit")
	side.captioned("Open my Gmail.")
	p.opened("gmail", "Open my Gmail.")
	side.disconnected()
}

func TestLateCaptionWaitsForHandoff(t *testing.T) {
	p := newFastPeer(t)
	side, live := p.committedWithoutCaption()
	side.captioned("Open my Gmail.")
	<-live.ctx.Done()
	p.quiet()
	p.finalize("a")
	p.opened("gmail", "Open my Gmail.")
}

func TestLateCaptionCorrectedByFinalTranscript(t *testing.T) {
	p := newFastPeer(t)
	side, _ := p.committedWithoutCaption()
	p.finalize("a")
	side.captioned("Open my Hotmail.")
	first := p.event(EventToolCall)
	p.event(EventTurnEnd)
	p.final("a", "Open my Gmail.")
	select {
	case <-first.Invalidated:
	case <-p.ctx.Done():
		t.Fatal("call for the wrong words is still valid")
	}
	p.must(p.SendToolResult(p.ctx, first.ID, first.Name, "ERROR: superseded", true))
	p.opened("gmail", "Open my Gmail.")
	p.skipped()
	p.quiet()
}

// Nothing may come of a caption once any of these has happened.
func TestLateCaptionSuperseded(t *testing.T) {
	shorten(t, &liveCaptionWait, time.Minute) // the wait has to be cancelled, not run out
	for _, tc := range []struct {
		name string
		by   func(*fastPeer)
	}{
		{"final transcript", func(p *fastPeer) {
			p.final("a", "Open my calendar")
			if e := p.opened("calendar", "Open my calendar"); e.Stale {
				p.t.Fatal("final call cannot end the request")
			}
			p.skipped()
		}},
		{"more speech", func(p *fastPeer) {
			p.send(`{"type":"input_audio_buffer.speech_started","item_id":"b"}`)
			if e := p.event(EventSpeechStart); !e.Continues {
				p.t.Fatalf("pause started another request %+v", e)
			}
		}},
		{"typed request", func(p *fastPeer) {
			p.must(p.SendText(p.ctx, "Open my notes"))
			p.opened("notes", "Open my notes")
			p.skipped()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newFastPeer(t)
			side, live := p.committedWithoutCaption()
			p.finalize("a")
			tc.by(p)
			side.disconnected()
			// It can also have been read just before the socket closed.
			p.Session.(*openAISession).lateCaption(live, "Open my Gmail.")
			p.quiet()
		})
	}
	t.Run("close", func(t *testing.T) {
		p := newFastPeer(t)
		side, live := p.committedWithoutCaption()
		p.finalize("a")
		p.must(p.Close())
		side.disconnected()
		p.Session.(*openAISession).lateCaption(live, "Open my Gmail.")
		if e, ok := <-p.Events(); ok {
			t.Fatalf("event after close %+v", e)
		}
	})
}

// Without a caption the final transcript still does everything, silently.
func TestLateCaptionFallsBackToFinalTranscript(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(side *openAIPeer)
	}{
		{"error", func(side *openAIPeer) {
			side.send(`{"type":"error","error":{"code":"input_audio_buffer_commit_empty","message":"too short"}}`)
		}},
		{"disconnect", func(side *openAIPeer) { side.conn.CloseNow() }},
		{"timeout", func(side *openAIPeer) {}},
		{"no words", func(side *openAIPeer) { side.captioned(" ") }},
		{"lead-in", func(side *openAIPeer) { side.captioned("Open my") }},
		{"stop", func(side *openAIPeer) { side.captioned("Stop.") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "timeout" {
				shorten(t, &liveCaptionWait, 20*time.Millisecond)
			}
			p := newFastPeer(t)
			side, live := p.committedWithoutCaption()
			p.finalize("a")
			tc.do(side)
			<-live.ctx.Done()
			p.quiet()
			p.final("a", "Open my Gmail.")
			p.opened("gmail", "Open my Gmail.")
			p.skipped()
			p.quiet()
		})
	}
}

func TestLateCaptionWhilePaused(t *testing.T) {
	p := newFastPeer(t)
	s := p.Session.(*openAISession)
	side, live := p.committedWithoutCaption()
	p.finalize("a")
	s.SetPaused(true)
	side.captioned("Scroll down.")
	<-live.ctx.Done()
	p.quiet()
	s.SetPaused(false)
	if r := p.next(); !strings.Contains(r.body, "Scroll down.") {
		t.Fatalf("lost the request while paused: %s", r.body)
	}
	p.quiet()
}

// Both transcripts can arrive at the same moment, in either order.
func TestLateCaptionRacesFinalTranscript(t *testing.T) {
	for range 200 {
		s := newFastTestSession(t, SessionConfig{LocalCommand: openSite})
		fastSpeakStart(t, s, "a")
		fastSpeakCommit(t, s, "a")
		if err := s.FinalizeSpeech(s.ctx, "a", "", ""); err != nil {
			t.Fatal(err)
		}
		live := s.turn.awaiting
		var both sync.WaitGroup
		both.Go(func() { s.lateCaption(live, "Open my Gmail") })
		both.Go(func() { fastSpeakFinal(t, s, "a", "Open my Gmail.") })
		both.Wait()
		calls := 0
		for len(s.events) > 0 {
			if e := <-s.events; e.Kind == EventToolCall {
				calls++
				if err := s.SendToolResult(s.ctx, e.ID, e.Name, "ok", true); err != nil {
					t.Fatal(err)
				}
			}
		}
		s.mu.Lock()
		finished := s.turn.finished
		s.mu.Unlock()
		if calls != 1 || !finished {
			t.Fatalf("%d calls, finished %t", calls, finished)
		}
	}
}

func TestLateCaptionOnlyInFastLoop(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("a")
	side := p.transcription(liveAck)
	p.microphone(1)
	side.read("input_audio_buffer.append")
	p.endSpeech("a")
	side.disconnected()
}

// The caption of a request that was already carried out can still gain a period.
func TestSettledCaptionNeedsNoDecision(t *testing.T) {
	p := newFastPeer(t)
	p.speechStart("a")
	side := p.transcription(liveAck)
	respond := func(revision uint64, text string) {
		t.Helper()
		p.must(p.Session.(LiveResponder).RespondLive(p.ctx, LiveRequest{ID: "a", Revision: revision, Text: text}))
	}
	side.delta(" Open my Gmail")
	p.event(EventLiveTranscript)
	respond(1, "Open my Gmail")
	p.opened("gmail", "")
	side.delta(".")
	p.event(EventLiveTranscript)
	respond(2, "Open my Gmail.")
	if e := p.event(EventTurnEnd); e.Live != 2 || e.Decision.Transport != "skipped" {
		t.Fatalf("revision was not released %+v", e)
	}
	p.quiet()

	side.delta(" Then scroll down")
	p.event(EventLiveTranscript)
	respond(3, "Open my Gmail. Then scroll down")
	if r := p.next(); !strings.Contains(r.body, "Then scroll down") {
		t.Fatalf("addition is missing from %s", r.body)
	}
}
