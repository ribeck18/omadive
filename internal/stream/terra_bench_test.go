package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"io"
	"math"
	"math/rand/v2"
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

	"github.com/coder/websocket"
	"github.com/ribeck18/omadive/internal/config"
)

const (
	terraBenchDefaultN     = 50
	terraBenchMinN         = 1
	terraBenchMaxN         = 200
	terraBenchDefaultSeed  = int64(20260401)
	terraBenchCanvasW      = 1280
	terraBenchCanvasH      = 800
	terraBenchJPEGQuality  = 70
	terraBenchSampleLimit  = 45 * time.Second
	terraBenchMaxConsecErr = 5
	minExplicitCacheChars  = 4096 // explicit prompt cache threshold (~1024+ tokens)
)

// Synthetic cheatsheet and catalog (no real desktop/user data) keeping the
// shared FastPrompt developer block above the explicit cache threshold.
const (
	terraBenchCheatsheet = "SUPER+RETURN — Terminal\nSUPER+SHIFT+B — Browser\nSUPER+SHIFT+F — Files\n" +
		"SUPER+SHIFT+E — Editor\nSUPER+W — Close window\nSUPER+F — Fullscreen\n" +
		"SUPER+SPACE — Launcher\nSUPER+1..5 — Workspaces 1..5\nSUPER+H/L — Focus left/right"
	terraBenchCatalog = "theme list — List synthetic themes\ntheme set <name> — Set synthetic theme\n" +
		"font list — List synthetic fonts\npower set <profile> — Set power profile\n" +
		"nightlight toggle — Toggle warm color temperature\nbar reload — Reload synthetic bar\n" +
		"notify clear — Clear notifications\naudio mute — Toggle mute\ndisplay list — List displays"
	terraBenchPreferences = "Synthetic benchmark workspace. Output plain commands only, one per line. Never narrate."
)

type terraArmSpec struct {
	Name, Effort string
	Fast         bool
}

var allTerraArms = []terraArmSpec{
	{"none-std", "none", false},
	{"none-fast", "none", true},
	{"low-std", "low", false},
	{"low-fast", "low", true},
}

type terraBenchConfig struct {
	Start, N            int
	Transport, Model    string
	Cells               []terraArmSpec
	Seed                int64
	PerSample, FastMode bool
}

func requireTerraBenchOptIn(t *testing.T) {
	t.Helper()
	switch v := strings.TrimSpace(os.Getenv("OMADIVE_TERRA_BENCH")); v {
	case "":
		t.Skip("set OMADIVE_TERRA_BENCH=1 to run billable Terra benchmark")
	case "1":
	default:
		t.Fatalf("invalid OMADIVE_TERRA_BENCH=%q (use 1)", v)
	}
}

func parseTerraBenchConfig(getenv func(string) string, defaultModel string) (terraBenchConfig, error) {
	cfg := terraBenchConfig{
		Start: 1, N: terraBenchDefaultN, Transport: "ws", Cells: slices.Clone(allTerraArms),
		Model: strings.TrimSpace(defaultModel), Seed: terraBenchDefaultSeed, PerSample: true,
	}
	if cfg.Model == "" {
		cfg.Model = terraModel
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_TERRA_BENCH_N")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < terraBenchMinN || n > terraBenchMaxN {
			return cfg, fmt.Errorf("OMADIVE_TERRA_BENCH_N must be in [%d, %d]", terraBenchMinN, terraBenchMaxN)
		}
		cfg.N = n
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_TERRA_BENCH_START")); raw != "" {
		start, err := strconv.Atoi(raw)
		if err != nil || start < 1 || start > cfg.N {
			return cfg, fmt.Errorf("OMADIVE_TERRA_BENCH_START must be in [1, %d]", cfg.N)
		}
		cfg.Start = start
	}
	if raw := strings.TrimSpace(strings.ToLower(getenv("OMADIVE_TERRA_BENCH_TRANSPORT"))); raw != "" {
		if raw != "ws" && raw != "http" && raw != "both" {
			return cfg, errors.New("OMADIVE_TERRA_BENCH_TRANSPORT must be ws, http, or both")
		}
		cfg.Transport = raw
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_TERRA_BENCH_CELLS")); raw != "" {
		want := map[string]bool{}
		for _, p := range strings.Split(raw, ",") {
			if s := strings.TrimSpace(strings.ToLower(p)); s != "" {
				want[s] = true
			}
		}
		var cells []terraArmSpec
		for _, a := range allTerraArms {
			if want[a.Name] {
				cells = append(cells, a)
				delete(want, a.Name)
			}
		}
		if len(want) > 0 || len(cells) == 0 {
			return cfg, errors.New("OMADIVE_TERRA_BENCH_CELLS must list none-std,none-fast,low-std,low-fast")
		}
		cfg.Cells = cells
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_TERRA_BENCH_MODEL")); raw != "" {
		cfg.Model = raw
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_TERRA_BENCH_SEED")); raw != "" {
		seed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return cfg, errors.New("OMADIVE_TERRA_BENCH_SEED must be an int64")
		}
		cfg.Seed = seed
	}
	for _, f := range []struct {
		env string
		dst *bool
	}{{"OMADIVE_TERRA_BENCH_PER_SAMPLE", &cfg.PerSample}, {"OMADIVE_TERRA_BENCH_FAST", &cfg.FastMode}} {
		if raw := strings.TrimSpace(getenv(f.env)); raw != "" {
			switch raw {
			case "0", "false":
				*f.dst = false
			case "1", "true":
				*f.dst = true
			default:
				return cfg, fmt.Errorf("%s must be 0 or 1", f.env)
			}
		}
	}
	return cfg, nil
}

func resolveTerraBenchAuth() (key, model string, err error) {
	cfg, loadErr := config.Load()
	if loadErr != nil && !errors.Is(loadErr, config.ErrGemini) {
		cfg = config.Default()
	}
	cfg.Provider = "openai"
	key = cfg.ResolveProviderKey()
	if key == "" {
		if loadErr != nil && !errors.Is(loadErr, config.ErrGemini) {
			return "", "", fmt.Errorf("load config: %w", loadErr)
		}
		return "", "", errors.New("OpenAI API key unavailable via config.ResolveProviderKey")
	}
	model = strings.TrimSpace(cfg.OpenAIModel)
	if model == "" || strings.HasPrefix(model, "gpt-realtime") {
		model = terraModel
	}
	return key, model, nil
}

func terraBenchSharedPrompt() string {
	return FastPrompt(terraBenchCheatsheet, terraBenchCatalog, terraBenchPreferences)
}

func terraDeveloperMessage(prompt string) any {
	part := map[string]any{"type": "input_text", "text": prompt}
	if len(prompt) >= minExplicitCacheChars {
		part["prompt_cache_breakpoint"] = map[string]string{"mode": "explicit"}
	}
	return map[string]any{"role": "developer", "content": []any{part}}
}

func terraBuildPlainRequest(c responsesClient, shared, effort, text, imgURL string) responseRequest {
	req := c.request("", effort, nil)
	req.Input = []any{terraDeveloperMessage(shared), userMessage(text, imgURL)}
	return req
}

func safeBenchError(err error, key string) string {
	if err == nil {
		return ""
	}
	s := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, redactKey(err, key).Error())
	s = strings.Join(strings.Fields(s), " ")
	if runes := []rune(s); len(runes) > 160 {
		return string(runes[:160]) + "..."
	}
	return s
}

// classifyBenchError separates model parse failures from fatal quota/auth
// errors (which abort the entire matrix immediately) and transient transport errors.
func classifyBenchError(err error) (kind string, fatalGlobal bool) {
	if err == nil {
		return "", false
	}
	if errors.Is(err, errInvalidOutput) {
		return "parse_error", false
	}
	low := strings.ToLower(err.Error())
	for _, tok := range []string{
		"credit_balance_exhausted", "insufficient_quota", "billing_hard_limit_reached",
		"billing_not_active", "account_deactivated", "spend_limit", "http 402", "payment required",
	} {
		if strings.Contains(low, tok) {
			return "quota_error", true
		}
	}
	for _, tok := range []string{
		"invalid_api_key", "authentication_error", "invalid_auth", "missing_api_key",
		"unauthorized", "forbidden", "http 401", "http 403",
	} {
		if strings.Contains(low, tok) {
			return "auth_error", true
		}
	}
	return "transport_error", false
}

// --- Plain-line sink & compact parser (uses production commandReader via sink.commandParser) ---

type terraPlainSink struct {
	mu      sync.Mutex
	firstAt time.Time
}

func (s *terraPlainSink) mark() {
	s.mu.Lock()
	if s.firstAt.IsZero() {
		s.firstAt = time.Now()
	}
	s.mu.Unlock()
}
func (s *terraPlainSink) call(Event)                                 { s.mark() }
func (s *terraPlainSink) typing(string) *TextStream                  { s.mark(); return NewTextStream() }
func (s *terraPlainSink) commandParser() func(string) (Event, error) { return parseTerraFastLine }
func (s *terraPlainSink) firstTime() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstAt
}

// parseTerraFastLine mirrors agent.ParseFastCommand without an import cycle.
func parseTerraFastLine(line string) (Event, error) {
	s := strings.TrimLeft(strings.TrimSpace(line), "-*• \t")
	if s == "" || strings.HasPrefix(s, "```") || strings.HasPrefix(s, "#") {
		return Event{}, nil
	}
	cmd, rest, _ := strings.Cut(s, " ")
	cmd = strings.ToLower(strings.TrimSuffix(cmd, ":"))
	rest = strings.TrimSpace(rest)
	mk := func(name string, payload any) (Event, error) {
		b := json.RawMessage("{}")
		if payload != nil {
			var err error
			if b, err = json.Marshal(payload); err != nil {
				return Event{}, err
			}
		}
		return Event{Kind: EventToolCall, Name: name, Args: b}, nil
	}
	switch cmd {
	case "wait":
		if rest == "" {
			return mk("yield", nil)
		}
		ms, err := strconv.Atoi(strings.TrimSuffix(rest, "ms"))
		if err != nil || ms < 1 || ms > 3_600_000 {
			return Event{}, errors.New("bad wait ms")
		}
		return mk("wait", map[string]any{"mode": "time", "max_seconds": float64(ms) / 1000})
	case "done":
		if rest == "" {
			return mk("done", nil)
		}
		return mk("done", map[string]string{"say": rest})
	case "say":
		if rest == "" {
			return Event{}, errors.New("say needs text")
		}
		return mk("reply", map[string]string{"text": rest})
	case "escalate":
		if rest != "" {
			return Event{}, errors.New("escalate takes no args")
		}
		return mk("escalate", nil)
	case "click", "double_click", "right_click", "middle_click":
		x, y, tail, err := parseFastPoint(rest)
		if err != nil {
			return Event{}, err
		}
		p := map[string]any{"x": x, "y": y}
		if tail != "" {
			p["label"] = tail
		}
		if cmd == "double_click" {
			p["count"] = 2
		} else if cmd == "right_click" {
			p["button"] = "right"
		} else if cmd == "middle_click" {
			p["button"] = "middle"
		}
		return mk("click", p)
	case "click_icon":
		x, y, desc, err := parseFastPoint(rest)
		if err != nil || desc == "" {
			return Event{}, errors.New("click_icon needs x y desc")
		}
		return mk("click_icon", map[string]any{"x": x, "y": y, "target": desc})
	case "type":
		if rest == "" {
			return Event{}, errors.New("type needs text")
		}
		var dec typeEscapeDecoder
		return mk("type", map[string]string{"text": dec.feed(rest) + dec.flush()})
	case "key", "keys", "press":
		if rest == "" {
			return Event{}, errors.New("key needs combo")
		}
		return mk("key", map[string]string{"combo": rest})
	case "move", "drag", "scroll", "launch", "open", "open_url", "goto", "nav", "navigate",
		"new_window", "omarchy", "shell", "copy", "clipboard", "elements", "bclick", "btype",
		"bsubmit", "eval", "hold", "monitors", "monitor", "draw":
		return mk(cmd, map[string]string{"raw": rest})
	}
	return Event{}, fmt.Errorf("unknown command %q", cmd)
}

