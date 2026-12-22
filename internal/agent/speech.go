package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

// One request owns all work queued from the same speech or text. Only the
// ordered executor touches progress, the click history, or lastVisual.
type desktopRequest struct {
	ctx                context.Context
	cancel             context.CancelFunc
	progress           []Action
	lastVisual         time.Time
	clicks             clickHistory
	handoffPending     atomic.Bool
	stopEarly          context.CancelFunc // dispatch can stop a lookup on a final correction
	changedSinceSpeech bool
	expectedSite       string
}

func newDesktopRequest(parent context.Context) *desktopRequest {
	ctx, cancel := context.WithCancel(parent)
	return &desktopRequest{ctx: ctx, cancel: cancel}
}

type speechTurn struct {
	ctx          context.Context
	cancel       context.CancelFunc
	planCtx      context.Context
	stopPlan     context.CancelFunc
	id, text     string
	batch        streamBatch
	issued       []Action
	asked, plans int
}

func (r *streamRun) beginSpeech(id string) {
	if _, ok := r.Session.(stream.SpeechFinalizer); !ok {
		return
	}
	if state, ok := r.Session.(interface{ LiveTranscription() bool }); ok && !state.LiveTranscription() {
		return
	}
	ctx, cancel := context.WithCancel(r.request.ctx)
	planCtx, stopPlan := context.WithCancel(ctx)
	r.speech = &speechTurn{id: id, ctx: ctx, cancel: cancel, planCtx: planCtx, stopPlan: stopPlan}
	r.request.stopEarly = cancel
}

func (r *streamRun) speechMatches(id string) bool {
	// Match actual transport boundaries. A correction already queued
	// before key-up can reach dispatch after the microphone pump stops.
	return r.speech != nil && id == r.speech.id
}

func (r *streamRun) finishSpeech(ctx context.Context, id string) error {
	t := r.speech
	if t == nil || id == "" || t.id != "" && id != t.id || t.id == "" && r.speaking.Load() {
		return nil
	}
	t.stopPlan()
	r.speech = nil
	r.request.handoffPending.Store(true)
	// The barrier uses the same FIFO as desktop input. A completion on the
	// wire cannot race an in-flight launch or create a duplicate draft.
	select {
	case r.jobs <- &streamJob{request: r.request, ctx: r.request.ctx, finalize: id}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	default:
		return errors.New("stream: desktop queue full at speech handoff")
	}
}

func (r *streamRun) handoff(ctx context.Context, j *streamJob) error {
	var completed []string
	for _, a := range j.request.progress {
		completed = append(completed, a.Summary())
	}
	if len(completed) > 0 {
		// Let the screen catch up to a late click. Don't depend on a new
		// image for a static desktop or stall the microphone while waiting.
		deadline := j.request.lastVisual.Add(350 * time.Millisecond)
		for !r.freshAfter(j.request.lastVisual) && time.Now().Before(deadline) {
			if err := j.ctx.Err(); err != nil {
				return nil
			}
			sleepCtx(j.ctx, 10*time.Millisecond)
		}
	}
	if j.ctx.Err() != nil {
		return nil
	}
	j.request.handoffPending.Store(false)
	return r.Session.(stream.SpeechFinalizer).FinalizeSpeech(ctx, j.finalize, strings.Join(completed, "\n"))
}

