package daemon

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/llm"
	"github.com/ribeck18/omadive/internal/screen"
)

// Always-on: every phrase the mic hears is judged by a decision model
// (OpenRouter /decisions, default typesafe/jev-1.16) before it reaches the
// agent, so conversation, media audio and filler never become tasks.

const gateQuestion = "command"

type heardLine struct {
	at   time.Time
	text string
}

type ambientState struct {
	mu     sync.Mutex
	recent []heardLine // last few phrases, for context

	// live transcripts of the current phrase (live_loop)
	utter     int    // counts always-on phrases
	latest    string // newest live transcript of the phrase
	gating    bool   // a gate call on a live transcript is in flight
	gatedAt   int    // words in the live transcript the gate last said "not a command" to (0: none)
	finalized bool   // the phrase has ended
	liveUtter int    // the phrase a live session owns
}

func (a *ambientState) context(now time.Time) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.contextLocked(now)
}

func (a *ambientState) contextLocked(now time.Time) []string {
	var out []string
	for _, h := range a.recent {
		if now.Sub(h.at) < 45*time.Second {
			out = append(out, h.text)
		}
	}
	return out
}

func (a *ambientState) add(text string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recent = append(a.recent, heardLine{now, text})
	if len(a.recent) > 3 {
		a.recent = a.recent[len(a.recent)-3:]
	}
}

// fillers are phrases Parakeet produces from noise, or that are never commands.
var fillers = map[string]bool{
	"yeah": true, "yes": true, "yep": true, "no": true, "nope": true, "mm": true, "mhm": true,
	"hmm": true, "uh": true, "um": true, "oh": true, "ah": true, "okay": true, "ok": true,
	"right": true, "so": true, "huh": true, "wow": true, "thanks": true, "thank you": true,
	"bye": true, "hi": true, "hello": true, "the": true, "and": true, "i": true,
}

// worthJudging drops phrases that cannot be commands before paying for a decision.
func worthJudging(text string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	t = strings.TrimFunc(t, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if t == "" || fillers[t] {
		return false
	}
	letters := 0
	for _, r := range t {
		if unicode.IsLetter(r) {
			letters++
		}
	}
	return letters >= 3
}

func (d *Daemon) gateRequest(text string, recent []string) llm.DecisionRequest {
	st := d.snapshot()
	state := map[string]any{
		"heard": text,
		"situation": "Speech captured by an always-on microphone at a desktop computer. " +
			"A voice assistant can operate the computer (open apps and websites, click, type, run commands). " +
			"The person may also be talking to someone else, on a call, thinking aloud, or media may be playing.",
	}
	if len(recent) > 0 {
		state["speech_just_before"] = recent
	}
	if st.State != "idle" && st.State != "error" {
		state["assistant_status"] = "currently working on: " + st.Transcript
	} else if st.Reply != "" && time.Since(time.UnixMilli(st.Since)) < time.Minute {
		state["assistant_last_message"] = st.Reply
	}
	if w, err := d.hypr.ActiveWindow(); err == nil && w != nil {
		state["focused_window"] = clip(w.Class+" — "+w.Title, 100)
	}
	return llm.DecisionRequest{
		Model: d.cfg.GateModel,
		State: state,
		Questions: map[string]llm.Question{gateQuestion: {
			Type: "noul",
			Instructions: "Is the speaker giving an instruction or request to the computer assistant, " +
				"as opposed to talking to another person, thinking aloud, or background audio?",
			Criteria: map[string]string{
				"true":  "A complete request for the computer to do something, or to stop",
				"false": "Conversation, narration, media or call audio, filler, or incomplete speech",
			},
		}},
	}
}

// onHeard handles one always-on phrase.
func (d *Daemon) onHeard(text string, addressed bool) {
	d.setState("", func(s *ipc.Status) { s.Hearing = false })
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	now := time.Now()
	recent := d.amb.context(now)
	d.amb.add(text, now)
	if addressed { // "Omadive, ..." needs no gate
		go d.runTask(text, nil, nil)
		return
	}
	if !worthJudging(text) {
		d.server.Publish(ipc.Event{Type: "heard", Text: text, Value: 0})
		return
	}

	// Take the screenshot while the gate decides; it is turn 1's view.
	shotCh := make(chan *screen.Shot, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		s, _ := d.shoot(ctx)
		shotCh <- s
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	res, err := d.llm.Decide(ctx, d.gateRequest(text, recent))
	cancel()
	if err != nil {
		log.Printf("gate %s: %v (ignoring %q)", d.cfg.GateModel, err, clip(text, 60))
		d.server.Publish(ipc.Event{Type: "error", Message: "always-on gate: " + friendly(err)})
		return
	}
	p, ok := res.Prob(gateQuestion)
	log.Printf("gate %.2f in %s: %q", p, res.Elapsed.Round(time.Millisecond), clip(text, 80))
	d.server.Publish(ipc.Event{Type: "heard", Text: text, Value: p})
	if !ok || p < d.cfg.GateThreshold {
		return
	}
	go d.runTask(text, shotCh, nil)
}

func (d *Daemon) setAlwaysOn(on bool) {
	d.mu.Lock()
	eng := d.voice
	d.mu.Unlock()
	if eng != nil {
		eng.SetAlwaysOn(on)
	}
	d.setState("", func(s *ipc.Status) {
		s.AlwaysOn = on
		if !on {
			s.Hearing = false
		}
	})
	log.Printf("always-on %v", on)
}