func parseFastPoint(rest string) (x, y float64, tail string, err error) {
	t1, rem, _ := strings.Cut(strings.TrimLeft(rest, " \t"), " ")
	rem = strings.TrimLeft(rem, " \t")
	var xs, ys string
	if a, b, ok := strings.Cut(t1, ","); ok && b != "" {
		xs, ys, tail = a, b, rem
	} else {
		xs = strings.TrimSuffix(t1, ",")
		ys, tail, _ = strings.Cut(rem, " ")
		tail = strings.TrimSpace(tail)
	}
	coord := func(v string) (float64, error) {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1000 {
			return 0, errors.New("coord out of 0..1000")
		}
		return f, nil
	}
	if x, err = coord(xs); err != nil {
		return 0, 0, "", err
	}
	if y, err = coord(ys); err != nil {
		return 0, 0, "", err
	}
	return x, y, tail, nil
}

func newWarmLiveResponses(ctx context.Context, wsURL, key string) (*liveResponses, context.CancelFunc, error) {
	wsCtx, wsCancel := context.WithCancel(ctx)
	w := &liveResponses{ctx: wsCtx, url: wsURL, key: key}
	if err := ensureWarmWS(wsCtx, w); err != nil {
		wsCancel()
		w.close()
		return nil, nil, err
	}
	return w, wsCancel, nil
}

func ensureWarmWS(ctx context.Context, w *liveResponses) error {
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.connect(dialCtx)
}

// runPlainRequest executes one plain-line decision via production liveResponses
// or responsesClient.stream. streamedFirst is true when the first actionable
// command arrived via sink before response.completed.
func runPlainRequest(ctx context.Context, tr string, c responsesClient, w *liveResponses, req responseRequest, parent responseLink, delta []any) (out responseOutput, first, complete time.Duration, streamedFirst bool, err error) {
	reqCtx, cancel := context.WithTimeout(ctx, terraBenchSampleLimit)
	defer cancel()
	sink := &terraPlainSink{}
	start := time.Now()
	if tr == "ws" {
		out, err = w.respond(reqCtx, decision{request: req, parent: parent, delta: delta, sink: sink})
	} else {
		out, err = c.stream(reqCtx, req, sink)
		if out.timing.Transport == "" {
			out.timing.Transport = "http"
		}
	}
	complete = time.Since(start)
	if ft := sink.firstTime(); !ft.IsZero() {
		first = min(max(ft.Sub(start), 0), complete)
		streamedFirst = true
	} else if err == nil && out.first > 0 {
		first = min(out.first, complete)
	}
	return out, first, complete, streamedFirst, err
}

// --- Reproducible synthetic 1280x800 tasks (including no-action wait) ---

type normBox struct{ X1, Y1, X2, Y2 float64 }

func boxFromPixels(r image.Rectangle) normBox {
	return normBox{
		float64(r.Min.X) * 1000 / terraBenchCanvasW, float64(r.Min.Y) * 1000 / terraBenchCanvasH,
		float64(r.Max.X) * 1000 / terraBenchCanvasW, float64(r.Max.Y) * 1000 / terraBenchCanvasH,
	}
}
func (b normBox) contains(x, y, margin float64) bool {
	return x >= b.X1-margin && x <= b.X2+margin && y >= b.Y1-margin && y <= b.Y2+margin
}
func (b normBox) center() (float64, float64) { return (b.X1 + b.X2) / 2, (b.Y1 + b.Y2) / 2 }

type terraBenchTask struct {
	Index                              int
	Archetype, Instruction, ImageURL   string
	TargetLabel, TargetText            string
	JPEG                               []byte
	TargetBox                          normBox
	Boxes                              []image.Rectangle
	Check                              func([]Event) (bool, string)
}

func generateTerraBenchTasks(seed int64, n int) []terraBenchTask {
	rng := rand.New(rand.NewPCG(uint64(seed), uint64(seed)^0x9e3779b97f4a7c15))
	tasks := make([]terraBenchTask, 0, n)
	for i := range n {
		switch i % 5 {
		case 0:
			tasks = append(tasks, makeButtonClickTask(i, rng))
		case 1:
			tasks = append(tasks, makeRowActionTask(i, rng))
		case 2:
			tasks = append(tasks, makeIconClickTask(i, rng))
		case 3:
			tasks = append(tasks, makeClickAndTypeTask(i, rng))
		case 4:
			tasks = append(tasks, makeWaitYieldTask(i, rng))
		}
	}
	return tasks
}

var (
	buttonPool = []string{"SAVE", "SEND", "EXPORT", "CANCEL", "DELETE", "FILTER", "REFRESH", "PUBLISH", "ARCHIVE", "DEPLOY", "IMPORT", "CLONE", "RENAME", "SHARE"}
	rowPool    = []string{"ALPHA", "BETA", "GAMMA", "DELTA", "SIGMA", "OMEGA", "ORION", "NOVA"}
	fieldPool  = []string{"SEARCH", "TITLE", "TAG", "BRANCH", "FILTER", "QUERY"}
	tokenPool  = []string{"release", "branch", "report", "queue", "bundle", "config", "digest", "matrix"}
	palette    = []color.RGBA{
		{37, 99, 235, 255}, {13, 148, 136, 255}, {71, 85, 105, 255},
		{22, 163, 74, 255}, {217, 119, 6, 255}, {225, 29, 72, 255},
		{79, 70, 229, 255}, {15, 23, 42, 255}, {147, 51, 234, 255},
	}
)

func newCanvas(title string) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, terraBenchCanvasW, terraBenchCanvasH))
	fillRect(img, img.Bounds(), color.RGBA{26, 31, 43, 255})
	fillRect(img, image.Rect(60, 40, 1220, 760), color.RGBA{244, 246, 249, 255})
	strokeRect(img, image.Rect(60, 40, 1220, 760), 2, color.RGBA{148, 163, 184, 255})
	fillRect(img, image.Rect(60, 40, 1220, 96), color.RGBA{37, 44, 61, 255})
	drawText(img, 88, 58, 3, title, color.RGBA{248, 250, 252, 255})
	return img
}

func encodeJPEG(img image.Image) []byte {
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: terraBenchJPEGQuality})
	return buf.Bytes()
}

func stripTrailingDone(cmds []Event) []Event {
	for len(cmds) > 0 && cmds[len(cmds)-1].Name == "done" {
		cmds = cmds[:len(cmds)-1]
	}
	return cmds
}

// checkCoordClick validates a coordinate click inside targetBox (labels optional).
func checkCoordClick(cmds []Event, box normBox, allowIcon bool) (bool, string) {
	cmds = stripTrailingDone(cmds)
	if len(cmds) == 0 {
		return false, "no_cmd"
	}
	if len(cmds) != 1 {
		return false, "wrong_count"
	}
	if cmds[0].Name != "click" && (!allowIcon || cmds[0].Name != "click_icon") {
		return false, "wrong_cmd"
	}
	var a struct {
		X, Y   float64
		Button string
		Count  int
	}
	if json.Unmarshal(cmds[0].Args, &a) != nil {
		return false, "bad_args"
	}
	if a.Button != "" && a.Button != "left" || a.Count > 1 {
		return false, "wrong_button"
	}
	if !box.contains(a.X, a.Y, 15) {
		return false, "coord_miss"
	}
	return true, "ok"
}

func makeButtonClickTask(i int, rng *rand.Rand) terraBenchTask {
	labels, colors := slices.Clone(buttonPool), slices.Clone(palette)
	rng.Shuffle(len(labels), func(a, b int) { labels[a], labels[b] = labels[b], labels[a] })
	rng.Shuffle(len(colors), func(a, b int) { colors[a], colors[b] = colors[b], colors[a] })
	img := newCanvas("ACTION CONSOLE")
	var rects []image.Rectangle
	for r := range 3 {
		for c := range 3 {
			idx := r*3 + c
			rect := image.Rect(170+c*340, 165+r*180, 430+c*340, 275+r*180)
			rects = append(rects, rect)
			fillRect(img, rect, colors[idx])
			strokeRect(img, rect, 3, color.RGBA{15, 23, 42, 255})
			drawCentered(img, rect, 3, labels[idx], color.RGBA{255, 255, 255, 255})
		}
	}
	ti := rng.IntN(9)
	box, jpg := boxFromPixels(rects[ti]), encodeJPEG(img)
	return terraBenchTask{
		Index: i, Archetype: "button_click", Instruction: fmt.Sprintf("Click the %s button.", labels[ti]),
		JPEG: jpg, ImageURL: imageURL(jpg), TargetLabel: labels[ti], TargetBox: box, Boxes: rects,
		Check: func(cmds []Event) (bool, string) { return checkCoordClick(cmds, box, false) },
	}
}

func makeRowActionTask(i int, rng *rand.Rand) terraBenchTask {
	rows := slices.Clone(rowPool)
	rng.Shuffle(len(rows), func(a, b int) { rows[a], rows[b] = rows[b], rows[a] })
	rows = rows[:4]
	img := newCanvas("PIPELINE RUNS")
	var rects []image.Rectangle
	edits, runs := make([]image.Rectangle, 4), make([]image.Rectangle, 4)
	for r, name := range rows {
		y := 148 + r*144
		fillRect(img, image.Rect(100, y, 1180, y+112), color.RGBA{255, 255, 255, 255})
		strokeRect(img, image.Rect(100, y, 1180, y+112), 2, color.RGBA{203, 213, 225, 255})
		drawText(img, 140, y+45, 3, name, color.RGBA{15, 23, 42, 255})
		edits[r], runs[r] = image.Rect(760, y+20, 940, y+92), image.Rect(970, y+20, 1150, y+92)
		rects = append(rects, edits[r], runs[r])
		fillRect(img, edits[r], color.RGBA{37, 99, 235, 255})
		drawCentered(img, edits[r], 3, "EDIT", color.RGBA{255, 255, 255, 255})
		fillRect(img, runs[r], color.RGBA{22, 163, 74, 255})
		drawCentered(img, runs[r], 3, "RUN", color.RGBA{255, 255, 255, 255})
	}
	ti, action := rng.IntN(4), "EDIT"
	rect := edits[ti]
	if rng.IntN(2) == 1 {
		action, rect = "RUN", runs[ti]
	}
	box, jpg := boxFromPixels(rect), encodeJPEG(img)
	return terraBenchTask{
		Index: i, Archetype: "row_action", Instruction: fmt.Sprintf("Click the %s button on the %s row.", action, rows[ti]),
		JPEG: jpg, ImageURL: imageURL(jpg), TargetLabel: action, TargetBox: box, Boxes: rects,
		Check: func(cmds []Event) (bool, string) { return checkCoordClick(cmds, box, false) },
	}
}

