package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/llm"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// Settings tune the loop.
type Settings struct {
	Model         string
	DeepModel     string
	Reasoning     string // none|low|medium|high for the fast model
	DeepReasoning string
	MaxSteps      int // zero for unlimited
	ProviderSort  string
	ProviderOrder []string
	MaxTokens     int
	Live          bool // the live loop is in use (decides what Prime caches)
}

// Event reports progress to the daemon/UI.
type Event struct {
	Kind    string // state | action | reply | step | usage | error
	State   string // thinking | acting
	Op      string
	Summary string
	Text    string
	Step    int
	Model   string
	X, Y    *float64 // action: pointer target, global logical coordinates
}

// Env describes the desktop around the screenshot for the model.
type Env struct {
	ActiveWindow string // "class — title"
	Browser      bool   // CDP available
}

// Agent is the drive-mode loop.
type Agent struct {
	LLM      *llm.Client
	Settings Settings
	Hands    *Hands
	Shoot    func(ctx context.Context) (*screen.Shot, error)
	Describe func(ctx context.Context) Env
	OnEvent  func(Event)
	OnTiming func(StreamTiming)
	// Pins keeps each model on the first provider that served it, when
	// Settings.ProviderOrder is empty. nil: pins live in memory only.
	Pins *ProviderPins

	mu         sync.Mutex
	system     string
	liveSystem string
	variants   map[string]int // model -> working reasoning variant index
	lastTask   string
	lastSay    string
}

// SetSystem replaces the cached system prompts (e.g. after binds change).
// The live loop's prompt has the same base as s when set this way.
func (a *Agent) SetSystem(s string) {
	a.mu.Lock()
	a.system = s
	a.liveSystem = s
	a.mu.Unlock()
}

// SetPrompts builds both system prompts (classic turns and live loop) from
// the user's keybind cheat sheet and the Omarchy command catalog.
func (a *Agent) SetPrompts(cheatsheet, catalog string) {
	a.mu.Lock()
	a.system = BuildSystem(cheatsheet, catalog)
	a.liveSystem = BuildLiveSystem(cheatsheet, catalog)
	a.mu.Unlock()
}

func (a *Agent) emit(e Event) {
	if a.OnEvent != nil {
		a.OnEvent(e)
	}
}

// ErrUserMoved cancels a task when the user grabs the mouse.
var ErrUserMoved = errors.New("stopped: you moved the mouse")

// Result summarizes a finished task.
type Result struct {
	Say   string
	Steps int
	Done  bool
}

type actArgs struct {
	Actions  []json.RawMessage `json:"actions"`
	Say      string            `json:"say"`
	Done     bool              `json:"done"`
	Escalate bool              `json:"escalate"`
}

// The OpenRouter tool and line protocols share the same destination and
// action history as direct providers. A zero revision means final input.
func (d *desktopRequest) execClassic(ctx context.Context, agent *Agent, a Action, shot *screen.Shot, heard string, revision uint64) (out string, err error) {
	h := agent.Hands
	timing := StreamTiming{Early: revision != 0, Received: time.Now()}
	if agent.OnTiming != nil {
		// The JSON protocol can supply arbitrary strings in "op".
		// Keep those out of diagnostics, too.
		defer func() {
			timing.Executed, timing.Err = time.Now(), err
			timing.Failure = failureReason(err)
			timing.Operation = "invalid"
			if slices.Contains(ops, a.Op) {
				timing.Operation = a.Op
				timing.Arguments = actionArguments(a)
			}
			agent.OnTiming(timing)
		}()
	}
	a, err = canonicalBrowserAction(a)
	if err != nil {
		return "", err
	}
	a.focusedOnly = true
	a, err = d.prepareBrowser(ctx, h, a)
	if err != nil {
		return "", err
	}
	if revision != 0 && d.repeatedLive(a, heard, revision) || revision == 0 && d.alreadyPerformed(a) {
		timing.Replayed = true
		return stream.ResultAlreadyPerformed, nil
	}
	var origin *hypr.Window
	if navigationAction(a) && h.FocusedWindow != nil {
		origin, _ = h.FocusedWindow()
		if a.Op == "browser_navigate" && a.browserWindow == nil {
			a.browserWindow = origin
		}
	}
	if a.Op == "browser_new_window" {
		out, err = d.execBrowser(ctx, h, a)
	} else {
		out, err = h.Exec(ctx, a, shot)
	}
	if err == nil && a.Op != "browser_elements" && a.Op != "browser_eval" && a.Op != "wait" {
		d.lastInstruction, d.lastRevision = heard, revision
		d.changedSinceSpeech = revision == 0
		d.afterAction(ctx, h, a, origin)
	}
	return out, err
}

