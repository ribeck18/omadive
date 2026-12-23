//go:build linux

package waylandbench

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

const (
	// testdata/command.opus opens with "Open my Gmail" (0.000s..0.950s),
	// followed by silence until "and" starts at 1.020s.
	fastVoicePhraseClip   = "0.975"
	fastVoicePreRollBytes = 4800 // 150 ms at 16 kHz mono s16le
	fastVoiceChunkBytes   = 800  // 25 ms at 16 kHz mono s16le

	fastVoiceSettle = 250 * time.Millisecond  // lets the result reach the session after the last measurement
	fastVoiceGrace  = 2500 * time.Millisecond // waits for a boundary or transcript that never came

	// Bounds spend while nothing has opened. Overlapping looks that lost to a
	// sibling count too, so this is well above what one phrase needs.
	fastVoiceMaxDecisions = 10
)

// fastVoiceMode selects who may answer the phrase. Everything else is equal.
type fastVoiceMode string

const (
	fastVoiceLocal fastVoiceMode = "local" // production wiring, exact opens skip the model
	fastVoiceModel fastVoiceMode = "model" // LocalCommand disabled, Terra must decide
)

func parseFastVoiceMode(v string) (fastVoiceMode, error) {
	switch v {
	case "1", "local":
		return fastVoiceLocal, nil
	case "model":
		return fastVoiceModel, nil
	}
	return "", fmt.Errorf("invalid OMADIVE_FAST_VOICE %q, use 1 (or local) or model", v)
}

// TestFastVoice explicitly opts into one short **billable** trial. It measures
// the time from the actual end of the spoken "Open my Gmail" to the simulated
// launch, and separately to the executor confirming that launch.
//
//	# Production wiring. LocalFastCommand answers the exact open.
//	OMADIVE_FAST_VOICE=1 go test -count=1 -v -run '^TestFastVoice$' ./tools/waylandbench
//	# Same recording with only LocalCommand disabled. Isolates a Terra decision.
//	OMADIVE_FAST_VOICE=model go test -count=1 -v -run '^TestFastVoice$' ./tools/waylandbench
//
// Read the ROUTE line before comparing latencies. It says whether the local
// matcher or the external model produced the action, what prompted it, and
// whether live captions were missing. No live microphone, real display, desktop
// commands or physical input devices are touched.
func TestFastVoice(t *testing.T) {
	env := os.Getenv("OMADIVE_FAST_VOICE")
	if env == "" {
		t.Skip("set OMADIVE_FAST_VOICE to 1 or model for a billable fast voice test")
	}
	mode, err := parseFastVoiceMode(env)
	if err != nil {
		t.Fatal(err)
	}

	pcm, err := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error",
		"-i", "testdata/command.opus", "-t", fastVoicePhraseClip,
		"-ac", "1", "-ar", "16000", "-f", "s16le", "-").Output()
	if err != nil || len(pcm) == 0 {
		t.Fatalf("decoding synthetic audio slice with ffmpeg: %v", err)
	}
	cfg, err := config.Load()
	if err != nil || cfg.Provider != "openai" {
		t.Fatal("this test requires OpenAI as the configured provider")
	}
	key := cfg.ResolveProviderKey()
	if key == "" {
		t.Fatal("OpenAI key unavailable")
	}
	trial := runFastVoice(t, fastVoiceRun{
		mode: mode, key: key, model: cfg.OpenAIModel, fast: cfg.OpenAIFastMode, pcm: pcm,
	})
	for _, failure := range trial.failures() {
		t.Error(failure)
	}
}

type fastVoiceRun struct {
	mode       fastVoiceMode
	provider   stream.OpenAI // endpoints are overridden offline only
	key, model string
	fast       bool
	pcm        []byte
	launchErr  error // offline only, the simulated launcher fails with it
}

// runFastVoice plays the phrase to one session and returns the trial after
// every callback has finished.
func runFastVoice(t *testing.T, cfg fastVoiceRun) *fastVoiceTrial {
	t.Helper()
	// Isolate this test from any ambient desktop session.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "")

	capture, err := newFastVoiceScreen(hypr.Monitor{Name: "HEADLESS-1", Width: 1280, Height: 800, Scale: 1, Focused: true})
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := capture.Start(ctx); err != nil {
		t.Fatal(err)
	}

	trial := &fastVoiceTrial{mode: cfg.mode, logf: t.Logf, cancel: cancel, start: time.Now()}
	defer trial.seal() // also covers an early t.Fatal
	desktop := &fastVoiceDesktop{onAction: trial.dispatched, launchErr: cfg.launchErr}

	scfg := stream.SessionConfig{
		APIKey:            cfg.key,
		Model:             cfg.model,
		LiveTranscription: true,
		OpenAIFastMode:    cfg.fast,
		SystemPrompt: stream.FastPrompt(
			"SUPER+SHIFT+B — Browser\nSUPER+SHIFT+E — Email app\nSUPER+E — Editor",
			"theme list — List installed themes",
			"My usual email service is Gmail.",
		),
		ParseCommand: agent.ParseFastCommand,
		OnHeard:      trial.heard,
		OnDecision:   trial.decision,
	}
	if cfg.mode == fastVoiceLocal {
		scfg.LocalCommand = func(text string) (stream.Event, bool) {
			e, ok := agent.LocalFastCommand(text, nil)
			if ok {
				e.ID = trial.localID()
			}
			return e, ok
		}
	}
	session, err := cfg.provider.Connect(ctx, scfg)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	audio := make(chan agent.AudioChunk, 400)
	loop := agent.StreamSession{
		Session:       session,
		Screen:        capture,
		Hands:         desktop.hands(),
		Audio:         audio,
		GroundClicks:  true,
		MaxSteps:      3,
		FocusedWindow: desktop.focus,
		FrameInterval: time.Second / 30,
		CapturePoint: func(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
			return screen.SnapshotJPEG(ctx, mon, screen.Options{})
		},
		Allow:    desktop.allow,
		OnTiming: trial.timing,
		OnStream: trial.event,
		OnEvent: func(e agent.Event) {
			if e.Kind == "done" {
				trial.released()
			}
		},
	}

	voicedEnd := lastVoicedOffset(cfg.pcm)
	trial.begin(pcmDuration(len(cfg.pcm)), voicedEnd)
	fed := make(chan struct{})
	go func() {
		defer close(fed)
		feedTimedPhrase(ctx, audio, cfg.pcm, voicedEnd, trial.voicedEnd, trial.audioEnd)
	}()
	runErr := loop.Run(ctx)
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	cancel()
	<-fed

	joinStreamSession(t, session)
	trial.finish(runErr, timedOut)
	return trial
}