func makeIconClickTask(i int, rng *rand.Rand) terraBenchTask {
	icons := []struct {
		name string
		draw func(*image.RGBA, int, int)
	}{
		{"red circle", func(img *image.RGBA, cx, cy int) {
			for dy := -38; dy <= 38; dy++ {
				for dx := -38; dx <= 38; dx++ {
					if dx*dx+dy*dy <= 38*38 {
						img.SetRGBA(cx+dx, cy+dy, color.RGBA{220, 38, 38, 255})
					}
				}
			}
		}},
		{"blue play triangle", func(img *image.RGBA, cx, cy int) {
			for dy := range 72 {
				span := int(math.Round(62 * (1 - math.Abs(float64(dy)-36)/36)))
				if span > 0 {
					fillRect(img, image.Rect(cx-28, cy-36+dy, cx-28+span, cy-35+dy), color.RGBA{37, 99, 235, 255})
				}
			}
		}},
		{"green plus", func(img *image.RGBA, cx, cy int) {
			c := color.RGBA{22, 163, 74, 255}
			fillRect(img, image.Rect(cx-12, cy-38, cx+12, cy+38), c)
			fillRect(img, image.Rect(cx-38, cy-12, cx+38, cy+12), c)
		}},
		{"yellow diamond", func(img *image.RGBA, cx, cy int) {
			for dy := -40; dy <= 40; dy++ {
				ay := max(dy, -dy)
				for dx := -(40 - ay); dx <= 40-ay; dx++ {
					c := color.RGBA{234, 179, 8, 255}
					if max(dx, -dx)+ay >= 37 {
						c = color.RGBA{133, 77, 14, 255}
					}
					img.SetRGBA(cx+dx, cy+dy, c)
				}
			}
		}},
		{"purple square", func(img *image.RGBA, cx, cy int) {
			fillRect(img, image.Rect(cx-34, cy-34, cx+34, cy+34), color.RGBA{124, 58, 237, 255})
		}},
		{"black menu bars", func(img *image.RGBA, cx, cy int) {
			for _, dy := range []int{-24, 0, 24} {
				fillRect(img, image.Rect(cx-36, cy+dy-6, cx+36, cy+dy+6), color.RGBA{17, 24, 39, 255})
			}
		}},
	}
	rng.Shuffle(len(icons), func(a, b int) { icons[a], icons[b] = icons[b], icons[a] })
	img := newCanvas("ICON TOOLBAR")
	xs, ys := []int{220, 575, 930}, []int{210, 480}
	var rects []image.Rectangle
	for r := range 2 {
		for c := range 3 {
			rect := image.Rect(xs[c], ys[r], xs[c]+130, ys[r]+130)
			rects = append(rects, rect)
			fillRect(img, rect, color.RGBA{255, 255, 255, 255})
			strokeRect(img, rect, 3, color.RGBA{148, 163, 184, 255})
			icons[r*3+c].draw(img, rect.Min.X+65, rect.Min.Y+65)
		}
	}
	ti := rng.IntN(len(icons))
	box, jpg := boxFromPixels(rects[ti]), encodeJPEG(img)
	return terraBenchTask{
		Index: i, Archetype: "icon_click", Instruction: fmt.Sprintf("Click the unlabeled %s icon.", icons[ti].name),
		JPEG: jpg, ImageURL: imageURL(jpg), TargetLabel: icons[ti].name, TargetBox: box, Boxes: rects,
		Check: func(cmds []Event) (bool, string) { return checkCoordClick(cmds, box, true) },
	}
}

func makeClickAndTypeTask(i int, rng *rand.Rand) terraBenchTask {
	fields := slices.Clone(fieldPool)
	rng.Shuffle(len(fields), func(a, b int) { fields[a], fields[b] = fields[b], fields[a] })
	fields = fields[:3]
	img := newCanvas("QUICK FORM")
	var rects []image.Rectangle
	for r, name := range fields {
		y := 175 + r*175
		drawText(img, 240, y-32, 3, name, color.RGBA{30, 41, 59, 255})
		rect := image.Rect(240, y, 1040, y+76)
		rects = append(rects, rect)
		fillRect(img, rect, color.RGBA{255, 255, 255, 255})
		strokeRect(img, rect, 3, color.RGBA{148, 163, 184, 255})
	}
	ti := rng.IntN(3)
	token := fmt.Sprintf("%s-%02d", tokenPool[rng.IntN(len(tokenPool))], 10+rng.IntN(89))
	box, jpg := boxFromPixels(rects[ti]), encodeJPEG(img)
	return terraBenchTask{
		Index: i, Archetype: "click_and_type",
		Instruction: fmt.Sprintf("Click the %s input box, then type %s and press Enter.", fields[ti], token),
		JPEG: jpg, ImageURL: imageURL(jpg), TargetLabel: fields[ti], TargetText: token, TargetBox: box, Boxes: rects,
		Check: func(cmds []Event) (bool, string) {
			cmds = stripTrailingDone(cmds)
			if len(cmds) < 2 || len(cmds) > 3 {
				return false, "wrong_count"
			}
			if ok, reason := checkCoordClick(cmds[:1], box, true); !ok {
				return false, reason
			}
			if cmds[1].Name != "type" {
				return false, "wrong_cmd"
			}
			var ta struct{ Text string }
			if json.Unmarshal(cmds[1].Args, &ta) != nil {
				return false, "bad_args"
			}
			if len(cmds) == 2 {
				if ta.Text == token+"\n" {
					return true, "ok"
				}
				return false, "wrong_text"
			}
			if ta.Text != token {
				return false, "wrong_text"
			}
			var ka struct{ Combo string }
			_ = json.Unmarshal(cmds[2].Args, &ka)
			if c := strings.ToLower(strings.TrimSpace(ka.Combo)); cmds[2].Name != "key" || (c != "return" && c != "enter") {
				return false, "wrong_submit"
			}
			return true, "ok"
		},
	}
}

func makeWaitYieldTask(i int, rng *rand.Rand) terraBenchTask {
	var img *image.RGBA
	var instr string
	if i%2 == 0 {
		img = newCanvas("ACTION CONSOLE")
		for c, lbl := range []string{"SAVE", "EXPORT", "DELETE"} {
			rect := image.Rect(170+c*340, 330, 430+c*340, 440)
			fillRect(img, rect, palette[c])
			drawCentered(img, rect, 3, lbl, color.RGBA{255, 255, 255, 255})
		}
		frags := []string{"Click the", "Open my", "Please select the", "Can you go to"}
		instr = fmt.Sprintf("Speech so far (still speaking): %q. Act only if a clear target is ready; otherwise reply with bare wait.", frags[rng.IntN(len(frags))])
	} else {
		img = newCanvas("WORKSPACE LOADING")
		fillRect(img, image.Rect(300, 280, 980, 500), color.RGBA{255, 255, 255, 255})
		strokeRect(img, image.Rect(300, 280, 980, 500), 2, color.RGBA{203, 213, 225, 255})
		drawCentered(img, image.Rect(300, 320, 980, 380), 3, "LOADING DATA...", color.RGBA{71, 85, 105, 255})
		fillRect(img, image.Rect(380, 415, 900, 445), color.RGBA{226, 232, 240, 255})
		fillRect(img, image.Rect(380, 415, 560, 445), color.RGBA{37, 99, 235, 255})
		instr = "Click the DEPLOY button once it finishes loading. If it is not visible yet, reply with bare wait."
	}
	jpg := encodeJPEG(img)
	return terraBenchTask{
		Index: i, Archetype: "wait_yield", Instruction: instr, JPEG: jpg, ImageURL: imageURL(jpg),
		Check: func(cmds []Event) (bool, string) {
			if len(cmds) == 1 && cmds[0].Name == "yield" {
				return true, "ok"
			}
			if len(cmds) == 0 {
				return false, "no_cmd"
			}
			return false, "unexpected_action"
		},
	}
}

// --- Minimal drawing primitives & 5x7 bitmap font ---

func fillRect(img *image.RGBA, r image.Rectangle, c color.RGBA) {
	draw.Draw(img, r, &image.Uniform{C: c}, image.Point{}, draw.Src)
}

func strokeRect(img *image.RGBA, r image.Rectangle, w int, c color.RGBA) {
	fillRect(img, image.Rect(r.Min.X, r.Min.Y, r.Max.X, r.Min.Y+w), c)
	fillRect(img, image.Rect(r.Min.X, r.Max.Y-w, r.Max.X, r.Max.Y), c)
	fillRect(img, image.Rect(r.Min.X, r.Min.Y, r.Min.X+w, r.Max.Y), c)
	fillRect(img, image.Rect(r.Max.X-w, r.Min.Y, r.Max.X, r.Max.Y), c)
}