// Stop interpreting speech as instructions once dictation, negation or a
// correction begins. The primary model still receives the complete audio.
var (
	speechStop      = regexp.MustCompile(`(?i)(?:^|[,;.!]\s*|\b(?:and|actually)\s+)(?:never ?mind|cancel that|stop now|abort that)[.!? ]*$`)
	speechHold      = regexp.MustCompile(`(?i)\b(?:do not|don['’]?t|not|never|actually|instead|wait|hold on|if|unless|maybe|without|until|before|cancel|stop)\b`)
	speechDictation = regexp.MustCompile(`(?i)\b(?:subject|body|say|saying|says|type|enter|write the following|message reads|quote|dictate|titled|called)\b`)
	speechPrefix    = regexp.MustCompile(`(?i)^(?:hey\s+)?(?:omadive[ ,]+)?(?:(?:can|could|would|will) you\s+)?(?:please\s+)?`)
	openPrefix      = regexp.MustCompile(`(?i)^(?:open(?: up)?|go to|navigate to|pull up|bring up|launch|switch to|visit|show me|start) (?:my |the )?(.+)$`)
	controlPrefix   = regexp.MustCompile(`(?i)^(?:click|press|hit|tap|select|go to|switch to) (?:on )?(?:the |my )?(.+?)(?: button| tab)?$`)
	clause          = regexp.MustCompile(`(?i)\s*(?:[,;!?]|\.\s+|\s+(?:(?:and\s+)?then|and|now)\s+)\s*`)
	draftPrefix     = regexp.MustCompile(`(?i)^(?:(?:(?:start|begin)\s+)?(?:compos(?:e|ing)|draft(?:ing)?|writ(?:e|ing)|creat(?:e|ing))\s+(?:(?:a|an|the|new)\s+)*(?:e-?mail|message|draft)|(?:start|open) (?:an? |the )?new (?:e-?mail|message|draft)|(?:click|press|hit|select|tap) (?:on )?(?:the )?compose)$`)
)

// partial acts on complete, unambiguous commands as soon as they appear.
// Repeated cumulative transcripts don't cost another action. Unrecognized
// wording can also be interpreted out of band, subject to the same rules.
func (r *streamRun) partial(text string) (stop bool) {
	t := r.speech
	text = strings.TrimSpace(speechPrefix.ReplaceAllString(strings.Join(strings.Fields(text), " "), ""))
	commands := strings.TrimSpace(speechDictation.Split(text, 2)[0])
	if kind, _ := MatchLocal(text, nil); kind == LocalStop || speechStop.MatchString(commands) {
		return true
	}
	if text == "" || t.ctx.Err() != nil || text == t.text {
		return false
	}
	t.text = text
	if speechHold.MatchString(commands) {
		t.cancel()
		return false
	}
	parts := clause.Split(commands, -1)
	for index, part := range parts {
		part = strings.Trim(strings.ToLower(part), " .,!?")
		if part == "" || part == "and" || part == "then" {
			continue
		}
		part = strings.TrimPrefix(strings.TrimPrefix(part, "and "), "then ")
		if m := openPrefix.FindStringSubmatch(part); m != nil {
			// A continuation such as "open Gmail start composing" can
			// arrive without punctuation in transcription deltas.
			name, rest, more := strings.Cut(m[1], " start ")
			// "Google" by itself is also the first word of Drive,
			// Calendar, Docs, etc. Wait for the next word or a boundary.
			if index == len(parts)-1 && !more && ambiguousBrand(name) {
				return false
			}
			if a, ok := r.openSpoken(name); ok {
				if len(t.issued) > 0 && actionIdentity(t.issued[0]) != actionIdentity(a) {
					t.stopPlan()
					return false
				}
				r.offerEarly(a)
				if !more {
					continue
				}
				part = rest
			}
		}
		if explicitDraft(part) {
			r.offerEarly(Action{Op: "click", Label: "Compose", Normalized: true, Count: 1})
			return false
		}
		if m := controlPrefix.FindStringSubmatch(part); m != nil && safeNavigationLabel(m[1]) {
			r.offerEarly(Action{Op: "click", Label: m[1], Normalized: true, Count: 1})
			continue
		}
		break // never promote quoted or dependent text to a new command
	}

	// For more conversational wording ask the live model for an independent
	// decision. Don't keep asking about a resolved command or dictated data.
	if commands != text || t.plans >= 3 || !directCommand.MatchString(commands) {
		return false
	}
	if _, ok := r.Session.(stream.Previewer); !ok {
		return false
	}
	words := len(strings.Fields(commands))
	if words < 3 || words-t.asked < 3 || len(t.issued) > 0 && len(navVerb.FindAllStringIndex(commands, -1)) <= len(t.issued) {
		return false
	}
	t.asked, t.plans = words, t.plans+1
	p := planRequest{turn: t, text: commands}
	select {
	case <-r.plans:
	default:
	}
	r.plans <- p
	return false
}