// joinStreamSession closes a session whose events nobody reads anymore. Close
// returns before in-flight requests do, and those still report cancelled
// decisions and usage. The event stream closes only after all of them.
func joinStreamSession(t *testing.T, session stream.Session) {
	_ = session.Close()
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		for range session.Events() {
		}
	}()
	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Log("session workers are still running 5s after close")
	}
}

// usageOnly reports whether a row only bills a response that no decision
// accounts for: a prompt warm-up, or a look that had already lost.
func usageOnly(m stream.DecisionTiming) bool {
	return m.Outcome == "prefill" || m.Outcome == "drained"
}

// billedUsage adds up the tokens OpenAI reported in a trial. A lost look is
// counted once, by its decision or later by a drained row.
type billedUsage struct {
	prefills, drained              int
	input, cached, output, thought int
}

func (u *billedUsage) add(m stream.DecisionTiming) {
	switch m.Outcome {
	case "prefill":
		u.prefills++
	case "drained":
		u.drained++
	}
	for _, c := range []struct {
		sum *int
		n   *int
	}{{&u.input, m.InputTokens}, {&u.cached, m.CachedTokens}, {&u.output, m.OutputTokens}, {&u.thought, m.ReasoningTokens}} {
		if c.n != nil {
			*c.sum += *c.n
		}
	}
}

func (u billedUsage) String() string {
	return fmt.Sprintf("prefills=%d drained=%d reported tokens_in=%d cached=%d out=%d reasoning=%d",
		u.prefills, u.drained, u.input, u.cached, u.output, u.thought)
}

func usageLine(m stream.DecisionTiming) string {
	return fmt.Sprintf("usage only, not a decision: %s tier=%s effort=%s tokens_in=%s cached=%s out=%s", m.Outcome, m.ServiceTier, m.Effort,
		fastVoiceCount(m.InputTokens), fastVoiceCount(m.CachedTokens), fastVoiceCount(m.OutputTokens))
}

// fastVoiceCall is one proposed tool call and where it came from.
type fastVoiceCall struct {
	name, route, trigger string
	live                 uint64
}

type fastVoiceDecision struct {
	stream.DecisionTiming
	at time.Time
}

// fastVoiceTrial records one trial. Its callbacks run on the executor and on
// session goroutines, some with session locks held. They only take mu and never
// stop the trial themselves while an action is still being reported.
type fastVoiceTrial struct {
	mode   fastVoiceMode
	logf   func(string, ...any)
	cancel context.CancelFunc
	locals atomic.Int64

	mu     sync.Mutex
	sealed bool // the test may have ended, drop everything
	start  time.Time

	stopReason string // empty until the harness ends the trial
	timer      *time.Timer
	timerAt    time.Time

	speechStartAt, voicedEndAt, audioEndAt time.Time
	speechEndAt, finalAt                   time.Time
	firstLiveAt, lastLiveAt                time.Time
	lastLive, final                        string
	partials                               int
	liveErr                                error // live captions were lost

	calls        map[string]fastVoiceCall
	dispatchedAt time.Time // the simulated launcher ran
	launched     string
	finishedAt   time.Time          // the executor reported that action as successful
	action       agent.StreamTiming // that success, or the first genuine error
	releasedAt   time.Time          // the whole request was over
	superseded   int                // dropped before dispatch because the words changed
	interrupted  int                // cancelled by our own teardown
	replayed     int
	actionErrs   []string
	streamErrs   []string

	localDecisions int
	external       []fastVoiceDecision
	usage          billedUsage

	runErr   error
	timedOut bool
}

// record serializes callbacks and discards those that arrive after the test.
// Logging happens under mu, so seal also waits for a log call in progress.
func (r *fastVoiceTrial) record(f func(now time.Time)) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.sealed {
		f(now)
	}
}

func (r *fastVoiceTrial) log(at time.Time, format string, args ...any) {
	r.logf("%s "+format, append([]any{r.since(at)}, args...)...)
}

func (r *fastVoiceTrial) since(at time.Time) string { return fastVoiceDelta(r.start, at) }

func fastVoiceDelta(from, to time.Time) string {
	if from.IsZero() || to.IsZero() {
		return "n/a"
	}
	return to.Sub(from).Round(time.Millisecond).String()
}

func (r *fastVoiceTrial) begin(clip, voiced time.Duration) {
	r.record(func(now time.Time) {
		r.start = now
		r.logf("mode=%s phrase clip=%s active_voiced_end=%s pre_roll=%s", r.mode,
			clip.Round(time.Millisecond), voiced.Round(time.Millisecond), pcmDuration(fastVoicePreRollBytes))
	})
}

// localID marks a call as the local matcher's own, whatever IDs the session
// or the provider hand out.
func (r *fastVoiceTrial) localID() string {
	return fmt.Sprintf("fixture-local-%d", r.locals.Add(1))
}

func (r *fastVoiceTrial) voicedEnd(at time.Time) {
	r.record(func(time.Time) {
		r.voicedEndAt = at
		r.log(at, "actual_voiced_end (end of spoken energy in fixture)")
	})
}

func (r *fastVoiceTrial) audioEnd(at time.Time) {
	r.record(func(time.Time) {
		r.audioEndAt = at
		r.log(at, "actual_audio_end (end of fixture phrase clip, trailing silence follows)")
	})
}

func (r *fastVoiceTrial) heard(h stream.Heard) {
	r.record(func(now time.Time) {
		if r.finalAt.IsZero() {
			r.finalAt = now
		}
		r.final = h.Text
		r.log(now, "heard continues=%t typed=%t %q", h.Continues, h.Typed, h.Text)
		r.evaluate()
	})
}

