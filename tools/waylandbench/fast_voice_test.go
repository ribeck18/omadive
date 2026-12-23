//go:build linux

package waylandbench

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
)

// TestFastVoice explicitly opts into one short billable trial measuring the
// latency from spoken phrase end (both actual audio end and server VAD
// speech-end) to the first real action on the fast loop. No live microphone,
// real display, desktop commands, or physical input devices are touched.
func TestFastVoice(t *testing.T) {
	if os.Getenv("OMADIVE_FAST_VOICE") != "1" {
		t.Skip("set OMADIVE_FAST_VOICE=1 for a billable fast voice test")
	}

	// Isolate this test from any ambient desktop session.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WAYLAND_SOCKET", "")
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "")

	pcm, err := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error",
		"-i", "testdata/command.opus", "-t", fastVoicePhraseClip,
		"-ac", "1", "-ar", "16000", "-f", "s16le", "-").Output()
	if err != nil || len(pcm) == 0 {
		t.Fatalf("decoding synthetic audio slice with ffmpeg: %v", err)
	}
	clipDur := pcmDuration(len(pcm))
	voicedEnd := lastVoicedOffset(pcm)

	cfg, err := config.Load()
	if err != nil || cfg.Provider != "openai" {
		t.Fatal("this test requires OpenAI as the configured provider")
	}
	key := cfg.ResolveProviderKey()
	if key == "" {
		t.Fatal("OpenAI key unavailable")
	}

	mon := hypr.Monitor{Name: "HEADLESS-1", Width: 1280, Height: 800, Scale: 1, Focused: true}
	capture, err := newFastVoiceScreen(mon)
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := capture.Start(ctx); err != nil {
		t.Fatal(err)
	}

	var (
		mu                sync.Mutex
		start             atomic.Int64
		testDone          atomic.Bool
		actualVoicedEndAt time.Time
		actualAudioEndAt  time.Time
		speechStartAt     time.Time
		serverSpeechEndAt time.Time
		firstLiveAt       time.Time
		lastLiveAt        time.Time
		lastLiveText      string
		livePartials      int
		finalTranscriptAt time.Time
		finalTranscript   string
		firstActionAt     time.Time
		firstActionDesc   string
		firstActionOp     string
		firstActionArgs   string
		firstActionEarly  bool
		firstActionDuring bool
		firstActionExec   time.Duration
		decisions         int
		errs              []string
		graceTimer        *time.Timer
	)
	start.Store(time.Now().UnixNano())
	defer testDone.Store(true)
	elapsedAt := func(ts time.Time) time.Duration {
		if ts.IsZero() {
			return 0
		}
		return ts.Sub(time.Unix(0, start.Load())).Round(time.Millisecond)
	}
	elapsed := func() time.Duration {
		return time.Since(time.Unix(0, start.Load())).Round(time.Millisecond)
	}

	var desktop *fastVoiceDesktop
	// Stop promptly once we have both the simulated Gmail open and server VAD
	// speech-end + final transcript, with a short grace fallback after opening.
	maybeFinishLocked := func() {
		if desktop == nil || !desktop.opened.Load() || firstActionAt.IsZero() {
			return
		}
		if !serverSpeechEndAt.IsZero() && !finalTranscriptAt.IsZero() {
			if graceTimer != nil {
				graceTimer.Stop()
			}
			cancel()
			return
		}
		if graceTimer == nil {
			graceTimer = time.AfterFunc(2500*time.Millisecond, cancel)
		}
	}
	defer func() {
		mu.Lock()
		if graceTimer != nil {
			graceTimer.Stop()
		}
		mu.Unlock()
	}()

	desktop = &fastVoiceDesktop{
		onAction: func(desc string, at time.Time) {
			mu.Lock()
			defer mu.Unlock()
			if firstActionAt.IsZero() {
				firstActionAt = at
				firstActionDesc = desc
				t.Logf("%s simulated first action: %s", elapsedAt(at), desc)
				maybeFinishLocked()
			}
		},
	}

	prompt := stream.FastPrompt(
		"SUPER+SHIFT+B — Browser\nSUPER+SHIFT+E — Email app\nSUPER+E — Editor",
		"theme list — List installed themes",
		"My usual email service is Gmail.",
	)
	session, err := (stream.OpenAI{}).Connect(ctx, stream.SessionConfig{
		APIKey:            key,
		Model:             cfg.OpenAIModel,
		LiveTranscription: true,
		OpenAIFastMode:    cfg.OpenAIFastMode,
		SystemPrompt:      prompt,
		ParseCommand:      agent.ParseFastCommand,
		LocalCommand:      func(text string) (stream.Event, bool) { return agent.LocalFastCommand(text, nil) },
		OnHeard: func(h stream.Heard) {
			now := time.Now()
			mu.Lock()
			if finalTranscriptAt.IsZero() {
				finalTranscriptAt = now
			}
			finalTranscript = h.Text
			maybeFinishLocked()
			mu.Unlock()
			if !testDone.Load() {
				t.Logf("%s heard continues=%t typed=%t %q", elapsedAt(now), h.Continues, h.Typed, h.Text)
			}
		},
		OnDecision: func(m stream.DecisionTiming) {
			mu.Lock()
			decisions++
			n := decisions
			if m.Outcome == "failed" && m.Reason != "" {
				errs = append(errs, "decision failed: "+m.Reason)
			}
			mu.Unlock()
			if !testDone.Load() {
				t.Logf("%s decision #%d revision=%d outcome=%s reason=%q transport=%s elapsed=%s first=%s tier=%s effort=%s calls=%v words=%q",
					elapsed(), n, m.Revision, m.Outcome, m.Reason, m.Transport,
					m.Elapsed.Round(time.Millisecond), m.First.Round(time.Millisecond),
					m.ServiceTier, m.Effort, m.Calls, m.Words)
			}
			if n >= 6 {
				cancel() // bound billable spend
			}
		},
	})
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
		Allow: func(a agent.Action) bool {
			if desktop.opened.Load() {
				return false
			}
			switch a.Op {
			case "open_url", "browser_navigate":
				return gmailURL(a.URL)
			case "browser_new_window":
				return a.URL == "" || a.URL == "about:blank" || gmailURL(a.URL)
			}
			return false
		},
		OnTiming: func(m agent.StreamTiming) {
			t.Logf("%s timing name=%q op=%q args=%q early=%t during_speech=%t exec=%s err=%v",
				elapsed(), m.Name, m.Operation, m.Arguments, m.Early, m.DuringSpeech,
				m.Executed.Sub(m.Received).Round(time.Microsecond), m.Err)
			mu.Lock()
			defer mu.Unlock()
			if m.Err != nil {
				errs = append(errs, fmt.Sprintf("action %s: %v", m.Name, m.Err))
				return
			}
			if m.Operation == "open_url" || m.Operation == "browser_navigate" || m.Operation == "browser_new_window" {
				if firstActionAt.IsZero() {
					firstActionAt = m.Executed
				}
				if firstActionOp == "" {
					firstActionOp = m.Operation
					firstActionArgs = m.Arguments
					firstActionEarly = m.Early
					firstActionDuring = m.DuringSpeech
					firstActionExec = m.Executed.Sub(m.Received)
				}
				maybeFinishLocked()
			}
		},
		OnStream: func(e stream.Event) {
			now := time.Now()
			switch e.Kind {
			case stream.EventSpeechStart:
				mu.Lock()
				if speechStartAt.IsZero() {
					speechStartAt = now
				}
				mu.Unlock()
				t.Logf("%s speech_start id=%q continues=%t", elapsedAt(now), e.ID, e.Continues)
			case stream.EventLiveTranscript:
				mu.Lock()
				if firstLiveAt.IsZero() {
					firstLiveAt = now
				}
				lastLiveAt = now
				lastLiveText = e.Text
				livePartials++
				mu.Unlock()
				t.Logf("%s live_transcript %q", elapsedAt(now), e.Text)
			case stream.EventSpeechEnd:
				mu.Lock()
				if serverSpeechEndAt.IsZero() {
					serverSpeechEndAt = now
				}
				maybeFinishLocked()
				mu.Unlock()
				t.Logf("%s server_speech_end id=%q", elapsedAt(now), e.ID)
			case stream.EventTranscript:
				if e.Final {
					mu.Lock()
					if finalTranscriptAt.IsZero() {
						finalTranscriptAt = now
					}
					if e.Text != "" {
						finalTranscript = e.Text
					}
					maybeFinishLocked()
					mu.Unlock()
					t.Logf("%s final_transcript %q", elapsedAt(now), e.Text)
				}
			case stream.EventToolCall:
				t.Logf("%s proposed live=%d name=%q args=%s", elapsedAt(now), e.Live, e.Name, string(e.Args))
			case stream.EventLiveUnavailable:
				mu.Lock()
				errs = append(errs, fmt.Sprintf("live unavailable: %v", e.Err))
				mu.Unlock()
				t.Logf("%s live_unavailable: %v", elapsedAt(now), e.Err)
			case stream.EventError:
				mu.Lock()
				errs = append(errs, fmt.Sprintf("stream error: %v", e.Err))
				mu.Unlock()
				t.Errorf("%s stream error: %v", elapsedAt(now), e.Err)
				cancel()
			}
		},
	}

	fed := make(chan struct{})
	start.Store(time.Now().UnixNano())
	t.Logf("phrase clip=%s active_voiced_end=%s pre_roll=%s",
		clipDur.Round(time.Millisecond), voicedEnd.Round(time.Millisecond), pcmDuration(fastVoicePreRollBytes))
	go func() {
		defer close(fed)
		feedTimedPhrase(ctx, audio, pcm, voicedEnd,
			func(at time.Time) {
				mu.Lock()
				actualVoicedEndAt = at
				mu.Unlock()
				t.Logf("%s actual_voiced_end (end of spoken energy in fixture)", elapsedAt(at))
			},
			func(at time.Time) {
				mu.Lock()
				actualAudioEndAt = at
				mu.Unlock()
				t.Logf("%s actual_audio_end (end of fixture phrase clip; trailing silence follows)", elapsedAt(at))
			},
		)
	}()

	runErr := loop.Run(ctx)
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	cancel()
	<-fed

	mu.Lock()
	defer mu.Unlock()
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		errs = append(errs, fmt.Sprintf("session run: %v", runErr))
	}

	fmtDelta := func(from, to time.Time) string {
		if from.IsZero() || to.IsZero() {
			return "n/a"
		}
		return to.Sub(from).Round(time.Millisecond).String()
	}

	t.Logf("FAST-VOICE TIMING: speech_start=%s actual_voiced_end=%s actual_audio_end=%s server_speech_end=%s first_action=%s",
		elapsedAt(speechStartAt), elapsedAt(actualVoicedEndAt), elapsedAt(actualAudioEndAt),
		elapsedAt(serverSpeechEndAt), elapsedAt(firstActionAt))
	t.Logf("FAST-VOICE LATENCY: voiced_end->action=%s audio_end->action=%s server_speech_end->action=%s",
		fmtDelta(actualVoicedEndAt, firstActionAt),
		fmtDelta(actualAudioEndAt, firstActionAt),
		fmtDelta(serverSpeechEndAt, firstActionAt))
	t.Logf("FAST-VOICE TRANSCRIPTS: live_partials=%d first_live=%s last_live=%s (%q) final=%s (%q)",
		livePartials, elapsedAt(firstLiveAt), elapsedAt(lastLiveAt), lastLiveText,
		elapsedAt(finalTranscriptAt), finalTranscript)
	t.Logf("FAST-VOICE SUMMARY: opened=%t action=%q op=%q args=%q early=%t during_speech=%t exec=%s decisions=%d errors=%d (%v)",
		desktop.opened.Load(), firstActionDesc, firstActionOp, firstActionArgs,
		firstActionEarly, firstActionDuring, firstActionExec.Round(time.Microsecond),
		decisions, len(errs), errs)

	if timedOut {
		t.Fatalf("fast voice trial timed out (opened=%t, decisions=%d, errors=%v)", desktop.opened.Load(), decisions, errs)
	}
	if runErr != nil && !errors.Is(runErr, context.Canceled) {
		t.Fatalf("session failed: %v", runErr)
	}
	if !desktop.opened.Load() || firstActionAt.IsZero() {
		t.Fatalf("expected simulated Gmail open action (decisions=%d, final=%q, errors=%v)", decisions, finalTranscript, errs)
	}
	if actualAudioEndAt.IsZero() {
		t.Error("actual end-of-audio was not recorded")
	}
	if serverSpeechEndAt.IsZero() {
		t.Error("server speech-end (VAD commit) was not observed")
	}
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
	const totalBytes = 700 * 32
	const voicedBytes = 500 * 32
	pcm := make([]byte, totalBytes)
	for i := 0; i < voicedBytes; i += 2 {
		v := int16(4000)
		if (i/2)%2 == 1 {
			v = -4000
		}
		binary.LittleEndian.PutUint16(pcm[i:], uint16(v))
	}
	if got := lastVoicedOffset(pcm); got != 500*time.Millisecond {
		t.Fatalf("lastVoicedOffset = %s, want 500ms", got)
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
	if err := d.start("xdg-open", "https://mail.google.com"); err != nil {
		t.Fatalf("expected Gmail open_url simulation to succeed: %v", err)
	}
	if !d.opened.Load() || !strings.Contains(gotDesc, "mail.google.com") {
		t.Fatalf("unexpected open state: opened=%t desc=%q", d.opened.Load(), gotDesc)
	}
}