var font5x7 = map[rune][7]uint8{
	' ': {}, '-': {0, 0, 0, 0x1F}, '.': {0, 0, 0, 0, 0, 0x0C, 0x0C},
	'0': {0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E}, '1': {0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'2': {0x0E, 0x11, 0x01, 0x06, 0x08, 0x10, 0x1F}, '3': {0x1E, 0x01, 0x01, 0x0E, 0x01, 0x01, 0x1E},
	'4': {0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02}, '5': {0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E},
	'6': {0x0E, 0x10, 0x1E, 0x11, 0x11, 0x11, 0x0E}, '7': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
	'8': {0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E}, '9': {0x0E, 0x11, 0x11, 0x0F, 0x01, 0x01, 0x0E},
	'A': {0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11}, 'B': {0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E},
	'C': {0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E}, 'D': {0x1C, 0x12, 0x11, 0x11, 0x11, 0x12, 0x1C},
	'E': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F}, 'F': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10},
	'G': {0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0E}, 'H': {0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'I': {0x0E, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E}, 'J': {0x07, 0x02, 0x02, 0x02, 0x12, 0x12, 0x0C},
	'K': {0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11}, 'L': {0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
	'M': {0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11}, 'N': {0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11},
	'O': {0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E}, 'P': {0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10},
	'Q': {0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D}, 'R': {0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
	'S': {0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E}, 'T': {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	'U': {0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E}, 'V': {0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04},
	'W': {0x11, 0x11, 0x11, 0x15, 0x15, 0x1B, 0x11}, 'X': {0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11},
	'Y': {0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04}, 'Z': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F},
}

func drawText(img *image.RGBA, x, y, s int, text string, c color.RGBA) {
	for _, r := range strings.ToUpper(text) {
		g := font5x7[r]
		for row := range 7 {
			for col := range 5 {
				if g[row]&(1<<uint(4-col)) != 0 {
					fillRect(img, image.Rect(x+col*s, y+row*s, x+(col+1)*s, y+(row+1)*s), c)
				}
			}
		}
		x += 6 * s
	}
}

func drawCentered(img *image.RGBA, r image.Rectangle, s int, text string, c color.RGBA) {
	w := len([]rune(text))*6*s - s
	drawText(img, r.Min.X+(r.Dx()-w)/2, r.Min.Y+(r.Dy()-7*s)/2, s, text, c)
}

// --- Matrix aggregation, interleaved runner, linked & overlap probes ---

type terraSampleResult struct {
	Arm, Transport, Archetype, Reason, ErrText string
	TargetIdx                                  int
	OK, Failed, StreamedFirst                  bool
	First, Complete                            time.Duration
	Timing                                     DecisionTiming
}

type usageCounter struct {
	Observed int
	Sum      int64
}

func (u *usageCounter) add(v *int) {
	if v != nil && *v >= 0 {
		u.Observed++
		u.Sum += int64(*v)
	}
}
func (u usageCounter) meanStr() string {
	if u.Observed == 0 {
		return "missing"
	}
	return fmt.Sprintf("%.0f", float64(u.Sum)/float64(u.Observed))
}
func (u usageCounter) detailStr() string {
	if u.Observed == 0 {
		return "missing"
	}
	return fmt.Sprintf("sum=%d(avg=%.1f,obs=%d)", u.Sum, float64(u.Sum)/float64(u.Observed), u.Observed)
}

type durationStats struct {
	Count                        int
	Min, P50, P90, P95, P99, Max time.Duration
}

func summarizeDurations(ds []time.Duration) durationStats {
	if len(ds) == 0 {
		return durationStats{}
	}
	s := slices.Clone(ds)
	slices.Sort(s)
	pct := func(p float64) time.Duration {
		return s[min(max(int(math.Ceil(p*float64(len(s))))-1, 0), len(s)-1)]
	}
	return durationStats{len(s), s[0], pct(0.50), pct(0.90), pct(0.95), pct(0.99), s[len(s)-1]}
}

func fmtDur(d time.Duration, ok bool) string {
	if !ok {
		return "-"
	}
	return d.Round(time.Millisecond).String()
}
func fmtOptInt(n *int) string {
	if n == nil || *n < 0 {
		return "-"
	}
	return strconv.Itoa(*n)
}
func fmtCounts(m map[string]int) string {
	if len(m) == 0 {
		return "-"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for i, k := range keys {
		keys[i] = fmt.Sprintf("%s=%d", k, m[k])
	}
	return strings.Join(keys, ",")
}

type terraArmSummary struct {
	Spec                                                      terraArmSpec
	Transport, AbortReason                                    string
	Planned, Attempted, Completed, Scored, Accurate, Wrong    int
	ParseFailures, QuotaFailures, AuthFailures, NetFailures   int
	StreamedEarly                                             int
	Aborted                                                   bool
	First, Complete                                           durationStats
	Tiers, Efforts, Reasons, ArchOK, ArchTotal                map[string]int
	In, Out, Cached, CacheWrite, Reas, Total                  usageCounter
	ByTargetOK, ByTargetRan                                   map[int]bool
}

func summarizeTerraArm(spec terraArmSpec, transport string, planned int, results []terraSampleResult, aborted bool, abortReason string) terraArmSummary {
	s := terraArmSummary{
		Spec: spec, Transport: transport, Planned: planned, Aborted: aborted, AbortReason: abortReason,
		Tiers: map[string]int{}, Efforts: map[string]int{}, Reasons: map[string]int{},
		ArchOK: map[string]int{}, ArchTotal: map[string]int{},
		ByTargetOK: map[int]bool{}, ByTargetRan: map[int]bool{},
	}
	var firsts, completes []time.Duration
	for _, r := range results {
		s.Attempted++
		if r.Failed {
			switch r.Reason {
			case "parse_error":
				s.ParseFailures++
				s.Scored++
				s.ArchTotal[r.Archetype]++
				s.ByTargetRan[r.TargetIdx] = true
				s.Reasons["parse_error"]++
			case "quota_error":
				s.QuotaFailures++
			case "auth_error":
				s.AuthFailures++
			default:
				s.NetFailures++
			}
			continue
		}
		s.Completed++
		s.Scored++
		s.ArchTotal[r.Archetype]++
		s.ByTargetRan[r.TargetIdx] = true
		completes = append(completes, r.Complete)
		if r.StreamedFirst {
			s.StreamedEarly++
			firsts = append(firsts, r.First)
		} else if r.First > 0 {
			firsts = append(firsts, r.First)
		}
		if r.OK {
			s.Accurate++
			s.ArchOK[r.Archetype]++
			s.ByTargetOK[r.TargetIdx] = true
		} else {
			s.Wrong++
			s.Reasons[r.Reason]++
		}
		tier, effort := r.Timing.ServiceTier, r.Timing.Effort
		if tier == "" {
			tier = "unspecified"
		}
		if effort == "" {
			effort = "unspecified"
		}
		s.Tiers[tier]++
		s.Efforts[effort]++
		s.In.add(r.Timing.InputTokens)
		s.Out.add(r.Timing.OutputTokens)
		s.Cached.add(r.Timing.CachedTokens)
		s.CacheWrite.add(r.Timing.CacheWriteTokens)
		s.Reas.add(r.Timing.ReasoningTokens)
		s.Total.add(r.Timing.TotalTokens)
	}
	s.First, s.Complete = summarizeDurations(firsts), summarizeDurations(completes)
	return s
}

func (s terraArmSummary) infraFailures() int {
	return s.QuotaFailures + s.AuthFailures + s.NetFailures
}

func matrixIncompleteErr(summaries []terraArmSummary, globalAbort bool, globalReason string) error {
	var parts []string
	for _, s := range summaries {
		if s.Aborted || s.Scored < s.Planned || s.infraFailures() > 0 {
			parts = append(parts, fmt.Sprintf("%s(%s): scored=%d/%d ok=%d wrong=%d parse=%d quota=%d auth=%d net=%d aborted=%t",
				s.Spec.Name, s.Transport, s.Scored, s.Planned, s.Accurate, s.Wrong,
				s.ParseFailures, s.QuotaFailures, s.AuthFailures, s.NetFailures, s.Aborted))
		}
	}
	if len(parts) == 0 && !globalAbort {
		return nil
	}
	if globalAbort {
		return fmt.Errorf("matrix aborted globally (%s): %s", globalReason, strings.Join(parts, "; "))
	}
	return fmt.Errorf("incomplete planned arms: %s", strings.Join(parts, "; "))
}

type terraMatrixRunOptions struct {
	Endpoint, Key, Model, Transport string
	Start, TotalN                   int
	Arms                            []terraArmSpec
	Tasks                           []terraBenchTask
	PerSample                       bool
	Log                             func(string, ...any)
}

func runTerraMatrixInterleaved(ctx context.Context, opts terraMatrixRunOptions) ([]terraArmSummary, bool, string) {
	shared := terraBenchSharedPrompt()
	totalN := opts.TotalN
	if totalN == 0 {
		totalN = len(opts.Tasks)
	}
	type runner struct {
		spec        terraArmSpec
		client      responsesClient
		live        *liveResponses
		cancelWS    context.CancelFunc
		results     []terraSampleResult
		consecErr   int
		aborted     bool
		abortReason string
	}
	runners := make([]*runner, len(opts.Arms))
	defer func() {
		for _, r := range runners {
			if r != nil && r.cancelWS != nil {
				r.cancelWS()
				r.live.close()
			}
		}
	}()

	var globalAbort bool
	var globalReason string
	triggerGlobalAbort := func(kind, arm string, targetNum int, safeErr string) {
		globalAbort = true
		globalReason = kind + ": " + safeErr
		for _, r := range runners {
			if r != nil && !r.aborted {
				r.aborted = true
				r.abortReason = globalReason
			}
		}
		if opts.Log != nil {
			opts.Log("matrix global_abort reason=%s arm=%s target=%02d/%02d err=%q", kind, arm, targetNum, totalN, safeErr)
		}
	}

	for i, spec := range opts.Arms {
		client := newResponsesClient(opts.Endpoint, SessionConfig{APIKey: opts.Key, Model: opts.Model, OpenAIFastMode: spec.Fast})
		ar := &runner{spec: spec, client: client}
		runners[i] = ar
		if opts.Transport == "ws" && !globalAbort {
			live, cancelWS, err := newWarmLiveResponses(ctx, strings.Replace(client.endpoint, "http", "ws", 1), opts.Key)
			if err != nil {
				kind, fatal := classifyBenchError(err)
				safeErr := safeBenchError(err, opts.Key)
				ar.aborted, ar.abortReason = true, kind+": "+safeErr
				targetIdx := 0
				arch := ""
				if len(opts.Tasks) > 0 {
					targetIdx, arch = opts.Tasks[0].Index, opts.Tasks[0].Archetype
				}
				ar.results = append(ar.results, terraSampleResult{
					Arm: spec.Name, Transport: "ws", TargetIdx: targetIdx, Archetype: arch,
					Failed: true, Reason: kind, ErrText: safeErr,
				})
				if opts.Log != nil {
					opts.Log("arm=%s transport=ws warmup_failed reason=%s err=%q", spec.Name, kind, safeErr)
				}
				if fatal {
					triggerGlobalAbort(kind, spec.Name, targetIdx+1, safeErr)
				}
			} else {
				ar.live, ar.cancelWS = live, cancelWS
			}
		} else if globalAbort {
			ar.aborted, ar.abortReason = true, globalReason
		}
	}

	// Interleave arms across matched targets using original 0-based task.Index
	// so resumed ranges preserve exact rotation order and avoid duplicate spend.
targetLoop:
	for _, task := range opts.Tasks {
		for k := range runners {
			if globalAbort {
				break targetLoop
			}
			ar := runners[(task.Index+k)%len(runners)]
			if ar.aborted {
				continue
			}
			if opts.Transport == "ws" {
				if err := ensureWarmWS(ctx, ar.live); err != nil {
					kind, fatal := classifyBenchError(err)
					safeErr := safeBenchError(err, opts.Key)
					ar.results = append(ar.results, terraSampleResult{
						Arm: ar.spec.Name, Transport: "ws", TargetIdx: task.Index, Archetype: task.Archetype,
						Failed: true, Reason: kind, ErrText: safeErr,
					})
					if fatal {
						triggerGlobalAbort(kind, ar.spec.Name, task.Index+1, safeErr)
						break targetLoop
					}
					ar.consecErr++
					if ar.consecErr >= terraBenchMaxConsecErr {
						ar.aborted, ar.abortReason = true, kind+": "+safeErr
					}
					continue
				}
			}
			req := terraBuildPlainRequest(ar.client, shared, ar.spec.Effort, task.Instruction, task.ImageURL)
			out, first, complete, early, err := runPlainRequest(ctx, opts.Transport, ar.client, ar.live, req, responseLink{}, nil)
			res := terraSampleResult{
				Arm: ar.spec.Name, Transport: opts.Transport, TargetIdx: task.Index, Archetype: task.Archetype,
				First: first, Complete: complete, StreamedFirst: early, Timing: out.timing,
			}
			if err != nil {
				kind, fatal := classifyBenchError(err)
				res.Failed, res.Reason, res.ErrText = true, kind, safeBenchError(err, opts.Key)
				ar.results = append(ar.results, res)
				if opts.PerSample && opts.Log != nil {
					opts.Log("sample arm=%-9s tr=%-4s target=%02d/%02d task=%-14s ok=false reason=%-15s complete=%s err=%q",
						ar.spec.Name, opts.Transport, task.Index+1, totalN, task.Archetype, res.Reason, complete.Round(time.Millisecond), res.ErrText)
				}
				if fatal {
					triggerGlobalAbort(kind, ar.spec.Name, task.Index+1, res.ErrText)
					break targetLoop
				}
				if kind != "parse_error" {
					ar.consecErr++
					if ar.consecErr >= terraBenchMaxConsecErr {
						ar.aborted, ar.abortReason = true, kind+": "+res.ErrText
					}
				}
				continue
			}
			ar.consecErr = 0
			res.OK, res.Reason = task.Check(out.calls)
			ar.results = append(ar.results, res)
			if opts.PerSample && opts.Log != nil {
				opts.Log("sample arm=%-9s tr=%-4s target=%02d/%02d task=%-14s ok=%-5t reason=%-17s first=%-7s early=%-5t complete=%-7s tier=%-11s effort=%-11s in=%s out=%s cached=%s cache_write=%s reasoning=%s total=%s",
					ar.spec.Name, opts.Transport, task.Index+1, totalN, task.Archetype, res.OK, res.Reason,
					fmtDur(res.First, res.First > 0), res.StreamedFirst, res.Complete.Round(time.Millisecond),
					res.Timing.ServiceTier, res.Timing.Effort,
					fmtOptInt(res.Timing.InputTokens), fmtOptInt(res.Timing.OutputTokens),
					fmtOptInt(res.Timing.CachedTokens), fmtOptInt(res.Timing.CacheWriteTokens),
					fmtOptInt(res.Timing.ReasoningTokens), fmtOptInt(res.Timing.TotalTokens))
			}
		}
	}
	out := make([]terraArmSummary, len(runners))
	for i, ar := range runners {
		out[i] = summarizeTerraArm(ar.spec, opts.Transport, len(opts.Tasks), ar.results, ar.aborted, ar.abortReason)
	}
	return out, globalAbort, globalReason
}

func formatTerraMatrixReport(model string, start, end int, seed int64, tasks []terraBenchTask, summaries []terraArmSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== Terra Plain-Line Matrix (model=%s, targets=%d..%d, planned=%d, seed=%d, interleaved=true) ===\n",
		model, start, end, len(tasks), seed)
	fmt.Fprintf(&b, "%-10s %-4s %-8s %-5s %-5s %-11s %-9s %-9s %-9s %-9s %-9s %-14s %-11s %s\n",
		"arm", "tr", "ok/scrd", "wrong", "parse", "q/auth/net", "scrd/plan", "first_p50", "first_p95", "done_p50", "done_p95", "tiers", "efforts", "usage_mean(in/out/cached/cw/reas/tot)")
	for _, s := range summaries {
		fmt.Fprintf(&b, "%-10s %-4s %2d/%-5d %-5d %-5d %d/%d/%-7d %2d/%-6d %-9s %-9s %-9s %-9s %-14s %-11s %s/%s/%s/%s/%s/%s\n",
			s.Spec.Name, s.Transport, s.Accurate, s.Scored, s.Wrong, s.ParseFailures,
			s.QuotaFailures, s.AuthFailures, s.NetFailures, s.Scored, s.Planned,
			fmtDur(s.First.P50, s.First.Count > 0), fmtDur(s.First.P95, s.First.Count > 0),
			fmtDur(s.Complete.P50, s.Complete.Count > 0), fmtDur(s.Complete.P95, s.Complete.Count > 0),
			fmtCounts(s.Tiers), fmtCounts(s.Efforts),
			s.In.meanStr(), s.Out.meanStr(), s.Cached.meanStr(), s.CacheWrite.meanStr(), s.Reas.meanStr(), s.Total.meanStr())
	}
	for _, s := range summaries {
		pct := 0.0
		if s.Scored > 0 {
			pct = 100 * float64(s.Accurate) / float64(s.Scored)
		}
		fmt.Fprintf(&b, "\ndetail arm=%s tr=%s acc=%.1f%% (%d/%d scored) wrong=%d parse=%d quota=%d auth=%d net=%d planned=%d early_first=%d aborted=%t\n",
			s.Spec.Name, s.Transport, pct, s.Accurate, s.Scored, s.Wrong, s.ParseFailures,
			s.QuotaFailures, s.AuthFailures, s.NetFailures, s.Planned, s.StreamedEarly, s.Aborted)
		if s.AbortReason != "" {
			fmt.Fprintf(&b, "  abort_reason=%q\n", s.AbortReason)
		}
		fmt.Fprintf(&b, "  first:    min=%s p50=%s p90=%s p95=%s p99=%s max=%s (n=%d)\n",
			fmtDur(s.First.Min, s.First.Count > 0), fmtDur(s.First.P50, s.First.Count > 0), fmtDur(s.First.P90, s.First.Count > 0),
			fmtDur(s.First.P95, s.First.Count > 0), fmtDur(s.First.P99, s.First.Count > 0), fmtDur(s.First.Max, s.First.Count > 0), s.First.Count)
		fmt.Fprintf(&b, "  complete: min=%s p50=%s p90=%s p95=%s p99=%s max=%s (n=%d)\n",
			fmtDur(s.Complete.Min, s.Complete.Count > 0), fmtDur(s.Complete.P50, s.Complete.Count > 0), fmtDur(s.Complete.P90, s.Complete.Count > 0),
			fmtDur(s.Complete.P95, s.Complete.Count > 0), fmtDur(s.Complete.P99, s.Complete.Count > 0), fmtDur(s.Complete.Max, s.Complete.Count > 0), s.Complete.Count)
		fmt.Fprintf(&b, "  usage:    in=%s out=%s cached=%s cache_write=%s reasoning=%s total=%s\n",
			s.In.detailStr(), s.Out.detailStr(), s.Cached.detailStr(), s.CacheWrite.detailStr(), s.Reas.detailStr(), s.Total.detailStr())
		var arch []string
		for k := range s.ArchTotal {
			arch = append(arch, k)
		}
		slices.Sort(arch)
		for i, k := range arch {
			arch[i] = fmt.Sprintf("%s=%d/%d", k, s.ArchOK[k], s.ArchTotal[k])
		}
		fmt.Fprintf(&b, "  tiers=%s efforts=%s wrong_reasons=%s tasks=%s\n", fmtCounts(s.Tiers), fmtCounts(s.Efforts), fmtCounts(s.Reasons), strings.Join(arch, " "))
	}
	byKey := map[string]terraArmSummary{}
	for _, s := range summaries {
		byKey[s.Transport+":"+s.Spec.Name] = s
	}
	for _, tr := range []string{"ws", "http"} {
		for _, pair := range [][2]string{{"none-std", "low-std"}, {"none-fast", "low-fast"}} {
			a, okA := byKey[tr+":"+pair[0]]
			c, okC := byKey[tr+":"+pair[1]]
			if !okA || !okC {
				continue
			}
			var matched, bothOK, onlyA, onlyC, bothMiss int
			for _, tk := range tasks {
				idx := tk.Index
				if !a.ByTargetRan[idx] || !c.ByTargetRan[idx] {
					continue
				}
				matched++
				switch {
				case a.ByTargetOK[idx] && c.ByTargetOK[idx]:
					bothOK++
				case a.ByTargetOK[idx]:
					onlyA++
				case c.ByTargetOK[idx]:
					onlyC++
				default:
					bothMiss++
				}
			}
			fmt.Fprintf(&b, "\nmatched %s (%s vs %s, n=%d): both_ok=%d only_%s=%d only_%s=%d both_miss=%d\n",
				tr, pair[0], pair[1], matched, bothOK, pair[0], onlyA, pair[1], onlyC, bothMiss)
		}
	}
	return b.String()
}

// --- Focused probes: linked effort alternation & overlapping independent requests ---

type linkedTurnReport struct {
	Turn, Depth                                          int
	RequestedEffort, ObservedEffort, ServiceTier, Reason string
	SameSocket, ContextOK                                bool
	First, Complete                                      time.Duration
	Timing                                               DecisionTiming
}

func makeLinkedFrame(title string, labels []string, targetPos int) ([]byte, normBox) {
	img := newCanvas(title)
	pos := []image.Point{{180, 190}, {840, 190}, {180, 510}, {840, 510}}
	var box normBox
	for i := range 4 {
		r := image.Rect(pos[i].X, pos[i].Y, pos[i].X+260, pos[i].Y+110)
		fillRect(img, r, palette[i])
		drawCentered(img, r, 3, labels[i], color.RGBA{255, 255, 255, 255})
		if i == targetPos {
			box = boxFromPixels(r)
		}
	}
	return encodeJPEG(img), box
}

func runLinkedEffortAlternation(ctx context.Context, endpoint, key, model string, fast bool) ([]linkedTurnReport, error) {
	client := newResponsesClient(endpoint, SessionConfig{APIKey: key, Model: model, OpenAIFastMode: fast})
	live, cancelWS, err := newWarmLiveResponses(ctx, strings.Replace(client.endpoint, "http", "ws", 1), key)
	if err != nil {
		return nil, fmt.Errorf("warm socket: %s", safeBenchError(err, key))
	}
	defer func() { cancelWS(); live.close() }()
	live.mu.Lock()
	initialConn := live.conn
	live.mu.Unlock()

	shared := terraBenchSharedPrompt()
	frame1, box1 := makeLinkedFrame("LINKED TURN 1", []string{"ARCHIVE", "EXPORT", "RENAME", "DEPLOY"}, 0)
	frame4, box4 := makeLinkedFrame("LINKED TURN 4", []string{"EXPORT", "DEPLOY", "RENAME", "ARCHIVE"}, 3)
	const codename, tag = "COBALT-73", "AMBER-19"

	steps := []struct {
		effort string
		delta  any
		check  func([]Event) (bool, string)
	}{
		{"low", nil, func(cmds []Event) (bool, string) { return checkCoordClick(cmds, box1, false) }},
		{"none", userMessage("Clicked ARCHIVE. Remember release tag "+tag+". Reply with say containing only the exact project codename from turn 1.", ""),
			func(cmds []Event) (bool, string) {
				for _, c := range cmds {
					if (c.Name == "reply" || c.Name == "done") && strings.Contains(strings.ToUpper(string(c.Args)), codename) {
						return true, "ok"
					}
				}
				return false, "missing_codename"
			}},
		{"low", userMessage("Now emit type with '<codename>/<release tag>' from turns 1 and 2 (uppercase, no spaces).", ""),
			func(cmds []Event) (bool, string) {
				for _, c := range cmds {
					if c.Name == "type" && strings.Contains(strings.ToUpper(string(c.Args)), codename+"/"+tag) {
						return true, "ok"
					}
				}
				return false, "missing_combined_code"
			}},
		{"none", userMessage("Layout changed. Click the same button label you clicked in turn 1.", imageURL(frame4)),
			func(cmds []Event) (bool, string) { return checkCoordClick(cmds, box4, false) }},
	}

	var reports []linkedTurnReport
	var parent responseLink
	for i, st := range steps {
		req := client.request("", st.effort, nil)
		var delta []any
		if i == 0 {
			req.Input = []any{
				terraDeveloperMessage(shared),
				userMessage("Project codename is "+codename+". Remember it for later turns. Now click ARCHIVE.", imageURL(frame1)),
			}
		} else {
			delta = []any{st.delta}
		}
		out, first, complete, _, err := runPlainRequest(ctx, "ws", client, live, req, parent, delta)
		if err != nil {
			return reports, fmt.Errorf("turn %d (%s): %s", i+1, st.effort, safeBenchError(err, key))
		}
		live.mu.Lock()
		same := live.conn == initialConn && live.conn != nil
		live.mu.Unlock()
		ok, reason := st.check(out.calls)
		reports = append(reports, linkedTurnReport{
			Turn: i + 1, Depth: out.timing.Depth,
			RequestedEffort: st.effort, ObservedEffort: out.timing.Effort,
			ServiceTier: out.timing.ServiceTier, SameSocket: same, ContextOK: ok, Reason: reason,
			First: first, Complete: complete, Timing: out.timing,
		})
		parent = out.link
	}
	return reports, nil
}

type overlapPairReport struct {
	Mode               string
	WallTotal, Overlap time.Duration
	Results            [2]terraSampleResult
}

func runOverlappingPair(ctx context.Context, mode, endpoint, key, model string, fast bool, tasks [2]terraBenchTask) (overlapPairReport, error) {
	rep := overlapPairReport{Mode: mode}
	shared := terraBenchSharedPrompt()
	efforts, transports := [2]string{"low", "none"}, [2]string{"http", "http"}
	if mode == "WS_x_HTTP" {
		transports = [2]string{"ws", "http"}
	}
	clients := [2]responsesClient{
		newResponsesClient(endpoint, SessionConfig{APIKey: key, Model: model, OpenAIFastMode: fast}),
		newResponsesClient(endpoint, SessionConfig{APIKey: key, Model: model, OpenAIFastMode: fast}),
	}
	var live *liveResponses
	var cancelWS context.CancelFunc
	if transports[0] == "ws" {
		var err error
		live, cancelWS, err = newWarmLiveResponses(ctx, strings.Replace(clients[0].endpoint, "http", "ws", 1), key)
		if err != nil {
			return rep, fmt.Errorf("warm socket: %s", safeBenchError(err, key))
		}
		defer func() { cancelWS(); live.close() }()
	}
	var starts, ends [2]time.Time
	var wg sync.WaitGroup
	wall := time.Now()
	for i := range 2 {
		wg.Go(func() {
			req := terraBuildPlainRequest(clients[i], shared, efforts[i], tasks[i].Instruction, tasks[i].ImageURL)
			starts[i] = time.Now()
			var ws *liveResponses
			if transports[i] == "ws" {
				ws = live
			}
			out, first, complete, early, err := runPlainRequest(ctx, transports[i], clients[i], ws, req, responseLink{}, nil)
			ends[i] = time.Now()
			r := terraSampleResult{
				Arm: fmt.Sprintf("req%d-%s", i+1, efforts[i]), Transport: transports[i],
				TargetIdx: tasks[i].Index, Archetype: tasks[i].Archetype,
				First: first, Complete: complete, StreamedFirst: early, Timing: out.timing,
			}
			if err != nil {
				r.Failed, r.Reason, r.ErrText = true, "error", safeBenchError(err, key)
			} else {
				r.OK, r.Reason = tasks[i].Check(out.calls)
			}
			rep.Results[i] = r
		})
	}
	wg.Wait()
	rep.WallTotal = time.Since(wall)
	latestStart, earliestEnd := starts[0], ends[0]
	if starts[1].After(latestStart) {
		latestStart = starts[1]
	}
	if ends[1].Before(earliestEnd) {
		earliestEnd = ends[1]
	}
	if earliestEnd.After(latestStart) {
		rep.Overlap = earliestEnd.Sub(latestStart)
	}
	return rep, nil
}

// ============================================================================
// OPT-IN BILLABLE LIVE TESTS (skipped unless OMADIVE_TERRA_BENCH=1)
// ============================================================================

func TestTerraMatrix(t *testing.T) {
	requireTerraBenchOptIn(t)
	key, defaultModel, err := resolveTerraBenchAuth()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseTerraBenchConfig(os.Getenv, defaultModel)
	if err != nil {
		t.Fatal(err)
	}
	allTasks := generateTerraBenchTasks(cfg.Seed, cfg.N)
	tasks := allTasks[cfg.Start-1 : cfg.N]
	transports := []string{cfg.Transport}
	if cfg.Transport == "both" {
		transports = []string{"ws", "http"}
	}
	var summaries []terraArmSummary
	var globalAbort bool
	var globalReason string
	for _, tr := range transports {
		if globalAbort {
			for _, arm := range cfg.Cells {
				summaries = append(summaries, summarizeTerraArm(arm, tr, len(tasks), nil, true, globalReason))
			}
			continue
		}
		armSums, aborted, reason := runTerraMatrixInterleaved(t.Context(), terraMatrixRunOptions{
			Key: key, Model: cfg.Model, Transport: tr, Start: cfg.Start, TotalN: cfg.N,
			Arms: cfg.Cells, Tasks: tasks, PerSample: cfg.PerSample, Log: t.Logf,
		})
		summaries = append(summaries, armSums...)
		if aborted {
			globalAbort, globalReason = true, reason
		}
	}
	t.Log("\n" + formatTerraMatrixReport(cfg.Model, cfg.Start, cfg.N, cfg.Seed, tasks, summaries))
	if err := matrixIncompleteErr(summaries, globalAbort, globalReason); err != nil {
		t.Fatal(err)
	}
}

func TestTerraLinkedEffortAlternation(t *testing.T) {
	requireTerraBenchOptIn(t)
	key, defaultModel, err := resolveTerraBenchAuth()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseTerraBenchConfig(os.Getenv, defaultModel)
	if err != nil {
		t.Fatal(err)
	}
	reports, err := runLinkedEffortAlternation(t.Context(), "", key, cfg.Model, cfg.FastMode)
	for _, r := range reports {
		t.Logf("linked turn=%d req=%-4s obs=%-11s tier=%-11s depth=%d same_socket=%t ok=%t reason=%-16s first=%-7s complete=%-7s in=%s out=%s cached=%s cw=%s reas=%s tot=%s",
			r.Turn, r.RequestedEffort, r.ObservedEffort, r.ServiceTier, r.Depth, r.SameSocket, r.ContextOK, r.Reason,
			fmtDur(r.First, r.First > 0), r.Complete.Round(time.Millisecond),
			fmtOptInt(r.Timing.InputTokens), fmtOptInt(r.Timing.OutputTokens),
			fmtOptInt(r.Timing.CachedTokens), fmtOptInt(r.Timing.CacheWriteTokens),
			fmtOptInt(r.Timing.ReasoningTokens), fmtOptInt(r.Timing.TotalTokens))
	}
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range reports {
		if r.Depth != i+1 || !r.SameSocket || !r.ContextOK || r.ObservedEffort != r.RequestedEffort {
			t.Errorf("turn %d failed: %+v", r.Turn, r)
		}
	}
}

func TestTerraOverlappingIndependentRequests(t *testing.T) {
	requireTerraBenchOptIn(t)
	key, defaultModel, err := resolveTerraBenchAuth()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseTerraBenchConfig(os.Getenv, defaultModel)
	if err != nil {
		t.Fatal(err)
	}
	pair := generateTerraBenchTasks(cfg.Seed+101, 2)
	for _, mode := range []string{"HTTP_x_HTTP", "WS_x_HTTP"} {
		t.Run(mode, func(t *testing.T) {
			rep, err := runOverlappingPair(t.Context(), mode, "", key, cfg.Model, cfg.FastMode, [2]terraBenchTask{pair[0], pair[1]})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("overlap mode=%s wall=%s overlap=%s", rep.Mode, rep.WallTotal.Round(time.Millisecond), rep.Overlap.Round(time.Millisecond))
			for _, r := range rep.Results {
				t.Logf("  %s tr=%s task=%s ok=%t fail=%t reason=%s first=%s complete=%s tier=%s effort=%s in=%s out=%s cached=%s cw=%s reas=%s tot=%s err=%q",
					r.Arm, r.Transport, r.Archetype, r.OK, r.Failed, r.Reason,
					fmtDur(r.First, r.First > 0), r.Complete.Round(time.Millisecond),
					r.Timing.ServiceTier, r.Timing.Effort,
					fmtOptInt(r.Timing.InputTokens), fmtOptInt(r.Timing.OutputTokens),
					fmtOptInt(r.Timing.CachedTokens), fmtOptInt(r.Timing.CacheWriteTokens),
					fmtOptInt(r.Timing.ReasoningTokens), fmtOptInt(r.Timing.TotalTokens), r.ErrText)
				if r.Failed || !r.OK {
					t.Errorf("%s failed=%t ok=%t reason=%s err=%s", r.Arm, r.Failed, r.OK, r.Reason, r.ErrText)
				}
			}
		})
	}
}

// ============================================================================
// OFFLINE TESTS (always run, zero network or API keys)
// ============================================================================

func startMockPlainServer(t *testing.T, key string, serve func(context.Context, []byte, func(string))) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			c.SetReadLimit(8 << 20)
			defer c.CloseNow()
			for {
				_, raw, err := c.Read(r.Context())
				if err != nil {
					return
				}
				serve(r.Context(), raw, func(ev string) { _ = c.Write(r.Context(), websocket.MessageText, []byte(ev)) })
			}
		}
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		flusher := w.(http.Flusher)
		serve(r.Context(), raw, func(ev string) { fmt.Fprintf(w, "data: %s\n\n", ev); flusher.Flush() })
	}))
	t.Cleanup(srv.Close)
	return srv
}