func (r *fastVoiceTrial) decision(m stream.DecisionTiming) {
	r.record(func(now time.Time) {
		r.usage.add(m)
		if usageOnly(m) {
			r.log(now, "%s", usageLine(m))
			return
		}
		if m.Transport == "local" {
			r.localDecisions++
		} else {
			r.external = append(r.external, fastVoiceDecision{m, now})
		}
		r.log(now, "decision local=%t revision=%d outcome=%s reason=%q transport=%s elapsed=%s first=%s tier=%s effort=%s calls=%v words=%q",
			m.Transport == "local", m.Revision, m.Outcome, m.Reason, m.Transport,
			m.Elapsed.Round(time.Millisecond), m.First.Round(time.Millisecond), m.ServiceTier, m.Effort, m.Calls, m.Words)
		if r.dispatchedAt.IsZero() && len(r.external) >= fastVoiceMaxDecisions {
			r.stop("decision-limit")
		}
		r.evaluate()
	})
}

func (r *fastVoiceTrial) event(e stream.Event) {
	r.record(func(now time.Time) {
		switch e.Kind {
		case stream.EventSpeechStart:
			if r.speechStartAt.IsZero() {
				r.speechStartAt = now
			}
			r.log(now, "speech_start id=%q continues=%t", e.ID, e.Continues)
		case stream.EventLiveTranscript:
			if r.firstLiveAt.IsZero() {
				r.firstLiveAt = now
			}
			r.lastLiveAt, r.lastLive = now, e.Text
			r.partials++
			r.log(now, "live_transcript %q", e.Text)
		case stream.EventLiveUnavailable:
			// The final transcript still works, so this is a slower path
			// rather than a failed trial.
			r.liveErr = e.Err
			r.log(now, "live_unavailable: %v", e.Err)
		case stream.EventSpeechEnd:
			if r.speechEndAt.IsZero() {
				r.speechEndAt = now
			}
			r.log(now, "server_speech_end id=%q", e.ID)
		case stream.EventTranscript:
			if e.Final {
				if r.finalAt.IsZero() {
					r.finalAt = now
				}
				r.log(now, "final_transcript %q", e.Text)
			}
		case stream.EventToolCall:
			c := fastVoiceCall{name: e.Name, route: "external", live: e.Live}
			if strings.HasPrefix(e.ID, "fixture-local-") {
				c.route = "local"
			}
			switch {
			case e.Live != 0:
				c.trigger = "live-caption"
			case e.Stale:
				c.trigger = "provisional-caption" // speech ended, final words pending
			default:
				c.trigger = "final-transcript"
			}
			if r.calls == nil {
				r.calls = make(map[string]fastVoiceCall)
			}
			r.calls[e.ID] = c
			r.log(now, "proposed route=%s trigger=%s live=%d name=%q args=%s", c.route, c.trigger, e.Live, e.Name, e.Args)
		case stream.EventError:
			if r.stopReason == "" {
				r.streamErrs = append(r.streamErrs, fmt.Sprint(e.Err))
				r.log(now, "stream error: %v", e.Err)
			}
		}
		r.evaluate()
	})
}

// dispatched runs inside the action, before its outcome is known. Stopping the
// trial here would cancel the very action it measures.
func (r *fastVoiceTrial) dispatched(desc string, at time.Time) {
	r.record(func(time.Time) {
		if r.dispatchedAt.IsZero() {
			r.dispatchedAt, r.launched = at, desc
		}
		r.log(at, "simulated launch: %s", desc)
	})
}

// timing has the executor's verdict on an action. Only this can make the
// launch a success.
func (r *fastVoiceTrial) timing(m agent.StreamTiming) {
	r.record(func(time.Time) {
		r.log(m.Executed, "timing name=%q op=%q args=%q early=%t during_speech=%t replayed=%t exec=%s err=%v",
			m.Name, m.Operation, m.Arguments, m.Early, m.DuringSpeech, m.Replayed,
			m.Executed.Sub(m.Received).Round(time.Microsecond), m.Err)
		switch {
		case m.Err != nil && r.stopReason != "" && errors.Is(m.Err, context.Canceled):
			r.interrupted++
		case m.Err != nil && supersededAction(m.Err):
			r.superseded++
		case m.Err != nil:
			r.actionErrs = append(r.actionErrs, fmt.Sprintf("%s: %v", m.Name, m.Err))
			if r.action.ID == "" {
				r.action = m // still report where a failed action came from
			}
		case m.Replayed:
			r.replayed++
		case r.finishedAt.IsZero() && !r.dispatchedAt.IsZero():
			switch m.Operation {
			case "open_url", "browser_navigate", "browser_new_window":
				r.finishedAt, r.action = m.Executed, m
			}
		}
		r.evaluate()
	})
}

// supersededAction recognizes calls the executor dropped before dispatch since
// the user's words changed. The errors are private to agent. If their wording
// changes, such a call fails the trial instead of passing unnoticed.
func supersededAction(err error) bool {
	return strings.HasPrefix(err.Error(), "speech changed") || strings.HasPrefix(err.Error(), "action superseded")
}

func (r *fastVoiceTrial) released() {
	r.record(func(now time.Time) {
		if r.releasedAt.IsZero() {
			r.releasedAt = now
		}
		r.log(now, "request released")
		r.evaluate()
	})
}

// Under mu. pending lists what a complete measurement still lacks.
func (r *fastVoiceTrial) pending() []string {
	var out []string
	if r.finishedAt.IsZero() {
		out = append(out, "finished-action")
	}
	if r.speechEndAt.IsZero() {
		out = append(out, "speech-end")
	}
	if r.finalAt.IsZero() {
		out = append(out, "final-transcript")
	}
	if c := r.calls[r.action.ID]; c.route == "external" && r.winner() == nil {
		out = append(out, "decision")
	}
	return out
}

// Under mu. winner is the external decision that produced the measured action.
func (r *fastVoiceTrial) winner() *fastVoiceDecision {
	c, ok := r.calls[r.action.ID]
	if !ok || c.route != "external" {
		return nil
	}
	for i := range r.external {
		d := &r.external[i]
		if d.Outcome != "cancelled" && d.Revision == c.live && slices.Contains(d.Calls, c.name) {
			return d
		}
	}
	return nil
}