func ambiguousBrand(name string) bool {
	return name == "google" || name == "microsoft"
}

func explicitDraft(part string) bool {
	part, _, _ = strings.Cut(part, " to ")
	part, _, _ = strings.Cut(part, " for ")
	part = strings.TrimSuffix(part, " button")
	return draftPrefix.MatchString(part)
}

func safeNavigationLabel(label string) bool {
	switch strings.ToLower(label) {
	case "inbox", "search", "new tab", "new message", "new draft", "drafts", "calendar", "settings", "home",
		"files", "downloads", "documents", "bookmarks", "history", "preferences", "notifications", "sent", "starred", "contacts":
		return true
	}
	return false
}

func (r *streamRun) openSpoken(name string) (Action, bool) {
	name = strings.TrimSpace(strings.ToLower(name))
	if name == "g mail" || name == "g-mail" {
		name = "gmail"
	}
	if host := knownSites[name]; host != "" && name != "x" {
		return Action{Op: "open_url", URL: host}, true
	}
	// Never guess an app from a substring. Never send a query string,
	// recipient, deep link, executable or arbitrary URL from partial speech.
	if app, score := FindApp(r.Hands.Apps, name); score == 1 && len(name) > 1 {
		return Action{Op: "launch", App: app.Name}, true
	}
	if m := reGoTo.FindStringSubmatch("open " + name); m != nil && !strings.Contains(m[1], "/") && strings.EqualFold(m[1], name) {
		return Action{Op: "open_url", URL: name}, true
	}
	return Action{}, false
}

func (r *streamRun) offerEarly(a Action) {
	t := r.speech
	if t.ctx.Err() != nil || (r.MaxSteps > 0 && r.steps >= r.MaxSteps) ||
		(r.Allow != nil && !r.Allow(a)) {
		return
	}
	for _, prev := range t.issued {
		// Navigation within one application only. Leave cross-app
		// dependencies and repeated clicks to the full request.
		if a.Op != "click" || actionIdentity(prev) == actionIdentity(a) {
			return
		}
	}
	j := &streamJob{request: r.request, ctx: t.ctx, batch: &t.batch, early: true, action: a, step: r.steps + 1,
		timing: StreamTiming{Name: a.Op, Received: time.Now(), Early: true}}
	if frame := r.last.Load(); frame != nil {
		j.shot = frame.shot
		j.timing.FrameStarted, j.timing.FrameSent = frame.shot.StartedAt, frame.at
	}
	select {
	case r.jobs <- j:
		t.issued = append(t.issued, a)
		r.steps++
	default: // the final audio still contains the entire instruction
	}
}

func actionIdentity(a Action) string {
	switch a.Op {
	case "click":
		if a.Label != "" {
			return "click " + strings.ToLower(strings.Join(strings.Fields(a.Label), " "))
		}
	case "browser_navigate", "open_url":
		target, err := normalizeURL(a.URL)
		if err != nil {
			return ""
		}
		u, _ := url.Parse(target)
		host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
		root := u.Path == "" || u.Path == "/" || host == "mail.google.com" && (u.Path == "/mail" || u.Path == "/mail/")
		if root && u.RawQuery == "" && (u.Fragment == "" || host == "mail.google.com" && u.Fragment == "inbox") {
			return "site " + host
		}
	case "launch":
		if host := knownSites[strings.ToLower(a.App)]; host != "" {
			return "site " + host
		}
		return "app " + normalize(a.App)
	}
	return ""
}

func (d *desktopRequest) alreadyPerformed(a Action) bool {
	if d.changedSinceSpeech && a.Op != "click" {
		return false
	}
	key := actionIdentity(a)
	if key == "" {
		return false
	}
	for _, done := range d.progress {
		if key == actionIdentity(done) {
			return true
		}
	}
	return false
}

// Plan on a separate worker. Never make audio, cancellation, or a locally
// understood command wait for inference. One pending snapshot is enough.
type planRequest struct {
	turn *speechTurn
	text string
}
type planAnswer struct {
	planRequest
	op, target string
}