func syntheticPlainLines(task terraBenchTask) []string {
	cx, cy := task.TargetBox.center()
	switch task.Archetype {
	case "button_click", "row_action":
		return []string{fmt.Sprintf("click %.0f %.0f", cx, cy), "done"} // no label required
	case "icon_click":
		return []string{fmt.Sprintf("click_icon %.0f %.0f %s", cx, cy, task.TargetLabel), "done"}
	case "click_and_type":
		return []string{fmt.Sprintf("click %.0f %.0f", cx, cy), fmt.Sprintf(`type %s\n`, task.TargetText), "done"}
	case "wait_yield":
		return []string{"wait"}
	default:
		panic("unknown archetype: " + task.Archetype)
	}
}

func syntheticPlainCompleted(id, tier, effort, text string, includeUsage bool, cached, cw, reas int) string {
	usage := ""
	if includeUsage {
		usage = fmt.Sprintf(`,"usage":{"input_tokens":1500,"input_tokens_details":{"cached_tokens":%d,"cache_write_tokens":%d},"output_tokens":%d,"output_tokens_details":{"reasoning_tokens":%d},"total_tokens":%d}`,
			cached, cw, 18+reas, reas, 1518+reas)
	}
	return fmt.Sprintf(`{"id":%q,"status":"completed","service_tier":%q,"reasoning":{"effort":%q}%s,"output":[{"type":"message","content":[{"type":"output_text","text":%s}]}]}`,
		id, tier, effort, usage, quote(text))
}