// Under mu. evaluate decides when to end the trial. The request being released
// means the result was acknowledged. Otherwise allow time for that.
func (r *fastVoiceTrial) evaluate() {
	switch {
	case r.stopReason != "":
	case len(r.actionErrs) > 0:
		r.stopAfter(fastVoiceSettle) // a recovery attempt can no longer pass, only cost
	case r.finishedAt.IsZero():
	case len(r.pending()) > 0:
		r.stopAfter(fastVoiceGrace)
	case !r.releasedAt.IsZero():
		r.stop("released")
	default:
		r.stopAfter(fastVoiceSettle)
	}
}

// Under mu. A later call can only bring the end closer.
func (r *fastVoiceTrial) stopAfter(d time.Duration) {
	at := time.Now().Add(d)
	if r.timer != nil {
		if !at.Before(r.timerAt) {
			return
		}
		r.timer.Stop()
	}
	r.timerAt = at
	r.timer = time.AfterFunc(d, func() {
		r.record(func(time.Time) {
			switch {
			case len(r.actionErrs) > 0:
				r.stop("action-error")
			case len(r.pending()) > 0:
				r.stop("incomplete")
			default:
				r.stop("settled")
			}
		})
	})
}

// Under mu.
func (r *fastVoiceTrial) stop(reason string) {
	if r.stopReason == "" {
		r.stopReason = reason
		r.cancel()
	}
}

// seal ends all recording. No callback can log through t afterwards.
func (r *fastVoiceTrial) seal() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sealed = true
	if r.timer != nil {
		r.timer.Stop()
	}
}

func (r *fastVoiceTrial) finish(runErr error, timedOut bool) {
	r.record(func(time.Time) {
		r.runErr, r.timedOut = runErr, timedOut
		for _, line := range r.metrics() {
			r.logf("FAST-VOICE %s", line)
		}
	})
	r.seal()
}

// fastVoiceRoute says how the measured action came about.
type fastVoiceRoute struct {
	route, trigger  string
	transport       string
	captions        string // ok, late (after the voice ended), missing or unavailable
	fallbacks       []string
	decisionStarted time.Time // external route only
}

// Under mu, or after seal.
func (r *fastVoiceTrial) routing() fastVoiceRoute {
	out := fastVoiceRoute{route: "none", trigger: "none", transport: "none", captions: "ok"}
	switch {
	case r.liveErr != nil:
		out.captions = "unavailable"
	case r.partials == 0:
		out.captions = "missing"
	case !r.voicedEndAt.IsZero() && r.firstLiveAt.After(r.voicedEndAt):
		out.captions = "late"
	}
	if out.captions == "missing" || out.captions == "unavailable" {
		out.fallbacks = append(out.fallbacks, "captions-"+out.captions)
	}
	c, ok := r.calls[r.action.ID]
	if !ok {
		return out
	}
	out.route, out.trigger = c.route, c.trigger
	if c.trigger != "live-caption" {
		out.fallbacks = append(out.fallbacks, c.trigger)
	}
	if c.route == "local" {
		out.transport = "local"
		return out
	}
	if r.mode == fastVoiceLocal {
		out.fallbacks = append(out.fallbacks, "model-after-local-miss")
	}
	out.transport = "unknown"
	if d := r.winner(); d != nil {
		out.transport = d.Transport
		out.decisionStarted = d.at.Add(-d.Elapsed)
		if d.Transport == "http-fallback" {
			out.fallbacks = append(out.fallbacks, "responses-http")
		}
	}
	return out
}

// Under mu.
func (r *fastVoiceTrial) metrics() []string {
	route := r.routing()
	var tier, effort string
	model := "n/a"
	if d := r.winner(); d != nil {
		tier, effort = d.ServiceTier, d.Effort
		model = fmt.Sprintf("elapsed=%s first=%s steered=%t tokens_in=%s cached=%s out=%s reasoning=%s",
			d.Elapsed.Round(time.Millisecond), d.First.Round(time.Millisecond), d.Steered,
			fastVoiceCount(d.InputTokens), fastVoiceCount(d.CachedTokens), fastVoiceCount(d.OutputTokens), fastVoiceCount(d.ReasoningTokens))
	}
	confirm := "n/a" // well under a millisecond without a real launcher
	if !r.finishedAt.IsZero() {
		confirm = r.finishedAt.Sub(r.dispatchedAt).Round(time.Microsecond).String()
	}
	outcomes := make(map[string]int)
	for _, d := range r.external {
		outcomes[d.Outcome]++
	}
	return []string{
		fmt.Sprintf("ROUTE: mode=%s route=%s trigger=%s transport=%s tier=%q effort=%q captions=%s fallbacks=%v",
			r.mode, route.route, route.trigger, route.transport, tier, effort, route.captions, route.fallbacks),
		fmt.Sprintf("TIMING: speech_start=%s actual_voiced_end=%s actual_audio_end=%s server_speech_end=%s final_transcript=%s action_dispatched=%s action_finished=%s released=%s",
			r.since(r.speechStartAt), r.since(r.voicedEndAt), r.since(r.audioEndAt), r.since(r.speechEndAt),
			r.since(r.finalAt), r.since(r.dispatchedAt), r.since(r.finishedAt), r.since(r.releasedAt)),
		fmt.Sprintf("LATENCY: voiced_end->action=%s voiced_end->finished=%s audio_end->action=%s audio_end->finished=%s server_speech_end->action=%s decision_start->action=%s action->finished=%s",
			fastVoiceDelta(r.voicedEndAt, r.dispatchedAt), fastVoiceDelta(r.voicedEndAt, r.finishedAt),
			fastVoiceDelta(r.audioEndAt, r.dispatchedAt), fastVoiceDelta(r.audioEndAt, r.finishedAt),
			fastVoiceDelta(r.speechEndAt, r.dispatchedAt), fastVoiceDelta(route.decisionStarted, r.dispatchedAt), confirm),
		fmt.Sprintf("DECISIONS: local=%d external=%d completed=%d cancelled=%d failed=%d winner=(%s)",
			r.localDecisions, len(r.external), outcomes["completed"], outcomes["cancelled"], outcomes["failed"], model),
		fmt.Sprintf("USAGE: %s", r.usage),
		fmt.Sprintf("TRANSCRIPTS: live_partials=%d first_live=%s voiced_end->first_live=%s last_live=%s (%q) final=%s (%q) live_error=%v",
			r.partials, r.since(r.firstLiveAt), fastVoiceDelta(r.voicedEndAt, r.firstLiveAt),
			r.since(r.lastLiveAt), r.lastLive, r.since(r.finalAt), r.final, r.liveErr),
		fmt.Sprintf("SUMMARY: stop=%q missing=%v dispatched=%t finished=%t action=%q op=%q args=%q early=%t during_speech=%t exec=%s replayed=%d superseded=%d interrupted=%d action_errors=%q stream_errors=%q",
			r.stopReason, r.pending(), !r.dispatchedAt.IsZero(), !r.finishedAt.IsZero(), r.launched,
			r.action.Operation, r.action.Arguments, r.action.Early, r.action.DuringSpeech,
			r.action.Executed.Sub(r.action.Received).Round(time.Microsecond),
			r.replayed, r.superseded, r.interrupted, r.actionErrs, r.streamErrs),
	}
}