// Run drives the desktop until the task is done, MaxSteps is hit, or ctx ends.
// first may be a screenshot taken while the user was still speaking.
func (a *Agent) Run(ctx context.Context, task string, first *screen.Shot) (Result, error) {
	a.mu.Lock()
	system := a.system
	prevTask, prevSay := a.lastTask, a.lastSay
	a.mu.Unlock()

	maxSteps := a.Settings.MaxSteps
	desktop := newDesktopRequest(ctx)
	defer desktop.cancel()
	shot := first
	if shot == nil || time.Since(shot.TakenAt) > 3*time.Second {
		var err error
		if shot, err = a.Shoot(ctx); err != nil {
			return Result{}, fmt.Errorf("screenshot: %w", err)
		}
	}

	msgs := []llm.Message{{Role: "system", Content: []llm.Part{{Type: "text", Text: system, CacheControl: llm.Ephemeral}}}}
	intro := "Request: " + task
	if prevTask != "" {
		intro = fmt.Sprintf("Previous request: %q (you said: %q)\n%s", clip(prevTask, 200), clip(prevSay, 200), intro)
	}
	msgs = append(msgs, a.userTurn(ctx, intro, shot, 1))

	model := a.Settings.Model
	deep := false
	sameScreens := 0
	var res Result
	defer func() {
		a.mu.Lock()
		a.lastTask, a.lastSay = task, res.Say
		a.mu.Unlock()
	}()

	for step := 1; maxSteps == 0 || step <= maxSteps; step++ {
		res.Steps = step
		a.emit(Event{Kind: "step", Step: step, Model: model})
		a.emit(Event{Kind: "state", State: "thinking", Step: step})

		// Execute actions in order as they stream in.
		queue := make(chan json.RawMessage, 64)
		var results []string
		var execErr error
		var lastOp string
		execDone := make(chan struct{})
		curShot := shot
		go func() {
			defer close(execDone)
			n := 0
			for raw := range queue {
				n++
				if ctx.Err() != nil || execErr != nil {
					continue
				}
				act, err := parseAction(raw)
				if err != nil {
					results = append(results, fmt.Sprintf("%d. ERROR decoding action: %v", n, err))
					execErr = err
					continue
				}
				if n == 1 {
					a.emit(Event{Kind: "state", State: "acting", Step: step})
				}
				ev := Event{Kind: "action", Op: act.Op, Summary: act.Summary()}
				if gx, gy, ok := PointerTarget(act, curShot); ok {
					ev.X, ev.Y = &gx, &gy
				}
				a.emit(ev)
				out, err := desktop.execClassic(ctx, a, act, curShot, task, 0)
				lastOp = act.Op
				if err != nil {
					results = append(results, fmt.Sprintf("%d. %s: ERROR %v", n, act.Op, err))
					execErr = err
				} else {
					results = append(results, fmt.Sprintf("%d. %s: %s", n, act.Op, out))
				}
				// Ops that can change focus or workspace may have the
				// compositor warp the cursor. Warps that land later (the
				// focus runs in the background) are told apart by the
				// mouse watcher.
				switch act.Op {
				case "key", "launch", "omarchy", "open_url", "browser_navigate", "browser_new_window", "shell":
					a.Hands.Rebaseline()
				}
			}
		}()

		streamer := newActionStreamer()
		h := llm.Handler{OnToolArgs: func(i int, name, frag string) {
			if name != "" && name != "act" {
				return
			}
			for _, raw := range streamer.Feed(frag) {
				queue <- raw
			}
		}}
		out, err := a.complete(ctx, model, deep, msgs, []llm.Tool{ActTool()}, h, a.Settings.MaxTokens)
		if err != nil {
			close(queue)
			<-execDone
			return res, err
		}
		args, call := decodeAct(out)
		// Run anything the streamer couldn't (e.g. non-streamed arguments).
		for i := streamer.Emitted(); i < len(args.Actions); i++ {
			queue <- args.Actions[i]
		}
		close(queue)
		<-execDone
		if err := ctx.Err(); err != nil {
			if c := context.Cause(ctx); c != nil {
				return res, c
			}
			return res, err
		}

		say := strings.TrimSpace(args.Say)
		if call == nil && say == "" {
			say = strings.TrimSpace(out.Content)
		}
		if say != "" && execErr == nil {
			res.Say = say
			a.emit(Event{Kind: "reply", Text: say})
		}
		if call == nil { // plain text answer
			res.Done = true
			return res, nil
		}

		// Record the assistant turn and the tool result.
		var content any
		if out.Content != "" {
			content = out.Content
		}
		msgs = append(msgs, llm.Message{Role: "assistant", Content: content, ToolCalls: []llm.ToolCall{*call}, ReasoningDetails: out.ReasoningDetails})
		resultText := strings.Join(results, "\n")
		failed := execErr != nil
		op := lastOp
		if resultText == "" {
			resultText = "no actions"
		}

		if args.Done && !failed {
			res.Done = true
			return res, nil
		}
		if len(args.Actions) == 0 && say != "" && !args.Escalate {
			// The model asked something or reported a blocker: hand back to the user.
			return res, nil
		}
		if args.Escalate && !deep && a.Settings.DeepModel != "" {
			deep = true
			model = a.Settings.DeepModel
		}

		// Let the screen settle, then look again.
		if !failed {
			sleepCtx(ctx, settle(op))
		}
		next, err := a.Shoot(ctx)
		if err != nil {
			return res, fmt.Errorf("screenshot: %w", err)
		}
		if !failed && screen.Distance(next.Hash, shot.Hash) <= 1 && (op == "launch" || op == "open_url" || op == "omarchy") {
			sleepCtx(ctx, 400*time.Millisecond) // slow app start: give it one more beat
			if n2, err := a.Shoot(ctx); err == nil {
				next = n2
			}
		}
		if screen.Distance(next.Hash, shot.Hash) <= 1 {
			sameScreens++
		} else {
			sameScreens = 0
		}
		if sameScreens >= 2 && !deep && a.Settings.DeepModel != "" {
			deep = true
			model = a.Settings.DeepModel
		}
		shot = next
		note := ""
		if failed {
			note = " The batch stopped at the first error. Inspect this screen and recover the remaining steps."
		}
		msgs = append(msgs, llm.Message{Role: "tool", ToolCallID: call.ID, Content: resultText})
		msgs = append(msgs, a.userTurn(ctx, "Screen after your actions."+note, shot, step+1))
		trimImages(msgs, 6)
	}
	return res, fmt.Errorf("stopped after %d steps", maxSteps)
}