var earlyTool = stream.ToolDecl{
	Name: "prepare", Description: "Suggest one explicitly requested reversible action, or wait.",
	Parameters: map[string]any{
		"type": "object", "properties": map[string]any{
			"op":     map[string]any{"type": "string", "enum": []string{"open", "click", "wait"}},
			"target": map[string]any{"type": "string"},
		}, "required": []string{"op", "target"},
	},
}

func (r *streamRun) plan(ctx context.Context) error {
	planner, ok := r.Session.(stream.Previewer)
	if !ok {
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case p := <-r.plans:
			if p.turn.planCtx.Err() != nil {
				continue
			}
			check, cancel := context.WithTimeout(p.turn.planCtx, 1800*time.Millisecond)
			data, err := planner.Preview(check, stream.PreviewRequest{
				Text: p.text, Tool: earlyTool,
				Instructions: "The user is still talking. Use prepare only. For an explicit request to open or focus an installed app or a website, return open and its exact spoken name. For an explicit request to start an email draft return click and Compose. For an explicitly requested navigation control return click and its exact name. Never infer email service, recipients or content. Wait for ambiguity, negation, conditionals, questions about how to do things, dictation and other requests.",
			})
			cancel()
			var out struct{ Op, Target string }
			if err != nil || json.Unmarshal(data, &out) != nil || out.Op == "wait" {
				continue
			}
			select {
			case r.proposals <- planAnswer{p, out.Op, strings.TrimSpace(out.Target)}:
			case <-p.turn.planCtx.Done():
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

var (
	directCommand = regexp.MustCompile(`(?i)^(?:open|show|visit|launch|bring|switch|go|head|navigate|pull|take|click|hit|press|tap|select|get|load|start|check|compose|draft|write|create|begin)\b`)
	draftNoun     = regexp.MustCompile(`(?i)\b(?:email|e-mail|message)\b`)
	moreCommands  = regexp.MustCompile(`(?i)^(?:[,;.!?]|\s+(?:and|then|now)\b)`)
	navVerb       = regexp.MustCompile(`(?i)\b(open|show|visit|launch|bring|switch|go|head|navigate|pull|take|click|hit|press|tap|select|get|load|start|check)\b`)
	draftVerb     = regexp.MustCompile(`(?i)\b(compose|composing|draft|drafting|write|writing|new (?:e-?mail|message))\b`)
)

func (r *streamRun) acceptProposal(p planAnswer) {
	t := r.speech
	if t == nil || p.turn != t || t.planCtx.Err() != nil || !strings.HasPrefix(t.text, p.text) ||
		!validTarget(p.target) || !directCommand.MatchString(p.text) {
		return
	}
	if suffix := strings.TrimPrefix(t.text, p.text); suffix != "" && !moreCommands.MatchString(suffix) {
		return // e.g. "Google" became "Google Drive"
	}
	// The only thing a proposal can select is a named app/site that
	// occurred verbatim, or a locally recognized navigation control.
	words := " " + strings.ToLower(strings.Join(strings.FieldsFunc(p.text, func(c rune) bool {
		return strings.ContainsRune(" ,;!?", c)
	}), " ")) + " "
	target := strings.ToLower(p.target)
	named := strings.Contains(words, " "+target+" ")
	switch p.op {
	case "open":
		// A preview must not truncate a longer product name like
		// "Google Drive" to the first word and launch a different site.
		if named && !ambiguousBrand(target) && navVerb.MatchString(p.text) {
			if a, ok := r.openSpoken(p.target); ok {
				r.offerEarly(a)
			}
		}
	case "click":
		switch target {
		case "compose":
			if !draftVerb.MatchString(p.text) || !draftNoun.MatchString(p.text) ||
				strings.Contains(words, " open the email ") || strings.Contains(words, " open the draft ") {
				return
			}
		default:
			if !safeNavigationLabel(target) || !named || !navVerb.MatchString(p.text) {
				return
			}
		}
		r.offerEarly(Action{Op: "click", Label: p.target, Normalized: true, Count: 1})
	}
}