func fastVoiceCount(n *int) string {
	if n == nil {
		return "n/a"
	}
	return fmt.Sprint(*n)
}

// failures explains why the trial doesn't count. Slower paths, such as missing
// captions, are metrics rather than failures.
func (r *fastVoiceTrial) failures() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	if r.timedOut {
		out = append(out, "trial timed out")
	}
	if r.stopReason == "" && !r.timedOut {
		out = append(out, fmt.Sprintf("session ended by itself: %v", r.runErr))
	}
	for _, err := range r.streamErrs {
		out = append(out, "stream error: "+err)
	}
	for _, err := range r.actionErrs {
		out = append(out, "action error: "+err)
	}
	switch {
	case r.dispatchedAt.IsZero():
		out = append(out, fmt.Sprintf("Gmail was never opened (stop=%q, final=%q)", r.stopReason, r.final))
	case r.finishedAt.IsZero():
		out = append(out, "the simulated launch ran but was never confirmed as successful")
	}
	if r.audioEndAt.IsZero() {
		out = append(out, "actual end of audio was not recorded")
	}
	if r.speechEndAt.IsZero() {
		out = append(out, "server speech end (VAD commit) was not observed")
	}
	if route := r.routing().route; r.mode == fastVoiceModel && route == "local" {
		out = append(out, "model mode was answered by the local route")
	}
	return out
}

func pcmDuration(bytes int) time.Duration {
	// 16 kHz mono signed 16-bit PCM = 32,000 bytes/second.
	return time.Duration(bytes) * time.Second / 32000
}

// lastVoicedOffset returns the end offset of the last 10 ms PCM frame whose
// RMS energy is above the silence floor, accurately timing the end of speech
// inside a sliced fixture clip.
func lastVoicedOffset(pcm []byte) time.Duration {
	const (
		frameBytes   = 320 // 10 ms at 16 kHz mono s16le (160 samples)
		rmsThreshold = 150.0
	)
	nFrames := len(pcm) / frameBytes
	for i := nFrames - 1; i >= 0; i-- {
		frame := pcm[i*frameBytes : (i+1)*frameBytes]
		var sumSq float64
		for j := 0; j < len(frame); j += 2 {
			s := float64(int16(binary.LittleEndian.Uint16(frame[j:])))
			sumSq += s * s
		}
		if math.Sqrt(sumSq/float64(len(frame)/2)) >= rmsThreshold {
			return pcmDuration((i + 1) * frameBytes)
		}
	}
	return pcmDuration(len(pcm))
}

// feedTimedPhrase feeds pre-roll silence, then pcm in real-time 25 ms chunks,
// reporting actual voiced end and clip end separately, then continues feeding
// trailing silence until ctx ends so server VAD can detect end-of-speech.
func feedTimedPhrase(ctx context.Context, audio chan<- agent.AudioChunk, pcm []byte, voicedEnd time.Duration, onVoicedEnd, onClipEnd func(time.Time)) {
	send := func(chunk []byte) bool {
		select {
		case audio <- agent.AudioChunk{PCM: chunk}:
			return true
		case <-ctx.Done():
			return false
		}
	}
	voicedBytes := min(len(pcm), int(voicedEnd*32000/time.Second))
	if voicedBytes <= 0 {
		voicedBytes = len(pcm)
	}
	preRoll := make([]byte, fastVoicePreRollBytes)
	silence := make([]byte, fastVoiceChunkBytes)
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()

	for len(preRoll) > 0 {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		n := min(fastVoiceChunkBytes, len(preRoll))
		if !send(preRoll[:n]) {
			return
		}
		preRoll = preRoll[n:]
	}

	sent := 0
	voicedReported := false
	for sent < len(pcm) {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		n := min(fastVoiceChunkBytes, len(pcm)-sent)
		if !send(pcm[sent : sent+n]) {
			return
		}
		sent += n
		if !voicedReported && sent >= voicedBytes {
			voicedReported = true
			if onVoicedEnd != nil {
				onVoicedEnd(time.Now())
			}
		}
	}
	if !voicedReported && onVoicedEnd != nil {
		onVoicedEnd(time.Now())
	}
	if onClipEnd != nil {
		onClipEnd(time.Now())
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !send(silence) {
			return
		}
	}
}

// fastVoiceScreen supplies an in-memory synthetic frame stream without
// touching any Wayland compositor or real display.
type fastVoiceScreen struct {
	mon       hypr.Monitor
	shot      *screen.Shot
	frames    chan *screen.Shot
	latest    atomic.Pointer[screen.Shot]
	closeOnce sync.Once
}

func newFastVoiceScreen(mon hypr.Monitor) (*fastVoiceScreen, error) {
	w, h := mon.Width, mon.Height
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{R: 24, G: 28, B: 36, A: 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(0, 0, w, 40), image.NewUniform(color.RGBA{R: 38, G: 44, B: 56, A: 255}), image.Point{}, draw.Src)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
		return nil, err
	}
	now := time.Now()
	shot := &screen.Shot{
		JPEG:      buf.Bytes(),
		Width:     w,
		Height:    h,
		Monitor:   mon,
		Hash:      screen.DHash(img),
		Thumb:     screen.Thumbnail(img),
		StartedAt: now,
		TakenAt:   now,
	}
	return &fastVoiceScreen{
		mon:    mon,
		shot:   shot,
		frames: make(chan *screen.Shot, 1),
	}, nil
}

