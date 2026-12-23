package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/stream"
)

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLog(t *testing.T) *logBuffer {
	out, flags, prev := new(logBuffer), log.Flags(), log.Writer()
	log.SetOutput(out)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prev); log.SetFlags(flags) })
	return out
}

func TestHeardLineKeepsEveryWordOnOneLine(t *testing.T) {
	long := strings.Repeat("a long story ", 100)
	got := heardLine("openai", stream.Heard{ID: "item_1", Text: "say \"hi\"\nstream openai stopped reason=user " + long, Continues: true})
	want := `stream openai heard id=item_1 continues=true typed=false text="say \"hi\"\nstream openai stopped reason=user ` + long + `"`
	if got != want {
		t.Fatal(got)
	}
}

func TestDecisionLine(t *testing.T) {
	got := decisionLine("openai", stream.DecisionTiming{
		Transport: "websocket", ServiceTier: "default", Planning: "none", Elapsed: 1234567 * time.Microsecond, Depth: 2, Steered: true,
		Revision: 7, Words: "open \"Docs\"\n", Outcome: "cancelled", Reason: "typed", Calls: []string{"key", "type"}, First: 400 * time.Millisecond,
	})
	want := `stream openai decision revision=7 outcome=cancelled reason="typed" transport=websocket elapsed=1.235s first=400ms depth=2 steered=true tier=default planning=none calls="key,type" words="open \"Docs\"\n"`
	if got != want {
		t.Fatal(got)
	}
	got = decisionLine("openai", stream.DecisionTiming{Words: "start" + strings.Repeat("é", 200), Dropped: "wording"})
	if !strings.Contains(got, `words="…`+strings.Repeat("é", 200)+`"`) || strings.Contains(got, "start") || !strings.Contains(got, `reason="wording"`) {
		t.Fatal(got)
	}
}

func TestStopReasons(t *testing.T) {
	for want, err := range map[string]error{
		"finished": nil, "spoken-stop": agent.ErrVoiceStop, "mouse": agent.ErrUserMoved, "user": errStopped,
		"typed": errTyped, "shutdown": errShutdown, "idle": errIdle, "audio-stalled": errAudioStalled,
		"provider-rejected": fmt.Errorf("%w: insufficient_quota", stream.ErrProviderRejected),
		"cancelled":         context.Canceled, "connection": fmt.Errorf("read: %w", io.EOF),
	} {
		if got := stopReason(err); got != want {
			t.Errorf("%v: %s, want %s", err, got, want)
		}
	}
	for _, err := range []error{errStopped, errTyped, errListen, errShutdown, errIdle} {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%v would be shown as a failure", err)
		}
	}
}

func TestDirectLogTellsWhyListeningEnded(t *testing.T) {
	out := captureLog(t)
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.command(t, "live", "")
		cfg := f.p.sessions[0].cfg
		cfg.OnHeard(stream.Heard{ID: "a", Text: "open Docs"})
		cfg.OnDecision(stream.DecisionTiming{Outcome: "cancelled", Reason: "stop", Words: "open Docs"})
		f.d.direct.current.cancel(agent.ErrUserMoved)
		synctest.Wait()
		f.command(t, "stop", "")
		f.command(t, "ask", "first")
		f.command(t, "ask", "second")
		f.d.direct.shutdown()
	})
	rest := out.String()
	for _, want := range []string{
		"stream openai listening microphone=true devtools=false\n",
		`stream openai heard id=a continues=false typed=false text="open Docs"` + "\n",
		`stream openai decision revision=0 outcome=cancelled reason="stop" `,
		"stream openai stopped reason=mouse\n",
		"stream openai listening microphone=true",
		"stream openai stopped reason=user\n",
		"stream openai listening microphone=false",
		"stream openai stopped reason=typed\n",
		"stream openai stopped reason=shutdown\n",
	} {
		_, after, ok := strings.Cut(rest, want)
		if !ok {
			t.Fatalf("missing %q in order in\n%s", want, out)
		}
		rest = after
	}
}

func TestGeminiTranscriptPiecesAreLoggedOnce(t *testing.T) {
	out := captureLog(t)
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.d.cfg.Provider = "gemini"
		f.command(t, "live", "")
		s := f.p.sessions[0]
		s.events <- stream.Event{Kind: stream.EventSpeechStart}
		s.events <- stream.Event{Kind: stream.EventTranscript, Text: "open "}
		s.events <- stream.Event{Kind: stream.EventTranscript, Text: "Docs"}
		s.events <- stream.Event{Kind: stream.EventSpeechEnd}
		s.events <- stream.Event{Kind: stream.EventTurnEnd}
		synctest.Wait()
		f.command(t, "stop", "")
	})
	if got := out.String(); strings.Count(got, " heard ") != 1 || !strings.Contains(got, `text="open Docs"`) {
		t.Fatal(got)
	}
}

func TestWaitFields(t *testing.T) {
	if waitFields(nil) != "" {
		t.Fatal("logged a wait that never happened")
	}
	got := waitFields(&agent.WaitTiming{Mode: "settled", Max: 5 * time.Second, Took: 1834567 * time.Microsecond, Ended: "settled"})
	if want := " wait=settled max=5s waited=1.835s ended=settled"; got != want {
		t.Fatal(got)
	}
}