// userTurn builds a user message with context and the screenshot, and moves
// the rolling cache breakpoint onto it.
func (a *Agent) userTurn(ctx context.Context, text string, shot *screen.Shot, step int) llm.Message {
	var env Env
	if a.Describe != nil {
		env = a.Describe(ctx)
	}
	var sb strings.Builder
	sb.WriteString(text)
	fmt.Fprintf(&sb, "\nStep %d. Screenshot %dx%d.", step, shot.Width, shot.Height)
	if env.ActiveWindow != "" {
		sb.WriteString(" Focused window: " + env.ActiveWindow + ".")
	}
	if env.Browser {
		sb.WriteString(" Browser control: available.")
	}
	img := llm.JPEG(base64.StdEncoding.EncodeToString(shot.JPEG))
	img.CacheControl = llm.Ephemeral
	return llm.Message{Role: "user", Content: []llm.Part{llm.Text(sb.String()), img}}
}

// trimImages keeps the newest max screenshots and the cache breakpoint only
// on the last user turn (Anthropic allows four breakpoints per request).
func trimImages(msgs []llm.Message, max int) {
	seen := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		parts, ok := msgs[i].Content.([]llm.Part)
		if !ok || msgs[i].Role != "user" {
			continue
		}
		for j := range parts {
			if parts[j].Type != "image_url" {
				continue
			}
			seen++
			if seen > 1 {
				parts[j].CacheControl = nil
			}
			if seen > max {
				parts[j] = llm.Text("[older screenshot removed]")
			}
		}
	}
}

func decodeAct(out *llm.Result) (actArgs, *llm.ToolCall) {
	var args actArgs
	for i := range out.ToolCalls {
		tc := out.ToolCalls[i]
		if tc.Function.Name != "act" {
			continue
		}
		raw := tc.Function.Arguments
		if strings.TrimSpace(raw) == "" {
			raw = "{}"
		}
		_ = json.Unmarshal([]byte(raw), &args)
		return args, &tc
	}
	return args, nil
}