func (s *fastVoiceScreen) Start(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.latest.Store(s.shot)
	select {
	case s.frames <- s.shot:
	default:
	}
	return nil
}

func (s *fastVoiceScreen) Latest() *screen.Shot        { return s.latest.Load() }
func (s *fastVoiceScreen) Frames() <-chan *screen.Shot { return s.frames }
func (s *fastVoiceScreen) Kick()                       {}
func (s *fastVoiceScreen) Close() error {
	s.closeOnce.Do(func() { close(s.frames) })
	return nil
}

// fastVoiceNoInput rejects every physical pointer or button event cleanly.
type fastVoiceNoInput struct{}

func (fastVoiceNoInput) MoveCursor(float64, float64) error {
	return errors.New("pointer movement disabled in fast voice fixture")
}
func (fastVoiceNoInput) CursorPos() (float64, float64, error) { return 0, 0, nil }
func (fastVoiceNoInput) Click(input.Button, int) error {
	return errors.New("pointer clicks disabled in fast voice fixture")
}
func (fastVoiceNoInput) Press(input.Button) error {
	return errors.New("pointer press disabled in fast voice fixture")
}
func (fastVoiceNoInput) Release(input.Button) error {
	return errors.New("pointer release disabled in fast voice fixture")
}
func (fastVoiceNoInput) Scroll(int, int) error {
	return errors.New("scroll disabled in fast voice fixture")
}

// fastVoiceDesktop simulates only opening Gmail without launching any real
// process, sending physical input, or running commands on the live desktop.
type fastVoiceDesktop struct {
	fastVoiceNoInput
	onAction   func(desc string, at time.Time)
	launchErr  error
	newWindow  atomic.Bool
	opened     atomic.Bool
	addressBar bool
	enteredURL bool
}

func (d *fastVoiceDesktop) hands() *agent.Hands {
	return &agent.Hands{
		FastMode:      true,
		Pointer:       d,
		Keys:          d,
		Start:         d.start,
		TypeText:      d.typeURL,
		FocusedWindow: d.focus,
		Run: func(context.Context, string, ...string) (string, error) {
			return "", errors.New("commands disabled in fast voice fixture")
		},
	}
}

// allow admits Gmail and nothing else. A repeated open still reaches the
// executor, which has to recognize it. The fixture refuses a second launch.
func (d *fastVoiceDesktop) allow(a agent.Action) bool {
	switch a.Op {
	case "open_url", "browser_navigate":
		return gmailURL(a.URL)
	case "browser_new_window":
		return !d.opened.Load() && (a.URL == "" || a.URL == "about:blank" || gmailURL(a.URL))
	}
	return false
}

func (d *fastVoiceDesktop) focus() (*hypr.Window, error) {
	title := "New Tab"
	if d.opened.Load() {
		title = "Inbox - Gmail"
	}
	addr := "fixture-fast-voice"
	if d.newWindow.Load() {
		addr = "fixture-fast-voice-new"
	}
	return &hypr.Window{Class: "chromium", Title: title, Address: addr, Size: [2]int{1280, 800}}, nil
}

func (d *fastVoiceDesktop) markOpened(desc string) error {
	if d.launchErr != nil {
		return d.launchErr
	}
	if d.opened.Swap(true) {
		return errors.New("duplicate simulated Gmail open")
	}
	if d.onAction != nil {
		d.onAction(desc, time.Now())
	}
	return nil
}

func (d *fastVoiceDesktop) start(name string, args ...string) error {
	switch {
	case name == "xdg-open" && len(args) == 1 && gmailURL(args[0]):
		return d.markOpened("xdg-open " + args[0])
	case name == "omarchy-launch-browser" && len(args) == 2 && args[0] == "--new-window":
		if d.newWindow.Swap(true) {
			return errors.New("duplicate browser window")
		}
		if args[1] == "about:blank" {
			return nil
		}
		if gmailURL(args[1]) {
			return d.markOpened("omarchy-launch-browser --new-window " + args[1])
		}
	}
	return fmt.Errorf("unexpected launch in fast voice fixture: %s %s", name, strings.Join(args, " "))
}

func (d *fastVoiceDesktop) typeURL(_ context.Context, text string) error {
	if !d.addressBar || !gmailURL(text) {
		return errors.New("unexpected text input in fast voice fixture")
	}
	d.enteredURL = true
	return nil
}

func (d *fastVoiceDesktop) Combo(key string) error {
	switch {
	case key == "ctrl+l":
		d.addressBar, d.enteredURL = true, false
		return nil
	case key == "Return" && d.addressBar && d.enteredURL:
		d.addressBar, d.enteredURL = false, false
		return d.markOpened("browser_navigate https://mail.google.com")
	default:
		return fmt.Errorf("unexpected key in fast voice fixture: %q", key)
	}
}

