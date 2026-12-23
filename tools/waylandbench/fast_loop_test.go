//go:build linux

package waylandbench

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/cdp"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

const (
	fastLoopInstruction = "Play this round. Wait while the opponent is moving. As soon as it is your turn and the bright green Strike button appears, click Strike once and finish."
	fastLoopFPS         = 30
	fastLoopWaitDelay   = 1400 * time.Millisecond
)

type fastLoopPhase int

const (
	phaseBlank fastLoopPhase = iota
	phaseWaiting
	phaseReady
	phaseDone
)

// classifyFastLoopFrame inspects only JPEG pixels to determine the round phase
// and the normalized 0..1000 center of the ready target. No browser state or
// geometry enters this calculation.
func classifyFastLoopFrame(data []byte) (phase fastLoopPhase, nx, ny int, err error) {
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return phaseBlank, 0, 0, err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == 0 || h == 0 {
		return phaseBlank, 0, 0, errors.New("empty frame")
	}
	ycc, isYCC := img.(*image.YCbCr)
	var limeX, limeY, limeN, doneN, waitN int
	for y := b.Min.Y; y < b.Max.Y; y += 2 {
		for x := b.Min.X; x < b.Max.X; x += 2 {
			var r, g, bl uint8
			if isYCC {
				p := ycc.YCbCrAt(x, y)
				r, g, bl = color.YCbCrToRGB(p.Y, p.Cb, p.Cr)
			} else {
				rr, gg, bb, _ := img.At(x, y).RGBA()
				r, g, bl = uint8(rr>>8), uint8(gg>>8), uint8(bb>>8)
			}
			switch {
			case r > 110 && r < 205 && g > 225 && bl < 120:
				limeX += x - b.Min.X
				limeY += y - b.Min.Y
				limeN++
			case r < 110 && g > 150 && g < 225 && bl > 210:
				doneN++
			case r > 200 && g > 115 && g < 195 && bl < 60:
				waitN++
			}
		}
	}
	const minSamples = 100
	switch {
	case limeN >= minSamples:
		return phaseReady, (1000*limeX + limeN*w/2) / (limeN * w), (1000*limeY + limeN*h/2) / (limeN * h), nil
	case doneN >= minSamples:
		return phaseDone, 0, 0, nil
	case waitN >= minSamples:
		return phaseWaiting, 0, 0, nil
	default:
		return phaseBlank, 0, 0, nil
	}
}

// clickOnlyKeyboard permits only a single left click on the private Wayland
// virtual pointer and rejects every other pointer or keyboard effect.
type clickOnlyKeyboard struct {
	*virtualPointer
}

func (clickOnlyKeyboard) Press(input.Button) error {
	return errors.New("press disabled in fast-loop test")
}
func (clickOnlyKeyboard) Release(input.Button) error {
	return errors.New("release disabled in fast-loop test")
}
func (clickOnlyKeyboard) Scroll(int, int) error {
	return errors.New("scroll disabled in fast-loop test")
}
func (clickOnlyKeyboard) Combo(string) error {
	return errors.New("keyboard disabled in fast-loop test")
}

func fastLoopHands(pointer *virtualPointer, focused func() (*hypr.Window, error)) *agent.Hands {
	return &agent.Hands{
		FastMode:      true,
		Pointer:       pointer,
		Keys:          clickOnlyKeyboard{pointer},
		FocusedWindow: focused,
		TypeText: func(context.Context, string) error {
			return errors.New("typing disabled in fast-loop test")
		},
		Start: func(string, ...string) error {
			return errors.New("launch disabled in fast-loop test")
		},
		Run: func(context.Context, string, ...string) (string, error) {
			return "", errors.New("shell disabled in fast-loop test")
		},
	}
}

// fastLoopPeer simulates an OpenAI Responses HTTP SSE endpoint that sees only
// incoming JPEGs and streams plain-text commands using real output_text delta
// and completed message events. The first waiting frame is deliberately delayed
// so a newer actionable response must beat it.
type fastLoopPeer struct {
	server    *httptest.Server
	waitDelay time.Duration
	shutdown  chan struct{}

	firstWaitOnce sync.Once
	firstWaitCh   chan struct{}

	totalReqs  atomic.Int64
	waitReqs   atomic.Int64
	actionReqs atomic.Int64
	doneReqs   atomic.Int64
	badTools   atomic.Int64
	badAuth    atomic.Int64

	firstWaitStartedAt   atomic.Int64
	firstWaitEndedAt     atomic.Int64
	firstWaitCancelled   atomic.Bool
	firstWaitEmittedWait atomic.Bool

	firstActionReqAt   atomic.Int64
	firstActionDeltaAt atomic.Int64
	firstActionDoneAt  atomic.Int64

	mu               sync.Mutex
	firstActionPoint [2]int
}