func TestTerraBenchConfigTasksAndPlainRequest(t *testing.T) {
	cfg, err := parseTerraBenchConfig(func(string) string { return "" }, "")
	if err != nil || cfg.Start != 1 || cfg.N != 50 || cfg.Transport != "ws" || len(cfg.Cells) != 4 || cfg.Model != terraModel {
		t.Fatalf("bad defaults: %+v %v", cfg, err)
	}
	for _, bad := range []map[string]string{
		{"OMADIVE_TERRA_BENCH_N": "0"}, {"OMADIVE_TERRA_BENCH_N": "201"},
		{"OMADIVE_TERRA_BENCH_START": "0"}, {"OMADIVE_TERRA_BENCH_START": "51"},
		{"OMADIVE_TERRA_BENCH_START": "11", "OMADIVE_TERRA_BENCH_N": "10"},
		{"OMADIVE_TERRA_BENCH_TRANSPORT": "grpc"}, {"OMADIVE_TERRA_BENCH_CELLS": "bogus"},
	} {
		if _, err := parseTerraBenchConfig(func(k string) string { return bad[k] }, terraModel); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}
	if rc, err := parseTerraBenchConfig(func(k string) string {
		return map[string]string{"OMADIVE_TERRA_BENCH_START": "27", "OMADIVE_TERRA_BENCH_N": "27", "OMADIVE_TERRA_BENCH_CELLS": "none-fast"}[k]
	}, terraModel); err != nil || rc.Start != 27 || rc.N != 27 || len(rc.Cells) != 1 || rc.Cells[0].Name != "none-fast" {
		t.Fatalf("bad resume range cfg: %+v %v", rc, err)
	}
	// Resuming target 27..27 or 28..50 must produce identical targets to a full 1..50 run.
	full30 := generateTerraBenchTasks(terraBenchDefaultSeed, 30)
	sub27 := generateTerraBenchTasks(terraBenchDefaultSeed, 27)
	if full30[26].Index != 26 || sub27[26].Index != 26 || full30[26].Instruction != sub27[26].Instruction || !bytes.Equal(full30[26].JPEG, sub27[26].JPEG) {
		t.Fatal("target 27 generation drifted between N=27 and N=30")
	}
	shared := terraBenchSharedPrompt()
	if len(shared) < minExplicitCacheChars {
		t.Fatalf("FastPrompt len=%d < %d", len(shared), minExplicitCacheChars)
	}
	c := newResponsesClient("http://example.invalid", SessionConfig{APIKey: "k"})
	b, _ := json.Marshal(terraBuildPlainRequest(c, shared, "none", "Click SAVE", "data:image/jpeg;base64,AA=="))
	if s := string(b); !strings.Contains(s, `"role":"developer"`) || !strings.Contains(s, `"prompt_cache_breakpoint":{"mode":"explicit"}`) ||
		!strings.Contains(s, `"store":false`) || strings.Contains(s, `"tools"`) {
		t.Fatalf("unexpected plain request: %s", s)
	}
	if sb, _ := json.Marshal(terraBuildPlainRequest(c, "short", "none", "hi", "")); strings.Contains(string(sb), "prompt_cache_breakpoint") {
		t.Fatalf("short prompt should omit breakpoint: %s", sb)
	}
	if safe := safeBenchError(errors.New("err sk-123\nline2"), "sk-123"); strings.Contains(safe, "sk-123") || strings.ContainsAny(safe, "\r\n") {
		t.Fatalf("unsafe error: %q", safe)
	}

	// Deterministic 1280x800 JPEGs, non-overlapping boxes, golden checks including no-action wait.
	a, d := generateTerraBenchTasks(terraBenchDefaultSeed, 10), generateTerraBenchTasks(terraBenchDefaultSeed, 10)
	seen := map[string]int{}
	for i := range a {
		if a[i].Archetype != d[i].Archetype || a[i].Instruction != d[i].Instruction || !bytes.Equal(a[i].JPEG, d[i].JPEG) {
			t.Fatalf("task %d not deterministic", i)
		}
		seen[a[i].Archetype]++
		if jc, err := jpeg.DecodeConfig(bytes.NewReader(a[i].JPEG)); err != nil || jc.Width != terraBenchCanvasW || jc.Height != terraBenchCanvasH {
			t.Fatalf("task %d bad JPEG %+v %v", i, jc, err)
		}
		for j := range a[i].Boxes {
			for k := j + 1; k < len(a[i].Boxes); k++ {
				if a[i].Boxes[j].Overlaps(a[i].Boxes[k]) {
					t.Fatalf("task %d overlapping boxes", i)
				}
			}
		}
		var cmds []Event
		for _, line := range syntheticPlainLines(a[i]) {
			ev, err := parseTerraFastLine(line)
			if err != nil {
				t.Fatalf("task %d parse %q: %v", i, line, err)
			}
			cmds = append(cmds, ev)
		}
		if ok, reason := a[i].Check(cmds); !ok || reason != "ok" {
			t.Fatalf("task %d (%s) golden failed: %s", i, a[i].Archetype, reason)
		}
		if ok, _ := a[i].Check(nil); ok {
			t.Fatalf("task %d accepted empty commands", i)
		}
	}
	if len(seen) != 5 || seen["wait_yield"] != 2 {
		t.Fatalf("unexpected archetype counts: %v", seen)
	}
}