// TestFastVoiceHelpers verifies the offline timing and sandbox helpers used by
// TestFastVoice without any API keys, network calls, or desktop access.
func TestFastVoiceHelpers(t *testing.T) {
	// 500 ms voiced sine-like signal followed by 200 ms silence.
	if got := lastVoicedOffset(fastVoiceTone(500, 200)); got != 500*time.Millisecond {
		t.Fatalf("lastVoicedOffset = %s, want 500ms", got)
	}

	for v, want := range map[string]fastVoiceMode{"1": fastVoiceLocal, "local": fastVoiceLocal, "model": fastVoiceModel, "true": "", "terra": ""} {
		if got, err := parseFastVoiceMode(v); got != want || (err == nil) != (want != "") {
			t.Errorf("parseFastVoiceMode(%q) = %q, %v", v, got, err)
		}
	}

	var gotDesc string
	d := &fastVoiceDesktop{
		onAction: func(desc string, _ time.Time) { gotDesc = desc },
	}
	if err := d.start("bash", "-c", "true"); err == nil {
		t.Fatal("expected shell launch to be rejected")
	}
	if err := d.Click(input.Left, 1); err == nil {
		t.Fatal("expected physical click to be rejected")
	}
	for _, a := range []agent.Action{
		{Op: "open_url", URL: "https://example.com"}, {Op: "browser_navigate", URL: "http://mail.google.com"},
		{Op: "browser_new_window", URL: "https://example.com"}, {Op: "shell", Command: "true"},
		{Op: "launch", App: "chromium"}, {Op: "click"}, {Op: "key", Keys: "Return"}, {Op: "type", Text: "x"},
	} {
		if d.allow(a) {
			t.Errorf("allowed %s %s", a.Op, a.URL)
		}
	}
	if err := d.start("xdg-open", "https://mail.google.com"); err != nil {
		t.Fatalf("expected Gmail open_url simulation to succeed: %v", err)
	}
	if !d.opened.Load() || !strings.Contains(gotDesc, "mail.google.com") {
		t.Fatalf("unexpected open state: opened=%t desc=%q", d.opened.Load(), gotDesc)
	}
	if err := d.start("xdg-open", "https://mail.google.com"); err == nil {
		t.Fatal("expected a second launch to be rejected")
	}
}

// TestFastVoiceTrial checks the rules that decide whether a trial counts.
func TestFastVoiceTrial(t *testing.T) {
	newTrial := func() (*fastVoiceTrial, context.Context, *int) {
		ctx, cancel := context.WithCancel(t.Context())
		lines := new(int)
		r := &fastVoiceTrial{mode: fastVoiceLocal, cancel: cancel, start: time.Now(), logf: func(string, ...any) { *lines++ }}
		t.Cleanup(r.seal)
		now := time.Now()
		r.voicedEnd(now)
		r.audioEnd(now)
		r.event(stream.Event{Kind: stream.EventSpeechEnd, ID: "a"})
		r.heard(stream.Heard{ID: "a", Text: "Open my Gmail."})
		r.event(stream.Event{Kind: stream.EventToolCall, ID: r.localID(), Name: "open_url"})
		return r, ctx, lines
	}
	report := func(err error) agent.StreamTiming {
		now := time.Now()
		return agent.StreamTiming{ID: "fixture-local-1", Name: "open_url", Operation: "open_url", Received: now, Executed: now, Err: err}
	}

	t.Run("launch does not stop its own action", func(t *testing.T) {
		r, ctx, _ := newTrial()
		r.dispatched("xdg-open", time.Now())
		if ctx.Err() != nil {
			t.Fatal("cancelled while the action was still running")
		}
		r.timing(report(nil))
		if ctx.Err() != nil {
			t.Fatal("cancelled before the result could be acknowledged")
		}
		r.released()
		if ctx.Err() == nil {
			t.Fatal("still running after the request was released")
		}
		r.finish(ctx.Err(), false)
		if f := r.failures(); len(f) != 0 {
			t.Fatal(f)
		}
	})
	t.Run("cancelled launch fails", func(t *testing.T) {
		// What the first live trial reported as a pass.
		r, ctx, _ := newTrial()
		r.dispatched("xdg-open", time.Now())
		r.timing(report(context.Canceled))
		<-ctx.Done()
		r.finish(ctx.Err(), false)
		if f := strings.Join(r.failures(), "\n"); !strings.Contains(f, "action error: open_url: context canceled") || !strings.Contains(f, "never confirmed") {
			t.Fatalf("failures = %q", f)
		}
	})
	t.Run("error after success fails", func(t *testing.T) {
		r, ctx, _ := newTrial()
		r.dispatched("xdg-open", time.Now())
		r.timing(report(nil))
		r.timing(report(errors.New("duplicate simulated Gmail open")))
		<-ctx.Done()
		r.finish(ctx.Err(), false)
		if f := r.failures(); len(f) != 1 || !strings.Contains(f[0], "duplicate") {
			t.Fatalf("failures = %q", f)
		}
	})
	t.Run("teardown is not an action error", func(t *testing.T) {
		r, ctx, _ := newTrial()
		r.dispatched("xdg-open", time.Now())
		r.timing(report(nil))
		r.released()
		r.timing(report(context.Canceled))
		r.finish(ctx.Err(), false)
		if f := r.failures(); len(f) != 0 || r.interrupted != 1 {
			t.Fatalf("failures = %q, interrupted = %d", f, r.interrupted)
		}
	})
	t.Run("usage rows are not decisions", func(t *testing.T) {
		r, ctx, _ := newTrial()
		n := 10
		for range fastVoiceMaxDecisions {
			for _, outcome := range []string{"prefill", "drained"} {
				r.decision(stream.DecisionTiming{Outcome: outcome, Transport: "websocket", InputTokens: &n, OutputTokens: &n})
			}
		}
		if ctx.Err() != nil || r.stopReason != "" {
			t.Fatalf("billing rows used up the decision budget, stop=%q", r.stopReason)
		}
		r.decision(stream.DecisionTiming{Outcome: "completed", Transport: "local", Calls: []string{"open_url"}})
		r.dispatched("xdg-open", time.Now())
		r.timing(report(nil))
		r.released()
		r.finish(ctx.Err(), false)
		if f := r.failures(); len(f) != 0 || r.localDecisions != 1 || len(r.external) != 0 || r.routing().route != "local" {
			t.Fatalf("failures = %q, local = %d, external = %d, route = %+v", f, r.localDecisions, len(r.external), r.routing())
		}
		if want := (billedUsage{prefills: fastVoiceMaxDecisions, drained: fastVoiceMaxDecisions, input: 200, output: 200}); r.usage != want {
			t.Fatalf("usage = %+v, want %+v", r.usage, want)
		}
	})
	t.Run("late callbacks are dropped", func(t *testing.T) {
		r, _, lines := newTrial()
		r.dispatched("xdg-open", time.Now())
		r.timing(report(nil))
		r.finish(nil, false)
		before := *lines
		r.decision(stream.DecisionTiming{Outcome: "cancelled"})
		r.heard(stream.Heard{Text: "late"})
		r.event(stream.Event{Kind: stream.EventError, Err: errors.New("late")})
		r.timing(report(errors.New("late")))
		if *lines != before || len(r.external)+len(r.streamErrs)+len(r.actionErrs) != 0 || r.final != "Open my Gmail." {
			t.Fatal("a callback was recorded after the trial ended")
		}
	})
}