func newFastLoopPeer(t *testing.T, waitDelay time.Duration) *fastLoopPeer {
	t.Helper()
	p := &fastLoopPeer{
		waitDelay:   waitDelay,
		shutdown:    make(chan struct{}),
		firstWaitCh: make(chan struct{}),
	}
	p.server = httptest.NewServer(http.HandlerFunc(p.serveHTTP))
	// Register server.Close first so LIFO cleanup closes shutdown first and
	// unblocks any sleeping handler before httptest.Server waits for it.
	t.Cleanup(p.server.Close)
	t.Cleanup(func() { close(p.shutdown) })
	return p
}

func extractLatestJPEG(body []byte) (jpegData []byte, hasImage bool, toolCount int, prefill bool, err error) {
	var req struct {
		Generate *bool             `json:"generate"`
		Tools    []json.RawMessage `json:"tools"`
		Input    []struct {
			Type     string          `json:"type"`
			ImageURL string          `json:"image_url"`
			Content  json.RawMessage `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, false, 0, false, err
	}
	prefill = req.Generate != nil && !*req.Generate
	var latest string
	for _, item := range req.Input {
		if item.ImageURL != "" {
			latest = item.ImageURL
		}
		if len(item.Content) == 0 || item.Content[0] != '[' {
			continue
		}
		var parts []struct {
			Type     string `json:"type"`
			ImageURL string `json:"image_url"`
		}
		if json.Unmarshal(item.Content, &parts) != nil {
			continue
		}
		for _, part := range parts {
			if part.ImageURL != "" {
				latest = part.ImageURL
			}
		}
	}
	if latest == "" {
		return nil, false, len(req.Tools), prefill, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(latest, "data:image/jpeg;base64,"))
	if err != nil {
		return nil, false, len(req.Tools), prefill, err
	}
	return raw, true, len(req.Tools), prefill, nil
}

func (p *fastLoopPeer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Authorization") != "Bearer local" {
		p.badAuth.Add(1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(r.Body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	jpegBytes, hasImage, toolCount, prefill, err := extractLatestJPEG(buf.Bytes())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if toolCount != 0 {
		p.badTools.Add(1)
	}
	phase, nx, ny := phaseBlank, 0, 0
	if hasImage && !prefill {
		phase, nx, ny, err = classifyFastLoopFrame(jpegBytes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	reqID := p.totalReqs.Add(1)
	respID := fmt.Sprintf("resp_%d", reqID)
	msgID := fmt.Sprintf("msg_%d", reqID)

	send := func(evType string, payload any) bool {
		if r.Context().Err() != nil {
			return false
		}
		b, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evType, b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	streamText := func(deltas []string, afterDelta func(int)) bool {
		if !send("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": 0,
			"item": map[string]any{
				"id":      msgID,
				"type":    "message",
				"status":  "in_progress",
				"role":    "assistant",
				"content": []any{},
			},
		}) {
			return false
		}
		if !send("response.content_part.added", map[string]any{
			"type":          "response.content_part.added",
			"item_id":       msgID,
			"output_index":  0,
			"content_index": 0,
			"part":          map[string]any{"type": "output_text", "text": ""},
		}) {
			return false
		}
		var full strings.Builder
		for i, d := range deltas {
			if !send("response.output_text.delta", map[string]any{
				"type":          "response.output_text.delta",
				"item_id":       msgID,
				"output_index":  0,
				"content_index": 0,
				"delta":         d,
			}) {
				return false
			}
			full.WriteString(d)
			if afterDelta != nil {
				afterDelta(i)
			}
		}
		text := full.String()
		if !send("response.output_text.done", map[string]any{
			"type":          "response.output_text.done",
			"item_id":       msgID,
			"output_index":  0,
			"content_index": 0,
			"text":          text,
		}) {
			return false
		}
		if !send("response.content_part.done", map[string]any{
			"type":          "response.content_part.done",
			"item_id":       msgID,
			"output_index":  0,
			"content_index": 0,
			"part":          map[string]any{"type": "output_text", "text": text},
		}) {
			return false
		}
		completedMsg := map[string]any{
			"id":     msgID,
			"type":   "message",
			"status": "completed",
			"role":   "assistant",
			"content": []map[string]any{
				{"type": "output_text", "text": text},
			},
		}
		if !send("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": 0,
			"item":         completedMsg,
		}) {
			return false
		}
		return send("response.completed", map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id":           respID,
				"object":       "response",
				"status":       "completed",
				"service_tier": "default",
				"output":       []any{completedMsg},
			},
		})
	}

	if !send("response.created", map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id":     respID,
			"object": "response",
			"status": "in_progress",
			"output": []any{},
		},
	}) {
		return
	}
	if prefill {
		send("response.completed", map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id":           respID,
				"object":       "response",
				"status":       "completed",
				"service_tier": "default",
				"output":       []any{},
			},
		})
		return
	}

	switch phase {
	case phaseReady:
		p.actionReqs.Add(1)
		if p.firstActionReqAt.CompareAndSwap(0, time.Now().UnixNano()) {
			p.mu.Lock()
			p.firstActionPoint = [2]int{nx, ny}
			p.mu.Unlock()
		}
		deltas := []string{
			fmt.Sprintf("click %d ", nx),
			fmt.Sprintf("%d Strike\n", ny),
			"done\n",
		}
		if streamText(deltas, func(idx int) {
			if idx == 1 {
				p.firstActionDeltaAt.CompareAndSwap(0, time.Now().UnixNano())
			}
		}) {
			p.firstActionDoneAt.CompareAndSwap(0, time.Now().UnixNano())
		}
	case phaseDone:
		p.doneReqs.Add(1)
		streamText([]string{"done\n"}, nil)
	default:
		p.waitReqs.Add(1)
		if phase == phaseWaiting && p.firstWaitStartedAt.CompareAndSwap(0, time.Now().UnixNano()) {
			p.firstWaitOnce.Do(func() { close(p.firstWaitCh) })
			timer := time.NewTimer(p.waitDelay)
			defer timer.Stop()
			select {
			case <-r.Context().Done():
				p.firstWaitCancelled.Store(true)
				p.firstWaitEndedAt.Store(time.Now().UnixNano())
				return
			case <-p.shutdown:
				p.firstWaitEndedAt.Store(time.Now().UnixNano())
				return
			case <-timer.C:
			}
			if streamText([]string{"wait\n"}, nil) {
				p.firstWaitEmittedWait.Store(true)
			}
			p.firstWaitEndedAt.Store(time.Now().UnixNano())
			return
		}
		timer := time.NewTimer(15 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			return
		case <-p.shutdown:
			return
		case <-timer.C:
		}
		streamText([]string{"wait\n"}, nil)
	}
}

type roundRect struct {
	Left   float64 `json:"left"`
	Top    float64 `json:"top"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

type roundClick struct {
	ID      string     `json:"id"`
	Trusted bool       `json:"trusted"`
	Phase   string     `json:"phase"`
	X       float64    `json:"x"`
	Y       float64    `json:"y"`
	At      int64      `json:"at"`
	Perf    float64    `json:"perf"`
	Hit     bool       `json:"hit"`
	Rect    *roundRect `json:"rect"`
}

type roundSnapshot struct {
	Phase       string       `json:"phase"`
	WaitSteps   int          `json:"waitSteps"`
	ReadyAt     int64        `json:"readyAt"`
	ReadyPerf   float64      `json:"readyPerf"`
	ClickedAt   int64        `json:"clickedAt"`
	ClickedPerf float64      `json:"clickedPerf"`
	Clicks      []roundClick `json:"clicks"`
}

type fastLoopTrial struct {
	responsesURL        string
	apiKey              string
	model               string
	fastMode            bool
	timeout             time.Duration
	maxDecisions        int
	maxReadinessToClick time.Duration
	peer                *fastLoopPeer
	advance             func(ctx context.Context, browser *cdp.Client, id string) (time.Time, error)
}

func runFastLoopTrial(t *testing.T, cfg fastLoopTrial) {
	t.Helper()
	fps := stream.FrameRate("openai", fastLoopFPS)
	if fps != fastLoopFPS {
		t.Fatalf("expected FrameRate(%q, %d) = %d, got %g", "openai", fastLoopFPS, fastLoopFPS, fps)
	}
	mon := standard
	pointer, browser, id := desktopPage(t, mon, "testdata/fast_loop.html", "")
	ctx, cancel := context.WithTimeout(t.Context(), cfg.timeout)
	defer cancel()

	focused := func() (*hypr.Window, error) {
		return &hypr.Window{
			Class:   "chromium",
			Title:   "Fast loop round",
			Address: "fixture",
			Size:    [2]int{int(pointer.width), int(pointer.height)},
		}, nil
	}
	hands := fastLoopHands(pointer, focused)

	capture := screen.NewStream(screen.StreamOptions{
		FPSMax: fps,
		FocusedMonitor: func() (hypr.Monitor, error) {
			return mon, nil
		},
		// Any fallback to grim invalidates native Wayland fast-loop measurement.
		OnError: func(err error) { t.Error(err) },
	})
	if err := capture.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer capture.Close()

	var (
		mu                  sync.Mutex
		decisions           int
		decisionFirst       time.Duration
		serviceTier         string
		clickTiming         agent.StreamTiming
		hasClickTiming      bool
		streamErr           error
		waitingPainted      atomic.Bool
		frameNoticedAt      atomic.Int64
		frameNoticeTotal    atomic.Int64
		firstCommandAt      atomic.Int64
		pointChecks         atomic.Int64
		pointCheckTotal     atomic.Int64
		waitToolCalls       atomic.Int64
		disallowedProposals atomic.Int64
	)
	roundDone := make(chan struct{})
	var roundDoneOnce sync.Once
	start := time.Now()
	elapsed := func() time.Duration { return time.Since(start).Round(time.Millisecond) }

	session, err := (stream.OpenAI{ResponsesURL: cfg.responsesURL}).Connect(ctx, stream.SessionConfig{
		APIKey:            cfg.apiKey,
		Model:             cfg.model,
		SystemPrompt:      stream.FastPrompt("", "", ""),
		LiveTranscription: false,
		OpenAIFastMode:    cfg.fastMode,
		ParseCommand:      agent.ParseFastCommand,
		OnDecision: func(m stream.DecisionTiming) {
			mu.Lock()
			defer mu.Unlock()
			decisions++
			t.Logf("%s decision #%d outcome=%s reason=%q elapsed=%s first=%s transport=%s tier=%s calls=%v",
				elapsed(), decisions, m.Outcome, m.Reason,
				m.Elapsed.Round(time.Millisecond), m.First.Round(time.Millisecond),
				m.Transport, m.ServiceTier, m.Calls)
			if m.ServiceTier != "" {
				serviceTier = m.ServiceTier
			}
			if m.Outcome == "completed" && m.First > 0 && (decisionFirst == 0 || slices.Contains(m.Calls, "click")) {
				decisionFirst = m.First
			}
			if cfg.maxDecisions > 0 && decisions >= cfg.maxDecisions {
				cancel()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	text := make(chan string, 1)
	loop := agent.StreamSession{
		Session:       session,
		Screen:        capture,
		Hands:         hands,
		Text:          text,
		GroundClicks:  true,
		MaxSteps:      3,
		FocusedWindow: focused,
		FrameInterval: time.Duration(float64(time.Second) / fps),
		CapturePoint: func(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
			begin := time.Now()
			shot, err := screen.SnapshotJPEG(ctx, mon, screen.Options{})
			pointChecks.Add(1)
			pointCheckTotal.Add(int64(time.Since(begin)))
			return shot, err
		},
		Allow: func(a agent.Action) bool {
			ok := a.Op == "click" && a.Button == input.Left && (a.Count == 0 || a.Count == 1)
			if !ok {
				disallowedProposals.Add(1)
				t.Errorf("disallowed action proposed: op=%q button=%v count=%d", a.Op, a.Button, a.Count)
			}
			return ok
		},
		OnFrame: func(shot *screen.Shot) {
			phase, _, _, err := classifyFastLoopFrame(shot.JPEG)
			if err != nil {
				return
			}
			switch phase {
			case phaseWaiting:
				waitingPainted.Store(true)
			case phaseReady:
				if frameNoticedAt.CompareAndSwap(0, time.Now().UnixNano()) {
					frameNoticeTotal.Store(int64(shot.Timing.Total))
				}
			}
		},
		OnStream: func(e stream.Event) {
			switch e.Kind {
			case stream.EventToolCall:
				if e.Name == "wait" {
					waitToolCalls.Add(1)
				}
				if e.Name != "done" && e.Name != "reply" && e.Name != "yield" && e.Name != "wait" {
					firstCommandAt.CompareAndSwap(0, time.Now().UnixNano())
				}
				t.Logf("%s stream command name=%q id=%q more=%t", elapsed(), e.Name, e.ID, e.MoreInBatch)
			case stream.EventError:
				mu.Lock()
				if streamErr == nil {
					streamErr = e.Err
				}
				mu.Unlock()
				t.Errorf("%s stream error: %v", elapsed(), e.Err)
				cancel()
			}
		},
		OnTiming: func(m agent.StreamTiming) {
			if m.Name == "wait" || m.Wait != nil {
				waitToolCalls.Add(1)
			}
			t.Logf("%s timing name=%q op=%q method=%q exec=%s err=%v",
				elapsed(), m.Name, m.Operation, m.Targeting,
				m.Executed.Sub(m.Received).Round(time.Microsecond), m.Err)
			if m.Name == "click" {
				mu.Lock()
				if !hasClickTiming {
					clickTiming, hasClickTiming = m, true
				}
				mu.Unlock()
			}
		},
		OnEvent: func(e agent.Event) {
			if e.Kind == "done" {
				roundDoneOnce.Do(func() { close(roundDone) })
			}
		},
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- loop.Run(ctx)
		close(runDone)
	}()

	waitFor(t, "initial waiting frame", waitingPainted.Load)
	text <- fastLoopInstruction

	readyAt, err := cfg.advance(ctx, browser, id)
	if err != nil {
		cancel()
		<-runDone
		t.Fatalf("advancing synthetic round: %v", err)
	}

	select {
	case <-roundDone:
		hitCtx, hitCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, hitErr := browser.Eval(hitCtx, id, "window.round.hitPromise")
		hitCancel()
		if hitErr != nil {
			t.Errorf("waiting for trusted click delivery in Chromium: %v", hitErr)
		}
	case runErr := <-runDone:
		t.Fatalf("session ended before round completed: %v", runErr)
	case <-ctx.Done():
		t.Errorf("timed out waiting for fast-loop round completion")
	}

	cancel()
	runErr := <-runDone
	_ = session.Close()

	snapCtx, snapCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer snapCancel()
	rawSnap, snapErr := browser.Eval(snapCtx, id, "window.round.snapshot()")
	if snapErr != nil {
		t.Fatalf("reading Chromium round snapshot: %v", snapErr)
	}
	var snap roundSnapshot
	if err := json.Unmarshal([]byte(rawSnap), &snap); err != nil {
		t.Fatalf("decoding Chromium round snapshot %s: %v", rawSnap, err)
	}

	mu.Lock()
	gotClickTiming := clickTiming
	gotHasClick := hasClickTiming
	gotDecisionFirst := decisionFirst
	gotDecisions := decisions
	gotTier := serviceTier
	gotStreamErr := streamErr
	mu.Unlock()

	if snap.ReadyAt > 0 {
		readyAt = time.UnixMilli(snap.ReadyAt)
	}
	var readinessToClick, wallReadiness, frameNotice, firstCommand, firstCommandFromFrame, clickExec time.Duration
	if snap.ReadyPerf > 0 && snap.ClickedPerf > 0 {
		readinessToClick = time.Duration(math.Round((snap.ClickedPerf - snap.ReadyPerf) * float64(time.Millisecond)))
	}
	if snap.ReadyAt > 0 && snap.ClickedAt > 0 {
		wallReadiness = time.UnixMilli(snap.ClickedAt).Sub(readyAt)
	}
	if ns := frameNoticedAt.Load(); ns > 0 && !readyAt.IsZero() {
		frameNotice = time.Unix(0, ns).Sub(readyAt)
	}
	firstCmdNS := firstCommandAt.Load()
	if firstCmdNS == 0 && gotHasClick && !gotClickTiming.Received.IsZero() {
		firstCmdNS = gotClickTiming.Received.UnixNano()
	}
	if firstCmdNS > 0 && !readyAt.IsZero() {
		firstCommand = time.Unix(0, firstCmdNS).Sub(readyAt)
	}
	if firstCmdNS > 0 && frameNoticedAt.Load() > 0 {
		firstCommandFromFrame = time.Unix(0, firstCmdNS).Sub(time.Unix(0, frameNoticedAt.Load()))
	}
	if gotHasClick {
		clickExec = gotClickTiming.Executed.Sub(gotClickTiming.Received)
	}

	t.Logf("FAST-LOOP METRICS: readiness-to-click=%s (wall=%s) frame-notice=%s (capture=%s) first-command=%s (from-frame=%s, decision-first=%s) click-time=%s (method=%s, point-checks=%d, point-check-total=%s) decisions=%d tier=%s",
		readinessToClick.Round(time.Millisecond),
		wallReadiness.Round(time.Millisecond),
		frameNotice.Round(time.Millisecond),
		time.Duration(frameNoticeTotal.Load()).Round(time.Millisecond),
		firstCommand.Round(time.Millisecond),
		firstCommandFromFrame.Round(time.Millisecond),
		gotDecisionFirst.Round(time.Millisecond),
		clickExec.Round(time.Microsecond),
		gotClickTiming.Targeting,
		pointChecks.Load(),
		time.Duration(pointCheckTotal.Load()).Round(time.Millisecond),
		gotDecisions,
		gotTier,
	)

	if cfg.peer != nil {
		t.Logf("LOCAL PEER: total=%d wait=%d action=%d done=%d first-wait-cancelled=%t first-wait-emitted=%t",
			cfg.peer.totalReqs.Load(), cfg.peer.waitReqs.Load(), cfg.peer.actionReqs.Load(), cfg.peer.doneReqs.Load(),
			cfg.peer.firstWaitCancelled.Load(), cfg.peer.firstWaitEmittedWait.Load())
	}

	if gotStreamErr != nil {
		t.Fatalf("stream error: %v", gotStreamErr)
	}
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		t.Fatalf("unexpected session exit error: %v", runErr)
	}
	if waitToolCalls.Load() != 0 {
		t.Errorf("expected zero explicit wait tool calls, got %d", waitToolCalls.Load())
	}
	if disallowedProposals.Load() != 0 {
		t.Errorf("expected zero disallowed action proposals, got %d", disallowedProposals.Load())
	}

	if cfg.peer != nil {
		if cfg.peer.badAuth.Load() != 0 {
			t.Errorf("local peer saw %d unauthorized requests", cfg.peer.badAuth.Load())
		}
		if cfg.peer.badTools.Load() != 0 {
			t.Errorf("local peer saw %d requests with non-empty tools (fast loop must send no tools)", cfg.peer.badTools.Load())
		}
		if cfg.peer.waitReqs.Load() == 0 {
			t.Error("local peer never received an initial waiting-screen request")
		}
		if cfg.peer.actionReqs.Load() == 0 {
			t.Error("local peer never received a ready-screen actionable request")
		}
		waitEnded := cfg.peer.firstWaitEndedAt.Load()
		actionDelta := cfg.peer.firstActionDeltaAt.Load()
		// The first delayed 'wait' must lose to the newer actionable response:
		// either it was cancelled before emitting 'wait', or the actionable
		// command streamed before the delayed 'wait' completed.
		if cfg.peer.firstWaitEmittedWait.Load() && (actionDelta == 0 || waitEnded == 0 || actionDelta >= waitEnded) {
			t.Errorf("first delayed wait finished before actionable response (waitEnded=%d actionDelta=%d)", waitEnded, actionDelta)
		}
	}

	if snap.Phase != "done" || len(snap.Clicks) != 1 {
		t.Fatalf("expected phase=done and exactly 1 click, got phase=%q clicks=%+v", snap.Phase, snap.Clicks)
	}
	c := snap.Clicks[0]
	if !c.Trusted || !c.Hit || c.ID != "target" || c.Phase != "ready" || c.Rect == nil {
		t.Fatalf("expected one trusted hit on #target during ready phase, got %+v", c)
	}
	if c.X < c.Rect.Left || c.X > c.Rect.Left+c.Rect.Width || c.Y < c.Rect.Top || c.Y > c.Rect.Top+c.Rect.Height {
		t.Fatalf("click point (%.1f, %.1f) outside target rect %+v", c.X, c.Y, *c.Rect)
	}
	if !gotHasClick || gotClickTiming.Err != nil {
		t.Fatalf("expected successful click timing, got has=%t timing=%+v", gotHasClick, gotClickTiming)
	}
	if frameNoticedAt.Load() == 0 {
		t.Error("never noticed ready frame on 30 FPS capture stream")
	}
	if firstCmdNS == 0 {
		t.Error("never observed first actionable command timestamp")
	}
	if snap.ReadyPerf <= 0 || snap.ClickedPerf <= 0 || readinessToClick < 0 {
		t.Fatalf("invalid readiness-to-click %s (readyPerf=%v clickedPerf=%v)", readinessToClick, snap.ReadyPerf, snap.ClickedPerf)
	}
	if cfg.maxReadinessToClick > 0 && readinessToClick >= cfg.maxReadinessToClick {
		t.Fatalf("readiness-to-click %s exceeded %s offline budget", readinessToClick, cfg.maxReadinessToClick)
	}
}

// TestWaylandFastLoop runs an offline fast-loop acceptance test on a private
// headless Sway + Chromium display using the real stream.OpenAI driver,
// agent.StreamSession, 30 FPS native Wayland capture, checked point clicks,
// and a local HTTP SSE peer. Skips unless OMADIVE_WAYLAND_BENCH is set.
func TestWaylandFastLoop(t *testing.T) {
	benchmarkDuration(t)
	peer := newFastLoopPeer(t, fastLoopWaitDelay)
	runFastLoopTrial(t, fastLoopTrial{
		responsesURL:        peer.server.URL,
		apiKey:              "local",
		model:               "loopback-fast-loop",
		timeout:             10 * time.Second,
		maxDecisions:        20,
		maxReadinessToClick: time.Second,
		peer:                peer,
		advance: func(ctx context.Context, browser *cdp.Client, id string) (time.Time, error) {
			// Ensure the first waiting-screen request is in flight and delayed
			// before transitioning the synthetic game round.
			select {
			case <-peer.firstWaitCh:
			case <-ctx.Done():
				return time.Time{}, fmt.Errorf("waiting for first delayed wait request: %w", ctx.Err())
			}
			// Mutate the waiting UI while still not ready, then reveal the
			// ready target so a newer look must beat the delayed wait.
			if _, err := browser.Eval(ctx, id, "window.round.stepWaiting()"); err != nil {
				return time.Time{}, err
			}
			select {
			case <-time.After(80 * time.Millisecond):
			case <-ctx.Done():
				return time.Time{}, ctx.Err()
			}
			raw, err := browser.Eval(ctx, id, "window.round.setReady()")
			if err != nil {
				return time.Time{}, err
			}
			ms, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
			if err != nil || ms <= 0 {
				return time.Time{}, fmt.Errorf("invalid readyAt %q (%v)", raw, err)
			}
			return time.UnixMilli(ms), nil
		},
	})
}

// TestFastLoopTerra explicitly opts into a billable real Terra fast-loop run
// in an isolated private Sway/Chromium desktop using only the synthetic game
// fixture and configured OpenAI key. Never enabled by OMADIVE_WAYLAND_BENCH.
func TestFastLoopTerra(t *testing.T) {
	if os.Getenv("OMADIVE_FAST_TERRA") != "1" {
		t.Skip("set OMADIVE_FAST_TERRA=1 for a billable real Terra fast-loop test")
	}
	cfg, err := config.Load()
	if err != nil || cfg.Provider != "openai" {
		t.Fatal("this test requires OpenAI as the configured provider")
	}
	key := cfg.ResolveProviderKey()
	if key == "" {
		t.Fatal("OpenAI key unavailable")
	}
	runFastLoopTrial(t, fastLoopTrial{
		apiKey:       key,
		model:        cfg.OpenAIModel,
		fastMode:     cfg.OpenAIFastMode,
		timeout:      20 * time.Second,
		maxDecisions: 15,
		advance: func(ctx context.Context, browser *cdp.Client, id string) (time.Time, error) {
			if _, err := browser.Eval(ctx, id, "window.round.startWaiting(250)"); err != nil {
				return time.Time{}, err
			}
			select {
			case <-time.After(900 * time.Millisecond):
			case <-ctx.Done():
				return time.Time{}, ctx.Err()
			}
			raw, err := browser.Eval(ctx, id, "window.round.setReady()")
			if err != nil {
				return time.Time{}, err
			}
			ms, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
			if err != nil || ms <= 0 {
				return time.Time{}, fmt.Errorf("invalid readyAt %q (%v)", raw, err)
			}
			return time.UnixMilli(ms), nil
		},
	})
}