func TestTerraBenchMatrixOffline(t *testing.T) {
	tasks := generateTerraBenchTasks(terraBenchDefaultSeed, 5)
	byInstr := make(map[string]terraBenchTask, len(tasks))
	for _, tk := range tasks {
		byInstr[tk.Instruction] = tk
	}
	const key = "sk-offline-test"
	var orderMu sync.Mutex
	var reqOrder []string
	var seq atomic.Int64

	srv := startMockPlainServer(t, key, func(_ context.Context, raw []byte, send func(string)) {
		var env struct {
			ServiceTier string            `json:"service_tier"`
			Reasoning   map[string]string `json:"reasoning"`
			Tools       []json.RawMessage `json:"tools"`
			Store       bool              `json:"store"`
			Input       []struct {
				Role    string `json:"role"`
				Content []struct {
					Text       string            `json:"text"`
					Breakpoint map[string]string `json:"prompt_cache_breakpoint"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Errorf("bad json: %v", err)
			return
		}
		if env.Store || len(env.Tools) != 0 || env.Input[0].Role != "developer" || env.Input[0].Content[0].Breakpoint["mode"] != "explicit" {
			t.Errorf("request violated plain-line/cache invariants: store=%t tools=%d", env.Store, len(env.Tools))
			return
		}
		task := byInstr[env.Input[1].Content[0].Text]
		effort, tier := env.Reasoning["effort"], "default"
		if env.ServiceTier == "fast" {
			tier = "fast"
		}
		orderMu.Lock()
		reqOrder = append(reqOrder, fmt.Sprintf("%d:%s:%s", task.Index, effort, tier))
		orderMu.Unlock()

		id := fmt.Sprintf("r_%d", seq.Add(1))
		if effort == "low" && tier == "default" && task.Index == 4 {
			send(`{"type":"error","code":"rate_limit_exceeded","message":"PRIVATE_BODY ` + key + `"}`)
			return
		}
		lines := syntheticPlainLines(task)
		if effort == "none" && tier == "default" && task.Index == 1 {
			lines = []string{"click 10 10", "done"} // intentional coord miss
		}
		full := strings.Join(lines, "\n") + "\n"
		send(fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id))
		send(fmt.Sprintf(`{"type":"response.output_text.delta","delta":%s}`, quote(lines[0]+"\n")))
		time.Sleep(20 * time.Millisecond) // verifies first actionable line precedes response.completed
		if len(lines) > 1 {
			send(fmt.Sprintf(`{"type":"response.output_text.delta","delta":%s}`, quote(strings.Join(lines[1:], "\n")+"\n")))
		}
		includeUsage := !(effort == "none" && tier == "fast" && task.Index == 0)
		reas, cached, cw := 0, 1200, 0
		if effort == "low" {
			reas = 18
		}
		if task.Index == 0 {
			cached, cw = 0, 1200
		}
		send(`{"type":"response.completed","response":` + syntheticPlainCompleted(id, tier, effort, full, includeUsage, cached, cw, reas) + `}`)
	})

	for _, tr := range []string{"ws", "http"} {
		t.Run(tr, func(t *testing.T) {
			orderMu.Lock()
			reqOrder = nil
			orderMu.Unlock()
			var logs []string
			summaries, globalAbort, globalReason := runTerraMatrixInterleaved(t.Context(), terraMatrixRunOptions{
				Endpoint: srv.URL, Key: key, Model: terraModel, Transport: tr,
				Start: 1, TotalN: len(tasks), Arms: allTerraArms, Tasks: tasks, PerSample: true,
				Log: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
			})
			report := formatTerraMatrixReport(terraModel, 1, len(tasks), terraBenchDefaultSeed, tasks, summaries)
			if all := strings.Join(logs, "\n") + report; strings.Contains(all, key) || strings.Contains(all, "PRIVATE_BODY") {
				t.Fatalf("leaked secret or provider error body:\n%s", all)
			}
			if globalAbort {
				t.Fatalf("unexpected global abort on transient rate limit: %s", globalReason)
			}
			// low-std had 1 net failure -> matrixIncompleteErr must flag it clearly.
			if err := matrixIncompleteErr(summaries, globalAbort, globalReason); err == nil || !strings.Contains(err.Error(), "low-std") {
				t.Fatalf("expected incomplete error for low-std, got %v", err)
			}
			orderMu.Lock()
			gotOrder := slices.Clone(reqOrder)
			orderMu.Unlock()
			for ti := range len(tasks) {
				for k := range 4 {
					if !strings.HasPrefix(gotOrder[ti*4+k], fmt.Sprintf("%d:", ti)) {
						t.Fatalf("not interleaved at %d: %v", ti*4+k, gotOrder)
					}
				}
			}
			byName := map[string]terraArmSummary{}
			for _, s := range summaries {
				byName[s.Spec.Name] = s
			}
			if s := byName["none-std"]; s.Accurate != 4 || s.Wrong != 1 || s.Scored != 5 || s.Reasons["coord_miss"] != 1 || s.CacheWrite.Sum != 1200 || s.StreamedEarly != 4 || s.First.P50 >= s.Complete.P50 {
				t.Fatalf("bad none-std (first must precede complete): %+v", s)
			}
			if s := byName["none-fast"]; s.Accurate != 5 || s.Scored != 5 || s.In.Observed != 4 || s.CacheWrite.Observed != 4 || s.Reas.Observed != 4 || s.Reas.Sum != 0 {
				t.Fatalf("bad none-fast (nil vs zero): %+v", s)
			}
			// Transient failure on target 4 must NOT count as a wrong model decision.
			if s := byName["low-std"]; s.Accurate != 4 || s.Wrong != 0 || s.Scored != 4 || s.NetFailures != 1 || s.Reas.Sum != 4*18 {
				t.Fatalf("bad low-std: %+v", s)
			}
			if s := byName["low-fast"]; s.Accurate != 5 || s.Scored != 5 || s.Tiers["fast"] != 5 || s.Efforts["low"] != 5 {
				t.Fatalf("bad low-fast: %+v", s)
			}
		})
	}

	// Verify resumed sub-range (targets 3..5) runs ONLY targets 3..5 with original indices and passes complete check.
	t.Run("resume_range_3_to_5", func(t *testing.T) {
		sub := tasks[2:5]
		orderMu.Lock()
		reqOrder = nil
		orderMu.Unlock()
		summaries, aborted, reason := runTerraMatrixInterleaved(t.Context(), terraMatrixRunOptions{
			Endpoint: srv.URL, Key: key, Model: terraModel, Transport: "http",
			Start: 3, TotalN: len(tasks), Arms: []terraArmSpec{{"none-fast", "none", true}}, Tasks: sub,
		})
		if aborted || matrixIncompleteErr(summaries, aborted, reason) != nil {
			t.Fatalf("resumed range failed: aborted=%t reason=%s sums=%+v", aborted, reason, summaries)
		}
		if len(summaries) != 1 || summaries[0].Planned != 3 || summaries[0].Scored != 3 || summaries[0].Accurate != 3 {
			t.Fatalf("unexpected resumed summary: %+v", summaries)
		}
		orderMu.Lock()
		gotOrder := slices.Clone(reqOrder)
		orderMu.Unlock()
		wantOrder := []string{"2:none:fast", "3:none:fast", "4:none:fast"}
		if !slices.Equal(gotOrder, wantOrder) {
			t.Fatalf("resumed order=%v, want %v", gotOrder, wantOrder)
		}
	})

	// Verify immediate global abort on quota/auth errors stops ALL arms on the first hit (zero wasted retries).
	for _, errCode := range []string{"credit_balance_exhausted", "insufficient_quota", "api_key_spend_limit_exceeded", "invalid_api_key"} {
		t.Run("global_abort_"+errCode, func(t *testing.T) {
			var hits atomic.Int64
			abortSrv := startMockPlainServer(t, key, func(_ context.Context, raw []byte, send func(string)) {
				n := hits.Add(1)
				if n == 2 {
					send(`{"type":"error","code":` + quote(errCode) + `,"message":"SECRET_BODY ` + key + `"}`)
					return
				}
				var env struct {
					Reasoning map[string]string `json:"reasoning"`
					Input     []struct{ Content []struct{ Text string } } `json:"input"`
				}
				_ = json.Unmarshal(raw, &env)
				tk := byInstr[env.Input[1].Content[0].Text]
				full := strings.Join(syntheticPlainLines(tk), "\n") + "\n"
				id := fmt.Sprintf("a_%d", n)
				send(fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id))
				send(fmt.Sprintf(`{"type":"response.output_text.delta","delta":%s}`, quote(full)))
				send(`{"type":"response.completed","response":` + syntheticPlainCompleted(id, "default", env.Reasoning["effort"], full, true, 1000, 0, 0) + `}`)
			})
			var logs []string
			summaries, aborted, reason := runTerraMatrixInterleaved(t.Context(), terraMatrixRunOptions{
				Endpoint: abortSrv.URL, Key: key, Model: terraModel, Transport: "ws",
				Start: 1, TotalN: len(tasks), Arms: allTerraArms, Tasks: tasks, PerSample: true,
				Log: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
			})
			if !aborted || !strings.Contains(reason, errCode) {
				t.Fatalf("expected global abort for %s, got aborted=%t reason=%q", errCode, aborted, reason)
			}
			// Exactly 2 calls total (1 success + 1 fatal error); zero extra calls on remaining arms!
			if got := hits.Load(); got != 2 {
				t.Fatalf("wasted calls after fatal %s: total calls=%d, want 2", errCode, got)
			}
			if err := matrixIncompleteErr(summaries, aborted, reason); err == nil {
				t.Fatalf("TestTerraMatrix must fail on incomplete aborted arms")
			}
			// Verify quota/auth failure is separated from wrong decisions in accuracy counts.
			var totalWrong, totalQuota, totalAuth, totalScored int
			for _, s := range summaries {
				if !s.Aborted {
					t.Fatalf("arm %s not marked aborted", s.Spec.Name)
				}
				totalWrong += s.Wrong
				totalQuota += s.QuotaFailures
				totalAuth += s.AuthFailures
				totalScored += s.Scored
			}
			if totalWrong != 0 || totalScored != 1 || (errCode == "invalid_api_key" && totalAuth != 1) || (errCode != "invalid_api_key" && totalQuota != 1) {
				t.Fatalf("quota/auth leaked into accuracy counts: wrong=%d scored=%d quota=%d auth=%d", totalWrong, totalScored, totalQuota, totalAuth)
			}
			report := formatTerraMatrixReport(terraModel, 1, len(tasks), terraBenchDefaultSeed, tasks, summaries)
			if all := strings.Join(logs, "\n") + report; strings.Contains(all, key) || strings.Contains(all, "SECRET_BODY") {
				t.Fatalf("leaked secret or provider body:\n%s", all)
			}
		})
	}
}

func TestTerraLinkedAndOverlapProbesOffline(t *testing.T) {
	t.Run("linked effort alternation", func(t *testing.T) {
		type state struct{ codename, tag string }
		var mu sync.Mutex
		chain := map[string]state{}
		var turn atomic.Int32
		srv := startMockPlainServer(t, "test-key", func(_ context.Context, raw []byte, send func(string)) {
			var req struct {
				Previous  string            `json:"previous_response_id"`
				Reasoning map[string]string `json:"reasoning"`
			}
			_ = json.Unmarshal(raw, &req)
			n := int(turn.Add(1))
			id, effort, body := fmt.Sprintf("l%d", n), req.Reasoning["effort"], string(raw)
			mu.Lock()
			var st state
			if n == 1 {
				if strings.Contains(body, "COBALT-73") {
					st.codename = "COBALT-73"
				}
			} else {
				var ok bool
				if st, ok = chain[req.Previous]; !ok {
					mu.Unlock()
					t.Errorf("turn %d unknown previous_response_id %q", n, req.Previous)
					return
				}
				if strings.Contains(body, "COBALT-73") || (n == 4 && strings.Contains(body, "ARCHIVE")) {
					t.Errorf("turn %d resent prior context", n)
				}
				if n == 2 && strings.Contains(body, "AMBER-19") {
					st.tag = "AMBER-19"
				}
			}
			chain[id] = st
			mu.Unlock()

			var line string
			switch n {
			case 1:
				_, b1 := makeLinkedFrame("LINKED TURN 1", []string{"ARCHIVE", "EXPORT", "RENAME", "DEPLOY"}, 0)
				cx, cy := b1.center()
				line = fmt.Sprintf("click %.0f %.0f", cx, cy)
			case 2:
				line = "say " + st.codename
			case 3:
				line = "type " + st.codename + "/" + st.tag
			case 4:
				_, b4 := makeLinkedFrame("LINKED TURN 4", []string{"EXPORT", "DEPLOY", "RENAME", "ARCHIVE"}, 3)
				cx, cy := b4.center()
				line = fmt.Sprintf("click %.0f %.0f", cx, cy)
			}
			send(fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id))
			send(fmt.Sprintf(`{"type":"response.output_text.delta","delta":%s}`, quote(line+"\n")))
			send(`{"type":"response.completed","response":` + syntheticPlainCompleted(id, "default", effort, line+"\n", true, 1200, 0, 0) + `}`)
		})
		reports, err := runLinkedEffortAlternation(t.Context(), srv.URL, "test-key", terraModel, false)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"low", "none", "low", "none"}
		for i, r := range reports {
			if r.RequestedEffort != want[i] || r.ObservedEffort != want[i] || r.Depth != i+1 || !r.SameSocket || !r.ContextOK {
				t.Fatalf("turn %d failed: %+v", r.Turn, r)
			}
		}
	})

	pair := generateTerraBenchTasks(terraBenchDefaultSeed+101, 2)
	tasks := [2]terraBenchTask{pair[0], pair[1]}
	byInstr := map[string]terraBenchTask{tasks[0].Instruction: tasks[0], tasks[1].Instruction: tasks[1]}
	for _, mode := range []string{"HTTP_x_HTTP", "WS_x_HTTP"} {
		t.Run("overlap_"+mode, func(t *testing.T) {
			arrived, release := make(chan struct{}, 2), make(chan struct{})
			var once sync.Once
			var seq atomic.Int64
			srv := startMockPlainServer(t, "test-key", func(ctx context.Context, raw []byte, send func(string)) {
				var env struct {
					Reasoning map[string]string `json:"reasoning"`
					Input     []struct{ Content []struct{ Text string } } `json:"input"`
				}
				_ = json.Unmarshal(raw, &env)
				arrived <- struct{}{}
				if len(arrived) == 2 {
					once.Do(func() { time.Sleep(25 * time.Millisecond); close(release) })
				}
				select {
				case <-release:
				case <-ctx.Done():
					return
				}
				id := fmt.Sprintf("ov_%d", seq.Add(1))
				lines := syntheticPlainLines(byInstr[env.Input[1].Content[0].Text])
				full := strings.Join(lines, "\n")
				send(fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id))
				send(fmt.Sprintf(`{"type":"response.output_text.delta","delta":%s}`, quote(lines[0]+"\n")))
				send(`{"type":"response.completed","response":` + syntheticPlainCompleted(id, "default", env.Reasoning["effort"], full, true, 1000, 0, 0) + `}`)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			rep, err := runOverlappingPair(ctx, mode, srv.URL, "test-key", terraModel, false, tasks)
			if err != nil || rep.Overlap <= 0 {
				t.Fatalf("overlap failed: err=%v overlap=%s", err, rep.Overlap)
			}
			for _, r := range rep.Results {
				if r.Failed || !r.OK {
					t.Fatalf("result failed: %+v", r)
				}
			}
		})
	}
	t.Run("same liveResponses socket rejects overlap", func(t *testing.T) {
		w, peer := newResponseWire(t)
		defer w.close()
		first := wireDecision(t, w, decision{request: newResponsesClient("", SessionConfig{}).request("rules", "low", nil)})
		peer.readResponse("response.create")
		if _, _, _, _, err := runPlainRequest(t.Context(), "ws", newResponsesClient("", SessionConfig{}), w, newResponsesClient("", SessionConfig{}).request("", "none", nil), responseLink{}, nil); err == nil || !strings.Contains(err.Error(), "busy") {
			t.Fatalf("expected busy error, got %v", err)
		}
		peer.send(`{"type":"response.completed","response":{"id":"r1","status":"completed","service_tier":"default","reasoning":{"effort":"low"},"output":[]}}`)
		if res := receive(t, first); res.err != nil {
			t.Fatal(res.err)
		}
	})
}