// fastVoiceTone is a loud square wave followed by silence.
func fastVoiceTone(voicedMS, silentMS int) []byte {
	pcm := make([]byte, (voicedMS+silentMS)*32)
	for i := 0; i < voicedMS*32; i += 2 {
		v := int16(4000)
		if (i/2)%2 == 1 {
			v = -4000
		}
		binary.LittleEndian.PutUint16(pcm[i:], uint16(v))
	}
	return pcm
}

// fastVoicePeer stands in for both OpenAI services on loopback. It hears any
// loud audio as "Open my Gmail".
type fastVoicePeer struct {
	*httptest.Server
	captions bool
	hang     bool // never answer a decision
	looks    atomic.Int64
}

func newFastVoicePeer(t *testing.T, captions, hang bool) *fastVoicePeer {
	p := &fastVoicePeer{captions: captions, hang: hang}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /realtime", p.transcribe)
	mux.HandleFunc("POST /responses", p.respond)
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

func (p *fastVoicePeer) provider() stream.OpenAI {
	return stream.OpenAI{URL: "ws" + strings.TrimPrefix(p.URL, "http") + "/realtime", ResponsesURL: p.URL + "/responses"}
}

func (p *fastVoicePeer) transcribe(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	send := func(kind, field, value string) {
		b, _ := json.Marshal(map[string]string{"type": kind, "item_id": "phrase", field: value})
		_ = c.Write(r.Context(), websocket.MessageText, b)
	}
	const itemTranscription = "conversation.item.input_audio_transcription."
	captions := []string{" Open", " my", " Gmail", "."}
	var live, speaking, committed bool
	var silent int
	for {
		_, b, err := c.Read(r.Context())
		if err != nil {
			return
		}
		var m struct {
			Type  string
			Audio []byte
		}
		if bytes.Contains(b, []byte(`"session.update"`)) {
			live = bytes.Contains(b, []byte("gpt-live-transcribe"))
			send("session.updated", "", "")
			continue
		}
		if json.Unmarshal(b, &m) != nil || committed {
			continue
		}
		loud := slices.ContainsFunc(m.Audio, func(b byte) bool { return b != 0 })
		switch {
		case live:
			if p.captions && (loud || speaking) && len(captions) > 0 {
				speaking = true
				send(itemTranscription+"delta", "delta", captions[0])
				captions = captions[1:]
			}
		case loud:
			silent = 0
			if !speaking {
				speaking = true
				send("input_audio_buffer.speech_started", "", "")
			}
		case speaking:
			if silent += len(m.Audio); silent >= 200*48 { // 200 ms at 24 kHz
				committed = true
				send("input_audio_buffer.committed", "", "")
				time.Sleep(50 * time.Millisecond)
				send(itemTranscription+"completed", "transcript", "Open my Gmail.")
			}
		}
	}
}

func (p *fastVoicePeer) respond(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	id := fmt.Sprintf("resp_%d", p.looks.Add(1))
	if p.hang {
		<-r.Context().Done()
		return
	}
	text := "wait\n"
	if bytes.Contains(body, []byte("Open my Gmail")) {
		text = "open https://mail.google.com\ndone\n"
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	send := func(v map[string]any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		w.(http.Flusher).Flush()
	}
	send(map[string]any{"type": "response.output_text.delta", "delta": text})
	send(map[string]any{"type": "response.completed", "response": map[string]any{
		"id": id, "status": "completed", "service_tier": "default",
		"output": []any{map[string]any{"type": "message", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": text}}}},
	}})
}

// TestFastVoiceOffline runs the same trial against a local stand-in for the
// provider. It needs no key and measures nothing about the real services.
func TestFastVoiceOffline(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           fastVoiceMode
		captions, hang bool
		launchErr      error
		route, trigger string
		want           string // failure
	}{
		{name: "local", mode: fastVoiceLocal, captions: true, hang: true, route: "local", trigger: "live-caption"},
		{name: "local without captions", mode: fastVoiceLocal, hang: true, route: "local", trigger: "final-transcript"},
		{name: "model", mode: fastVoiceModel, captions: true, route: "external", trigger: "live-caption"},
		{name: "model without captions", mode: fastVoiceModel, route: "external", trigger: "final-transcript"},
		{name: "launch error", mode: fastVoiceLocal, hang: true, launchErr: errors.New("launcher crashed"), route: "local", want: "action error: open_url: launcher crashed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := newFastVoicePeer(t, tc.captions, tc.hang)
			trial := runFastVoice(t, fastVoiceRun{
				mode: tc.mode, provider: peer.provider(), key: "offline", model: "offline",
				pcm: fastVoiceTone(400, 25), launchErr: tc.launchErr,
			})
			failures := strings.Join(trial.failures(), "\n")
			if tc.want != "" {
				if !strings.Contains(failures, tc.want) || !trial.finishedAt.IsZero() || trial.routing().route != tc.route {
					t.Fatalf("route = %+v, failures = %q, want %q", trial.routing(), failures, tc.want)
				}
				return
			}
			if failures != "" {
				t.Fatal(failures)
			}
			if trial.finishedAt.Before(trial.dispatchedAt) || trial.superseded+trial.interrupted != 0 {
				t.Errorf("dispatched %s, finished %s, superseded %d, interrupted %d", trial.dispatchedAt, trial.finishedAt, trial.superseded, trial.interrupted)
			}
			got := trial.routing()
			if got.route != tc.route || got.trigger != tc.trigger {
				t.Errorf("route = %+v, want %s from %s", got, tc.route, tc.trigger)
			}
			if missing := got.captions == "missing"; missing == tc.captions || slices.Contains(got.fallbacks, "captions-missing") != missing {
				t.Errorf("captions = %q with fallbacks %v", got.captions, got.fallbacks)
			}
			if external := tc.route == "external"; got.decisionStarted.IsZero() == external || (trial.localDecisions == 0) != external {
				t.Errorf("decision started %s after %d local decisions", got.decisionStarted, trial.localDecisions)
			}
		})
	}
}