// reasoning variants to try per setting, in order; the first one a model
// accepts is remembered.
func reasoningVariants(level string) []*llm.Reasoning {
	f := false
	switch level {
	case "", "none", "off":
		// Haiku 5.5 on OpenRouter takes effort "none" (and defaults to medium
		// thinking when the field is omitted, which is slow).
		return []*llm.Reasoning{{Effort: "none"}, {Enabled: &f}, {Effort: "low", Exclude: true}, nil}
	default:
		return []*llm.Reasoning{{Effort: level, Exclude: true}, nil}
	}
}

func (a *Agent) complete(ctx context.Context, model string, deep bool, msgs []llm.Message, tools []llm.Tool, h llm.Handler, maxTok int) (*llm.Result, error) {
	level := a.Settings.Reasoning
	if deep {
		level = a.Settings.DeepReasoning
	}
	variants := reasoningVariants(level)
	a.mu.Lock()
	if a.variants == nil {
		a.variants = map[string]int{}
	}
	start := a.variants[model+"|"+level]
	a.mu.Unlock()

	if maxTok <= 0 {
		maxTok = 2048
	}
	if deep && maxTok < 6000 {
		maxTok = 6000 // reasoning models need room for thinking plus the act call
	}
	req := llm.Request{
		Model:     model,
		Messages:  msgs,
		Tools:     tools,
		MaxTokens: maxTok,
	}
	order, pins := a.Settings.ProviderOrder, (*ProviderPins)(nil)
	if len(order) == 0 {
		pins = a.pins()
		if p := pins.Get(model); p != "" {
			order = []string{p}
		}
	}
	if a.Settings.ProviderSort != "" || len(order) > 0 {
		req.Provider = &llm.Provider{Sort: a.Settings.ProviderSort, Order: order}
	}
	var lastErr error
	for i := start; i < len(variants); i++ {
		req.Reasoning = variants[i]
		out, err := a.LLM.Stream(ctx, req, h)
		if err == nil {
			a.mu.Lock()
			a.variants[model+"|"+level] = i
			a.mu.Unlock()
			if out.Model == "" {
				out.Model = model
			}
			if pins != nil && out.Provider != "" {
				go a.pin(pins, model, out.Provider)
			}
			a.emit(Event{Kind: "usage", Model: out.Model, Text: fmt.Sprintf("ttft=%s total=%s in=%d cached=%d out=%d $%.5f via %s",
				out.FirstToken.Round(time.Millisecond), out.Total.Round(time.Millisecond), out.Usage.PromptTokens,
				out.Usage.PromptDetails.CachedTokens, out.Usage.CompletionTokens, out.Usage.Cost, out.Provider)})
			return out, nil
		}
		lastErr = err
		if !llm.IsReasoningRejection(err) {
			return nil, err
		}
	}
	return nil, lastErr
}

func (a *Agent) pins() *ProviderPins {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Pins == nil {
		a.Pins = LoadPins("")
	}
	return a.Pins
}

// pin records the provider that served model (off the hot path: the first
// call resolves provider names to slugs over the network).
func (a *Agent) pin(pins *ProviderPins, model, provider string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	slug := a.LLM.ProviderSlug(ctx, provider)
	if pins.Observe(model, slug) {
		a.emit(Event{Kind: "usage", Model: model, Text: fmt.Sprintf("pinned to provider %s (%s)", slug, provider)})
	}
}

// Prime writes the system prompt (and, for classic turns, the tool
// definitions) into the provider's prompt cache with a one-token request, so
// a real task starts on a warm cache.
func (a *Agent) Prime(ctx context.Context) error {
	a.mu.Lock()
	system, tools := a.system, []llm.Tool{ActTool()}
	if a.Settings.Live {
		system, tools = a.liveSystem, nil
	}
	a.mu.Unlock()
	msgs := []llm.Message{
		{Role: "system", Content: []llm.Part{{Type: "text", Text: system, CacheControl: llm.Ephemeral}}},
		{Role: "user", Content: "Cache warmup. Reply with one word."},
	}
	_, err := a.complete(ctx, a.Settings.Model, false, msgs, tools, llm.Handler{}, 1)
	return err
}
