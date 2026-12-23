package stream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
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
	"github.com/ribeck18/omadive/internal/screen"
)

const (
	terraResolutionDefaultN     = 10
	terraResolutionMaxN         = 50
	terraResolutionMaxConsecErr = 3
)

type terraResolutionSpec struct {
	Name          string
	Width, Height int
}

var allTerraResolutions = []terraResolutionSpec{
	{"1280x800", 1280, 800},
	{"960x600", 960, 600},
	{"768x480", 768, 480},
}

type terraResolutionConfig struct {
	Start, N      int
	Model, Effort string
	Seed          int64
	FastMode      bool
}

func requireTerraResolutionOptIn(t *testing.T) {
	t.Helper()
	switch v := strings.TrimSpace(os.Getenv("OMADIVE_TERRA_RESOLUTION")); v {
	case "":
		t.Skip("set OMADIVE_TERRA_RESOLUTION=1 to run billable Terra resolution experiment")
	case "1":
	default:
		t.Fatalf("invalid OMADIVE_TERRA_RESOLUTION=%q (use 1)", v)
	}
}

func parseTerraResolutionConfig(getenv func(string) string, defaultModel string) (terraResolutionConfig, error) {
	cfg := terraResolutionConfig{
		Start: 1, N: terraResolutionDefaultN,
		Model: firstNonEmpty(defaultModel, terraModel), Effort: fastEffortNone, Seed: terraBenchDefaultSeed,
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_TERRA_RESOLUTION_N")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > terraResolutionMaxN {
			return cfg, fmt.Errorf("OMADIVE_TERRA_RESOLUTION_N must be in [1, %d]", terraResolutionMaxN)
		}
		cfg.N = n
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_TERRA_RESOLUTION_START")); raw != "" {
		start, err := strconv.Atoi(raw)
		if err != nil || start < 1 || start > cfg.N {
			return cfg, fmt.Errorf("OMADIVE_TERRA_RESOLUTION_START must be in [1, %d]", cfg.N)
		}
		cfg.Start = start
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_TERRA_RESOLUTION_MODEL")); raw != "" {
		cfg.Model = raw
	}
	if raw := strings.TrimSpace(strings.ToLower(getenv("OMADIVE_TERRA_RESOLUTION_EFFORT"))); raw != "" {
		if raw != fastEffortNone && raw != fastEffortLow {
			return cfg, errors.New("OMADIVE_TERRA_RESOLUTION_EFFORT must be none or low")
		}
		cfg.Effort = raw
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_TERRA_RESOLUTION_SEED")); raw != "" {
		seed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return cfg, errors.New("OMADIVE_TERRA_RESOLUTION_SEED must be an int64")
		}
		cfg.Seed = seed
	}
	switch strings.TrimSpace(getenv("OMADIVE_TERRA_BENCH_FAST")) {
	case "", "0", "false":
	case "1", "true":
		cfg.FastMode = true
	default:
		return cfg, errors.New("OMADIVE_TERRA_BENCH_FAST must be 0 or 1")
	}
	return cfg, nil
}

// scaleTaskJPEG downscales a synthetic task JPEG via production screen.Downscale
// box averaging at terraBenchJPEGQuality. Native 1280x800 frames stay unchanged.
func scaleTaskJPEG(srcJPEG []byte, width, height int) ([]byte, error) {
	hdr, err := jpeg.DecodeConfig(bytes.NewReader(srcJPEG))
	if err != nil {
		return nil, fmt.Errorf("decode jpeg header: %w", err)
	}
	if width <= 0 || height <= 0 || width > hdr.Width || height > hdr.Height {
		return nil, fmt.Errorf("invalid target size %dx%d for source %dx%d", width, height, hdr.Width, hdr.Height)
	}
	if hdr.Width == width && hdr.Height == height {
		return slices.Clone(srcJPEG), nil
	}
	img, err := jpeg.Decode(bytes.NewReader(srcJPEG))
	if err != nil {
		return nil, fmt.Errorf("decode jpeg: %w", err)
	}
	b := img.Bounds()
	sw, sh := b.Dx(), b.Dy()
	rgba := image.NewRGBA(image.Rect(0, 0, sw, sh))
	draw.Draw(rgba, rgba.Bounds(), img, b.Min, draw.Src)
	rgb := make([]byte, sw*sh*3)
	for si, di := 0, 0; si < len(rgba.Pix); si, di = si+4, di+3 {
		rgb[di], rgb[di+1], rgb[di+2] = rgba.Pix[si], rgba.Pix[si+1], rgba.Pix[si+2]
	}
	return encodeJPEG(screen.Downscale(rgb, sw, sh, width, height)), nil
}

type scaledTaskFrame struct {
	ImageURL  string
	JPEGBytes int
}

func prepareResolutionFrames(tasks []terraBenchTask, specs []terraResolutionSpec) ([][]scaledTaskFrame, error) {
	frames := make([][]scaledTaskFrame, len(specs))
	for ri, spec := range specs {
		frames[ri] = make([]scaledTaskFrame, len(tasks))
		for ti, task := range tasks {
			jpg, err := scaleTaskJPEG(task.JPEG, spec.Width, spec.Height)
			if err != nil {
				return nil, fmt.Errorf("task %d (%s): %w", task.Index+1, spec.Name, err)
			}
			frames[ri][ti] = scaledTaskFrame{imageURL(jpg), len(jpg)}
		}
	}
	return frames, nil
}

// scoreTerraResolution scores existing loose (15 normalized units) alongside
// strict in-box (0 margin) accuracy on the same parsed command batch.
func scoreTerraResolution(task terraBenchTask, cmds []Event) (looseOK bool, looseReason string, strictOK bool, strictReason string) {
	looseOK, looseReason = task.Check(cmds)
	if task.Archetype == "wait_yield" {
		return looseOK, looseReason, looseOK, looseReason
	}
	trimmed := stripTrailingDone(cmds)
	if len(trimmed) > 0 && (trimmed[0].Name == "click" || trimmed[0].Name == "click_icon") {
		var a struct{ X, Y float64 }
		if json.Unmarshal(trimmed[0].Args, &a) == nil && !task.TargetBox.contains(a.X, a.Y, 0) &&
			(looseOK || looseReason == "wrong_text" || looseReason == "wrong_submit") {
			return looseOK, looseReason, false, "coord_miss"
		}
	}
	return looseOK, looseReason, looseOK, looseReason
}

func classifyResolutionError(err error) (kind string, fatalGlobal bool) {
	if kind, fatalGlobal = classifyBenchError(err); fatalGlobal || err == nil {
		return kind, fatalGlobal
	}
	if errors.Is(err, errProviderRejected) {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "quota") || strings.Contains(low, "credit") || strings.Contains(low, "billing") {
			return "quota_error", true
		}
		return "auth_error", true
	}
	return kind, false
}

type terraResolutionSummary struct {
	Spec          terraResolutionSpec
	Loose, Strict terraArmSummary
	JPEGBytesSum  int64
	ByTarget      map[int]terraSampleResult
}

func resolutionArmSummaries(summaries []terraResolutionSummary) []terraArmSummary {
	out := make([]terraArmSummary, len(summaries))
	for i, s := range summaries {
		out[i] = s.Loose
	}
	return out
}

type terraResolutionRunOptions struct {
	Endpoint, Key, Model, Effort string
	FastMode                     bool
	Start, TotalN                int
	Resolutions                  []terraResolutionSpec
	Tasks                        []terraBenchTask
	Log                          func(string, ...any)
}

func runTerraResolutionPaired(ctx context.Context, opts terraResolutionRunOptions) ([]terraResolutionSummary, bool, string, error) {
	specs := opts.Resolutions
	if len(specs) == 0 {
		specs = allTerraResolutions
	}
	frames, err := prepareResolutionFrames(opts.Tasks, specs)
	if err != nil {
		return nil, false, "", err
	}
	shared, effort, totalN := terraBenchSharedPrompt(), firstNonEmpty(opts.Effort, fastEffortNone), opts.TotalN
	if totalN == 0 {
		totalN = len(opts.Tasks)
	}

	type lane struct {
		idx, consecErr int
		spec           terraResolutionSpec
		client         responsesClient
		live           *liveResponses
		cancelWS       context.CancelFunc
		loose, strict  []terraSampleResult
		byTarget       map[int]terraSampleResult
		jpegSum        int64
		aborted        bool
		abortReason    string
	}
	lanes := make([]*lane, len(specs))
	defer func() {
		for _, ln := range lanes {
			if ln != nil && ln.cancelWS != nil {
				ln.cancelWS()
				ln.live.close()
			}
		}
	}()

	var globalAbort bool
	var globalReason string
	abortAll := func(kind, resName string, targetNum int, safeErr string) {
		globalAbort, globalReason = true, kind+": "+safeErr
		for _, ln := range lanes {
			if ln != nil && !ln.aborted {
				ln.aborted, ln.abortReason = true, globalReason
			}
		}
		if opts.Log != nil {
			opts.Log("res_global_abort reason=%s res=%s target=%02d/%02d err=%q", kind, resName, targetNum, totalN, safeErr)
		}
	}
	recordFail := func(ln *lane, task terraBenchTask, order, jpegBytes int, complete time.Duration, err error, warmup bool) bool {
		kind, fatal := classifyResolutionError(err)
		if ctx.Err() != nil {
			fatal = true
		}
		safeErr := safeBenchError(err, opts.Key)
		r := terraSampleResult{Arm: ln.spec.Name, Transport: "ws", TargetIdx: task.Index, Archetype: task.Archetype, Failed: true, Reason: kind, ErrText: safeErr, Complete: complete}
		ln.loose, ln.strict = append(ln.loose, r), append(ln.strict, r)
		if opts.Log != nil {
			if warmup {
				opts.Log("res_warmup_failed res=%s reason=%s err=%q", ln.spec.Name, kind, safeErr)
			} else {
				opts.Log("res_sample res=%-8s target=%02d/%02d order=%d task=%-14s strict_ok=false strict_reason=%-17s loose_ok=false loose_reason=%-17s first_ms=- early=false complete_ms=%-5d tier=- effort=- in=- out=- cached=- cache_write=- reasoning=- total=- jpeg_bytes=%d err=%q",
					ln.spec.Name, task.Index+1, totalN, order, task.Archetype, kind, kind, complete.Round(time.Millisecond).Milliseconds(), jpegBytes, safeErr)
			}
		}
		if fatal {
			abortAll(kind, ln.spec.Name, task.Index+1, safeErr)
			return true
		}
		if warmup {
			ln.aborted, ln.abortReason = true, kind+": "+safeErr
		} else if kind != "parse_error" {
			ln.consecErr++
			if ln.consecErr >= terraResolutionMaxConsecErr {
				ln.aborted, ln.abortReason = true, kind+": "+safeErr
			}
		}
		return false
	}

	var firstTask terraBenchTask
	if len(opts.Tasks) > 0 {
		firstTask = opts.Tasks[0]
	}
	for i, spec := range specs {
		client := newResponsesClient(opts.Endpoint, SessionConfig{APIKey: opts.Key, Model: opts.Model, OpenAIFastMode: opts.FastMode})
		ln := &lane{idx: i, spec: spec, client: client, byTarget: map[int]terraSampleResult{}}
		lanes[i] = ln
		if globalAbort {
			ln.aborted, ln.abortReason = true, globalReason
			continue
		}
		live, cancelWS, err := newWarmLiveResponses(ctx, strings.Replace(client.endpoint, "http", "ws", 1), opts.Key)
		if err != nil {
			recordFail(ln, firstTask, 0, 0, 0, err, true)
			continue
		}
		ln.live, ln.cancelWS = live, cancelWS
	}

targetLoop:
	for ti, task := range opts.Tasks {
		for k := range lanes {
			if globalAbort {
				break targetLoop
			}
			if ctx.Err() != nil {
				abortAll("canceled", "all", task.Index+1, safeBenchError(ctx.Err(), opts.Key))
				break targetLoop
			}
			ln := lanes[(task.Index+k)%len(lanes)]
			if ln.aborted {
				continue
			}
			frame, order := frames[ln.idx][ti], k+1
			if err := ensureWarmWS(ctx, ln.live); err != nil {
				if recordFail(ln, task, order, frame.JPEGBytes, 0, err, false) {
					break targetLoop
				}
				continue
			}
			req := terraBuildPlainRequest(ln.client, shared, effort, task.Instruction, frame.ImageURL)
			out, first, complete, early, err := runPlainRequest(ctx, "ws", ln.client, ln.live, req, responseLink{}, nil)
			if err != nil {
				if recordFail(ln, task, order, frame.JPEGBytes, complete, err, false) {
					break targetLoop
				}
				continue
			}
			ln.consecErr = 0
			looseOK, looseReason, strictOK, strictReason := scoreTerraResolution(task, out.calls)
			lr := terraSampleResult{
				Arm: ln.spec.Name, Transport: "ws", TargetIdx: task.Index, Archetype: task.Archetype,
				OK: looseOK, Reason: looseReason, First: first, Complete: complete, StreamedFirst: early, Timing: out.timing,
			}
			sr := lr
			sr.OK, sr.Reason = strictOK, strictReason
			ln.loose, ln.strict = append(ln.loose, lr), append(ln.strict, sr)
			ln.byTarget[task.Index] = lr
			ln.jpegSum += int64(frame.JPEGBytes)
			if opts.Log != nil {
				firstMS := "-"
				if first > 0 {
					firstMS = strconv.FormatInt(first.Round(time.Millisecond).Milliseconds(), 10)
				}
				opts.Log("res_sample res=%-8s target=%02d/%02d order=%d task=%-14s strict_ok=%-5t strict_reason=%-17s loose_ok=%-5t loose_reason=%-17s first_ms=%-5s early=%-5t complete_ms=%-5d tier=%-11s effort=%-11s in=%s out=%s cached=%s cache_write=%s reasoning=%s total=%s jpeg_bytes=%d",
					ln.spec.Name, task.Index+1, totalN, order, task.Archetype, strictOK, strictReason, looseOK, looseReason,
					firstMS, early, complete.Round(time.Millisecond).Milliseconds(),
					firstNonEmpty(out.timing.ServiceTier, "-"), firstNonEmpty(out.timing.Effort, "-"),
					fmtOptInt(out.timing.InputTokens), fmtOptInt(out.timing.OutputTokens), fmtOptInt(out.timing.CachedTokens),
					fmtOptInt(out.timing.CacheWriteTokens), fmtOptInt(out.timing.ReasoningTokens), fmtOptInt(out.timing.TotalTokens), frame.JPEGBytes)
			}
		}
	}

	out := make([]terraResolutionSummary, len(lanes))
	for i, ln := range lanes {
		arm := terraArmSpec{Name: ln.spec.Name, Effort: effort, Fast: opts.FastMode}
		out[i] = terraResolutionSummary{
			Spec: ln.spec, JPEGBytesSum: ln.jpegSum, ByTarget: ln.byTarget,
			Loose:  summarizeTerraArm(arm, "ws", len(opts.Tasks), ln.loose, ln.aborted, ln.abortReason),
			Strict: summarizeTerraArm(arm, "ws", len(opts.Tasks), ln.strict, ln.aborted, ln.abortReason),
		}
	}
	return out, globalAbort, globalReason, nil
}

func formatTerraResolutionReport(cfg terraResolutionConfig, tasks []terraBenchTask, summaries []terraResolutionSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== Terra Paired Resolution (model=%s, effort=%s, fast=%t, detail=high, targets=%d..%d, planned=%d, seed=%d, transport=ws, interleaved=true) ===\n",
		cfg.Model, cfg.Effort, cfg.FastMode, cfg.Start, cfg.N, len(tasks), cfg.Seed)
	fmt.Fprintf(&b, "%-9s %-8s %-8s %-5s %-11s %-9s %-9s %-9s %-9s %-9s %-8s %-12s %-11s %s\n",
		"res", "strict", "loose", "parse", "q/auth/net", "scrd/plan", "first_p50", "first_p95", "done_p50", "done_p95", "jpeg_kb", "tiers", "efforts", "usage_mean(in/out/cached/cw/reas/tot)")
	for _, s := range summaries {
		l, st, jpegKB := s.Loose, s.Strict, "-"
		if l.Completed > 0 {
			jpegKB = fmt.Sprintf("%.1f", float64(s.JPEGBytesSum)/float64(l.Completed)/1024)
		}
		fmt.Fprintf(&b, "%-9s %2d/%-5d %2d/%-5d %-5d %d/%d/%-7d %2d/%-6d %-9s %-9s %-9s %-9s %-8s %-12s %-11s %s/%s/%s/%s/%s/%s\n",
			s.Spec.Name, st.Accurate, st.Scored, l.Accurate, l.Scored, l.ParseFailures,
			l.QuotaFailures, l.AuthFailures, l.NetFailures, l.Scored, l.Planned,
			fmtDur(l.First.P50, l.First.Count > 0), fmtDur(l.First.P95, l.First.Count > 0),
			fmtDur(l.Complete.P50, l.Complete.Count > 0), fmtDur(l.Complete.P95, l.Complete.Count > 0),
			jpegKB, fmtCounts(l.Tiers), fmtCounts(l.Efforts),
			l.In.meanStr(), l.Out.meanStr(), l.Cached.meanStr(), l.CacheWrite.meanStr(), l.Reas.meanStr(), l.Total.meanStr())
	}
	for _, s := range summaries {
		l, st := s.Loose, s.Strict
		var archS []string
		for k := range l.ArchTotal {
			archS = append(archS, k)
		}
		slices.Sort(archS)
		archL := slices.Clone(archS)
		for i, k := range archS {
			archS[i], archL[i] = fmt.Sprintf("%s=%d/%d", k, st.ArchOK[k], st.ArchTotal[k]), fmt.Sprintf("%s=%d/%d", k, l.ArchOK[k], l.ArchTotal[k])
		}
		fmt.Fprintf(&b, "detail res=%s early=%d aborted=%t strict_wrong=%s loose_wrong=%s tasks_strict=[%s] tasks_loose=[%s]\n",
			s.Spec.Name, l.StreamedEarly, l.Aborted, fmtCounts(st.Reasons), fmtCounts(l.Reasons), strings.Join(archS, " "), strings.Join(archL, " "))
	}
	if len(summaries) > 1 {
		match := func(a, c terraArmSummary) (n, both, onlyA, onlyC, miss int) {
			for _, tk := range tasks {
				if idx := tk.Index; a.ByTargetRan[idx] && c.ByTargetRan[idx] {
					n++
					switch {
					case a.ByTargetOK[idx] && c.ByTargetOK[idx]:
						both++
					case a.ByTargetOK[idx]:
						onlyA++
					case c.ByTargetOK[idx]:
						onlyC++
					default:
						miss++
					}
				}
			}
			return
		}
		fmtSigned := func(d time.Duration, ok bool) string {
			if !ok {
				return "-"
			}
			if r := d.Round(time.Millisecond); r > 0 {
				return "+" + r.String()
			}
			return d.Round(time.Millisecond).String()
		}
		base := summaries[0]
		for _, cand := range summaries[1:] {
			n, sB, sOB, sOC, sM := match(base.Strict, cand.Strict)
			_, lB, lOB, lOC, lM := match(base.Loose, cand.Loose)
			var fDeltas, cDeltas []time.Duration
			var inSum int64
			var inN int
			for _, tk := range tasks {
				br, okB := base.ByTarget[tk.Index]
				cr, okC := cand.ByTarget[tk.Index]
				if !okB || !okC {
					continue
				}
				cDeltas = append(cDeltas, cr.Complete-br.Complete)
				if br.First > 0 && cr.First > 0 {
					fDeltas = append(fDeltas, cr.First-br.First)
				}
				if br.Timing.InputTokens != nil && cr.Timing.InputTokens != nil {
					inSum += int64(*cr.Timing.InputTokens - *br.Timing.InputTokens)
					inN++
				}
			}
			fD, cD, inStr := summarizeDurations(fDeltas), summarizeDurations(cDeltas), "-"
			if inN > 0 {
				inStr = fmt.Sprintf("%+.1f", float64(inSum)/float64(inN))
			}
			fmt.Fprintf(&b, "paired %s vs %s (n=%d): strict[both=%d only_%s=%d only_%s=%d miss=%d] loose[both=%d only_%s=%d only_%s=%d miss=%d] delta_p50(first=%s done=%s) delta_in_mean=%s\n",
				cand.Spec.Name, base.Spec.Name, n, sB, base.Spec.Name, sOB, cand.Spec.Name, sOC, sM,
				lB, base.Spec.Name, lOB, cand.Spec.Name, lOC, lM, fmtSigned(fD.P50, fD.Count > 0), fmtSigned(cD.P50, cD.Count > 0), inStr)
		}
	}
	return b.String()
}

// ============================================================================
// OPT-IN BILLABLE LIVE TEST (skipped unless OMADIVE_TERRA_RESOLUTION=1)
// ============================================================================

func TestTerraResolution(t *testing.T) {
	requireTerraResolutionOptIn(t)
	key, defaultModel, err := resolveTerraBenchAuth()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := parseTerraResolutionConfig(os.Getenv, defaultModel)
	if err != nil {
		t.Fatal(err)
	}
	tasks := generateTerraBenchTasks(cfg.Seed, cfg.N)[cfg.Start-1 : cfg.N]
	summaries, globalAbort, globalReason, err := runTerraResolutionPaired(t.Context(), terraResolutionRunOptions{
		Key: key, Model: cfg.Model, Effort: cfg.Effort, FastMode: cfg.FastMode,
		Start: cfg.Start, TotalN: cfg.N, Resolutions: allTerraResolutions, Tasks: tasks, Log: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + formatTerraResolutionReport(cfg, tasks, summaries))
	if err := matrixIncompleteErr(resolutionArmSummaries(summaries), globalAbort, globalReason); err != nil {
		t.Fatal(err)
	}
}

// ============================================================================
// OFFLINE TESTS (always run, zero network or API keys)
// ============================================================================

func decodeDataURLJPEG(t *testing.T, url string) []byte {
	t.Helper()
	b64, ok := strings.CutPrefix(url, "data:image/jpeg;base64,")
	if !ok {
		t.Fatal("expected jpeg data URL")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode base64 jpeg: %v", err)
	}
	return raw
}

func TestTerraResOfflineConfigScalingScoring(t *testing.T) {
	if cfg, err := parseTerraResolutionConfig(func(string) string { return "" }, ""); err != nil ||
		cfg.Start != 1 || cfg.N != 10 || cfg.Model != terraModel || cfg.Effort != "none" || cfg.FastMode || cfg.Seed != terraBenchDefaultSeed {
		t.Fatalf("bad defaults: %+v %v", cfg, err)
	}
	if fc, err := parseTerraResolutionConfig(func(k string) string {
		return map[string]string{
			"OMADIVE_TERRA_RESOLUTION_N": "20", "OMADIVE_TERRA_RESOLUTION_START": "5",
			"OMADIVE_TERRA_RESOLUTION_EFFORT": "low", "OMADIVE_TERRA_RESOLUTION_SEED": "42",
			"OMADIVE_TERRA_RESOLUTION_MODEL": "gpt-test", "OMADIVE_TERRA_BENCH_FAST": "1",
		}[k]
	}, terraModel); err != nil || fc.Start != 5 || fc.N != 20 || fc.Effort != "low" || fc.Seed != 42 || fc.Model != "gpt-test" || !fc.FastMode {
		t.Fatalf("bad custom cfg: %+v %v", fc, err)
	}
	for _, bad := range []map[string]string{
		{"OMADIVE_TERRA_RESOLUTION_N": "0"}, {"OMADIVE_TERRA_RESOLUTION_N": "51"},
		{"OMADIVE_TERRA_RESOLUTION_START": "6", "OMADIVE_TERRA_RESOLUTION_N": "5"},
		{"OMADIVE_TERRA_RESOLUTION_EFFORT": "high"}, {"OMADIVE_TERRA_BENCH_FAST": "maybe"},
	} {
		if _, err := parseTerraResolutionConfig(func(k string) string { return bad[k] }, terraModel); err == nil {
			t.Fatalf("expected error for %v", bad)
		}
	}

	// Box averaging (not nearest-neighbor) at exact 3/5 scale on alternating vertical stripes.
	stripe := image.NewRGBA(image.Rect(0, 0, 160, 100))
	for y := range 100 {
		for x := range 160 {
			v := uint8((x % 2) * 255)
			stripe.SetRGBA(x, y, color.RGBA{v, v, v, 255})
		}
	}
	var stripeBuf bytes.Buffer
	_ = jpeg.Encode(&stripeBuf, stripe, &jpeg.Options{Quality: 100})
	down, err := scaleTaskJPEG(stripeBuf.Bytes(), 96, 60)
	if err != nil {
		t.Fatal(err)
	}
	dec, _ := jpeg.Decode(bytes.NewReader(down))
	var mid int
	for x := 10; x < 86; x++ {
		if r, _, _, _ := dec.At(x, 30).RGBA(); r>>8 >= 90 && r>>8 <= 165 {
			mid++
		}
	}
	if mid < 30 {
		t.Fatalf("expected box-averaged midtones on stripe downscale, got %d/76", mid)
	}

	// Exact dimensions, 1280x800 identity, determinism, and normalized interior/exterior alignment.
	tasks := generateTerraBenchTasks(terraBenchDefaultSeed, 5)
	frames, err := prepareResolutionFrames(tasks[:2], allTerraResolutions)
	if err != nil {
		t.Fatal(err)
	}
	meanRGB := func(img image.Image, x0, y0, x1, y1 int) [3]int {
		var s [3]int
		n := 0
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				r, g, b, _ := img.At(x, y).RGBA()
				s[0], s[1], s[2], n = s[0]+int(r>>8), s[1]+int(g>>8), s[2]+int(b>>8), n+1
			}
		}
		return [3]int{s[0] / n, s[1] / n, s[2] / n}
	}
	box := tasks[0].TargetBox
	var baseIn, baseOut [3]int
	for ri, spec := range allTerraResolutions {
		if again, err := scaleTaskJPEG(tasks[0].JPEG, spec.Width, spec.Height); err != nil || imageURL(again) != frames[ri][0].ImageURL {
			t.Fatalf("non-deterministic %s scale: %v", spec.Name, err)
		}
		for ti, tk := range tasks[:2] {
			raw := decodeDataURLJPEG(t, frames[ri][ti].ImageURL)
			if ri == 0 && !bytes.Equal(raw, tk.JPEG) {
				t.Fatalf("1280x800 drifted from baseline JPEG on task %d", ti)
			}
			if jc, err := jpeg.DecodeConfig(bytes.NewReader(raw)); err != nil || jc.Width != spec.Width || jc.Height != spec.Height {
				t.Fatalf("%s task %d bad dims %+v %v", spec.Name, ti, jc, err)
			}
		}
		img, _ := jpeg.Decode(bytes.NewReader(decodeDataURLJPEG(t, frames[ri][0].ImageURL)))
		px := func(nx float64) int { return int(nx * float64(spec.Width) / 1000) }
		py := func(ny float64) int { return int(ny * float64(spec.Height) / 1000) }
		inRGB := meanRGB(img, px(box.X1+30), py(box.Y1+22), px(box.X2-30), py(box.Y1+42))
		outRGB := meanRGB(img, px(box.X1+30), py(box.Y1-30), px(box.X2-30), py(box.Y1-15))
		if ri == 0 {
			baseIn, baseOut = inRGB, outRGB
		} else {
			for c := range 3 {
				if d := inRGB[c] - baseIn[c]; d < -8 || d > 8 {
					t.Fatalf("%s interior mismatch: got %v want ~%v", spec.Name, inRGB, baseIn)
				}
				if d := outRGB[c] - baseOut[c]; d < -8 || d > 8 {
					t.Fatalf("%s exterior mismatch: got %v want ~%v", spec.Name, outRGB, baseOut)
				}
			}
		}
	}

	// Strict (0-margin) vs loose (15-margin) scoring across all 5 archetypes + error classification.
	mustParse := func(lines ...string) []Event {
		out := make([]Event, len(lines))
		for i, l := range lines {
			var err error
			if out[i], err = parseTerraFastLine(l); err != nil {
				t.Fatalf("parse %q: %v", l, err)
			}
		}
		return out
	}
	for _, tk := range tasks {
		if lOK, lR, sOK, sR := scoreTerraResolution(tk, mustParse(syntheticPlainLines(tk)...)); !lOK || !sOK || lR != "ok" || sR != "ok" {
			t.Fatalf("%s golden failed: loose=(%t,%s) strict=(%t,%s)", tk.Archetype, lOK, lR, sOK, sR)
		}
		if tk.Archetype == "wait_yield" {
			if lOK, lR, sOK, sR := scoreTerraResolution(tk, mustParse("click 500 500")); lOK || sOK || lR != "unexpected_action" || sR != "unexpected_action" {
				t.Fatalf("wait_yield bad: loose=(%t,%s) strict=(%t,%s)", lOK, lR, sOK, sR)
			}
			continue
		}
		bx, by := tk.TargetBox.X1, tk.TargetBox.Y1
		mk := func(x, y float64) []Event {
			if tk.Archetype == "click_and_type" {
				return mustParse(fmt.Sprintf("click %.6f %.6f", x, y), fmt.Sprintf(`type %s\n`, tk.TargetText), "done")
			}
			return mustParse(fmt.Sprintf("click %.6f %.6f", x, y), "done")
		}
		if lOK, _, sOK, _ := scoreTerraResolution(tk, mk(bx, by)); !lOK || !sOK {
			t.Fatalf("%s edge failed: loose=%t strict=%t", tk.Archetype, lOK, sOK)
		}
		if lOK, lR, sOK, sR := scoreTerraResolution(tk, mk(bx-5, by)); !lOK || lR != "ok" || sOK || sR != "coord_miss" {
			t.Fatalf("%s 5-unit miss: loose=(%t,%s) strict=(%t,%s)", tk.Archetype, lOK, lR, sOK, sR)
		}
		if lOK, lR, sOK, sR := scoreTerraResolution(tk, mk(bx-20, by)); lOK || lR != "coord_miss" || sOK || sR != "coord_miss" {
			t.Fatalf("%s 20-unit miss: loose=(%t,%s) strict=(%t,%s)", tk.Archetype, lOK, lR, sOK, sR)
		}
	}
	ct := tasks[3]
	if lOK, lR, sOK, sR := scoreTerraResolution(ct, mustParse(fmt.Sprintf("click %.6f %.6f", ct.TargetBox.X1-5, ct.TargetBox.Y1), `type wrong-99\n`, "done")); lOK || lR != "wrong_text" || sOK || sR != "coord_miss" {
		t.Fatalf("click_and_type mixed miss: loose=(%t,%s) strict=(%t,%s)", lOK, lR, sOK, sR)
	}
	if kind, fatal := classifyResolutionError(fmt.Errorf("%w: model_not_found", errProviderRejected)); !fatal || kind != "auth_error" {
		t.Fatalf("expected fatal auth_error, got %s fatal=%t", kind, fatal)
	}
	if kind, fatal := classifyResolutionError(fmt.Errorf("%w: billing_limit", errProviderRejected)); !fatal || kind != "quota_error" {
		t.Fatalf("expected fatal quota_error, got %s fatal=%t", kind, fatal)
	}
}

func TestTerraResOfflinePaired(t *testing.T) {
	tasks := generateTerraBenchTasks(terraBenchDefaultSeed, 5)
	byInstr := make(map[string]terraBenchTask, len(tasks))
	for _, tk := range tasks {
		byInstr[tk.Instruction] = tk
	}
	const key = "sk-res-offline-secret"
	var mu sync.Mutex
	var reqOrder []string
	var wsConns, seq atomic.Int64
	connToRes, resConns := map[int64]string{}, map[string]map[int64]bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		c.SetReadLimit(8 << 20)
		defer c.CloseNow()
		cid := wsConns.Add(1)
		for {
			_, raw, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var env struct {
				ServiceTier string            `json:"service_tier"`
				Reasoning   map[string]string `json:"reasoning"`
				Tools       []json.RawMessage `json:"tools"`
				Store       bool              `json:"store"`
				Input       []struct {
					Role    string `json:"role"`
					Content []struct {
						Type, Text, Detail string
						ImageURL           string            `json:"image_url"`
						Breakpoint         map[string]string `json:"prompt_cache_breakpoint"`
					} `json:"content"`
				} `json:"input"`
			}
			if err := json.Unmarshal(raw, &env); err != nil || env.Store || len(env.Tools) != 0 ||
				env.Input[0].Role != "developer" || env.Input[0].Content[0].Breakpoint["mode"] != "explicit" ||
				env.Input[1].Content[1].Type != "input_image" || env.Input[1].Content[1].Detail != "high" {
				t.Errorf("request invariants violated: %v", err)
				return
			}
			jc, err := jpeg.DecodeConfig(bytes.NewReader(decodeDataURLJPEG(t, env.Input[1].Content[1].ImageURL)))
			if err != nil {
				t.Errorf("bad jpeg: %v", err)
				return
			}
			resName, tk := fmt.Sprintf("%dx%d", jc.Width, jc.Height), byInstr[env.Input[1].Content[0].Text]
			mu.Lock()
			if prev, ok := connToRes[cid]; ok && prev != resName {
				t.Errorf("WS lane %d reused across %s and %s", cid, prev, resName)
			}
			connToRes[cid] = resName
			if resConns[resName] == nil {
				resConns[resName] = map[int64]bool{}
			}
			resConns[resName][cid] = true
			reqOrder = append(reqOrder, fmt.Sprintf("%d:%s", tk.Index, resName))
			mu.Unlock()

			id, lines := fmt.Sprintf("res_%d", seq.Add(1)), syntheticPlainLines(tk)
			switch {
			case resName == "768x480" && tk.Index == 0:
				lines = []string{fmt.Sprintf("click %.6f %.6f", tk.TargetBox.X1-5, tk.TargetBox.Y1), "done"}
			case resName == "960x600" && tk.Index == 1:
				lines = []string{fmt.Sprintf("click %.6f %.6f", tk.TargetBox.X1-20, tk.TargetBox.Y1), "done"}
			case resName == "768x480" && tk.Index == 2:
				lines = []string{"bogus_verb 10 20"}
			}
			full := strings.Join(lines, "\n") + "\n"
			send := func(ev string) { _ = c.Write(r.Context(), websocket.MessageText, []byte(ev)) }
			send(fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id))
			send(fmt.Sprintf(`{"type":"response.output_text.delta","delta":%s}`, quote(lines[0]+"\n")))
			time.Sleep(15 * time.Millisecond)
			if len(lines) > 1 {
				send(fmt.Sprintf(`{"type":"response.output_text.delta","delta":%s}`, quote(strings.Join(lines[1:], "\n")+"\n")))
			}
			inTok := map[string]int{"1280x800": 2300, "960x600": 1800, "768x480": 1500}[resName]
			tier := firstNonEmpty(env.ServiceTier, "default")
			completed := fmt.Sprintf(`{"id":%q,"status":"completed","service_tier":%q,"reasoning":{"effort":%q},"usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":1081,"cache_write_tokens":%d},"output_tokens":12,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":%d},"output":[{"type":"message","content":[{"type":"output_text","text":%s}]}]}`,
				id, tier, env.Reasoning["effort"], inTok, inTok-1081, inTok+12, quote(full))
			send(`{"type":"response.completed","response":` + completed + `}`)
		}
	}))
	t.Cleanup(srv.Close)

	var logs []string
	cfg := terraResolutionConfig{Start: 1, N: len(tasks), Model: terraModel, Effort: "none", Seed: terraBenchDefaultSeed, FastMode: true}
	summaries, aborted, reason, err := runTerraResolutionPaired(t.Context(), terraResolutionRunOptions{
		Endpoint: srv.URL, Key: key, Model: cfg.Model, Effort: cfg.Effort, FastMode: cfg.FastMode,
		Start: cfg.Start, TotalN: cfg.N, Resolutions: allTerraResolutions, Tasks: tasks,
		Log: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
	})
	if err != nil || aborted || matrixIncompleteErr(resolutionArmSummaries(summaries), aborted, reason) != nil {
		t.Fatalf("paired run failed: err=%v aborted=%t reason=%s", err, aborted, reason)
	}
	wantOrder := []string{
		"0:1280x800", "0:960x600", "0:768x480", "1:960x600", "1:768x480", "1:1280x800",
		"2:768x480", "2:1280x800", "2:960x600", "3:1280x800", "3:960x600", "3:768x480",
		"4:960x600", "4:768x480", "4:1280x800",
	}
	mu.Lock()
	gotOrder, c1280, c960, c768 := slices.Clone(reqOrder), len(resConns["1280x800"]), len(resConns["960x600"]), len(resConns["768x480"])
	mu.Unlock()
	if !slices.Equal(gotOrder, wantOrder) || c1280 != 1 || c960 != 1 || c768 < 1 || c768 > 2 {
		t.Fatalf("bad order/lanes: order=%v lanes=%d/%d/%d", gotOrder, c1280, c960, c768)
	}
	if s := summaries[0]; s.Strict.Accurate != 5 || s.Loose.Accurate != 5 || s.Loose.Tiers["fast"] != 5 || s.Loose.In.Sum != 5*2300 || s.Loose.StreamedEarly != 4 || s.Loose.First.P50 >= s.Loose.Complete.P50 {
		t.Fatalf("bad 1280x800: %+v", s)
	}
	if s := summaries[1]; s.Strict.Accurate != 4 || s.Loose.Accurate != 4 || s.Strict.Wrong != 1 || s.Loose.Wrong != 1 || s.Loose.In.Sum != 5*1800 {
		t.Fatalf("bad 960x600: %+v", s)
	}
	if s := summaries[2]; s.Strict.Accurate != 3 || s.Loose.Accurate != 4 || s.Strict.Wrong != 1 || s.Loose.Wrong != 0 || s.Loose.ParseFailures != 1 || s.Loose.Scored != 5 || s.Loose.In.Sum != 4*1500 {
		t.Fatalf("bad 768x480: %+v", s)
	}

	report := formatTerraResolutionReport(cfg, tasks, summaries)
	allOut := strings.Join(logs, "\n") + "\n" + report
	for _, forbidden := range []string{key, "data:image/jpeg", tasks[0].Instruction, tasks[0].TargetLabel, tasks[3].TargetText} {
		if strings.Contains(allOut, forbidden) {
			t.Fatalf("output leaked %q", forbidden)
		}
	}
	sampleLines := 0
	for _, l := range logs {
		if !strings.HasPrefix(l, "res_sample ") {
			continue
		}
		sampleLines++
		for _, field := range []string{"res=", "target=", "order=", "task=", "strict_ok=", "strict_reason=", "loose_ok=", "loose_reason=", "first_ms=", "complete_ms=", "in=", "out=", "cached=", "total=", "jpeg_bytes="} {
			if !strings.Contains(l, field) {
				t.Fatalf("per-sample line missing %q: %s", field, l)
			}
		}
	}
	if sampleLines != 15 || !strings.Contains(report, "paired 960x600 vs 1280x800") || !strings.Contains(report, "delta_in_mean=-500.0") {
		t.Fatalf("bad sample lines (%d) or report:\n%s", sampleLines, report)
	}

	t.Run("resume_range_3_to_5", func(t *testing.T) {
		mu.Lock()
		reqOrder, connToRes, resConns = nil, map[int64]string{}, map[string]map[int64]bool{}
		mu.Unlock()
		subSums, subAb, subReason, err := runTerraResolutionPaired(t.Context(), terraResolutionRunOptions{
			Endpoint: srv.URL, Key: key, Model: terraModel, Effort: "none",
			Start: 3, TotalN: len(tasks), Resolutions: allTerraResolutions, Tasks: tasks[2:5],
		})
		if err != nil || subAb || matrixIncompleteErr(resolutionArmSummaries(subSums), subAb, subReason) != nil {
			t.Fatalf("resumed failed: err=%v ab=%t reason=%s", err, subAb, subReason)
		}
		mu.Lock()
		gotSub := slices.Clone(reqOrder)
		mu.Unlock()
		wantSub := []string{"2:768x480", "2:1280x800", "2:960x600", "3:1280x800", "3:960x600", "3:768x480", "4:960x600", "4:768x480", "4:1280x800"}
		if !slices.Equal(gotSub, wantSub) || subSums[0].Loose.Tiers["default"] != 3 {
			t.Fatalf("resumed mismatch: order=%v tiers=%v", gotSub, subSums[0].Loose.Tiers)
		}
	})

	for _, tc := range []struct {
		code  string
		fatal bool
	}{
		{"rate_limit_exceeded", false}, {"credit_balance_exhausted", true},
		{"insufficient_quota", true}, {"invalid_api_key", true},
	} {
		t.Run("err_"+tc.code, func(t *testing.T) {
			var hits atomic.Int64
			errSrv := startMockPlainServer(t, key, func(_ context.Context, raw []byte, send func(string)) {
				n := hits.Add(1)
				if n == 2 {
					send(`{"type":"error","code":` + quote(tc.code) + `,"message":"SECRET_BODY ` + key + `"}`)
					return
				}
				var env struct {
					Input []struct{ Content []struct{ Text string } }
				}
				_ = json.Unmarshal(raw, &env)
				full := strings.Join(syntheticPlainLines(byInstr[env.Input[1].Content[0].Text]), "\n") + "\n"
				id := fmt.Sprintf("e_%d", n)
				send(fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id))
				send(fmt.Sprintf(`{"type":"response.output_text.delta","delta":%s}`, quote(full)))
				send(`{"type":"response.completed","response":` + syntheticPlainCompleted(id, "default", "none", full, true, 1000, 0, 0) + `}`)
			})
			var errLogs []string
			sums, ab, abReason, err := runTerraResolutionPaired(t.Context(), terraResolutionRunOptions{
				Endpoint: errSrv.URL, Key: key, Model: terraModel, Effort: "none",
				Start: 1, TotalN: 2, Resolutions: allTerraResolutions, Tasks: tasks[:2],
				Log: func(f string, a ...any) { errLogs = append(errLogs, fmt.Sprintf(f, a...)) },
			})
			if err != nil || ab != tc.fatal || matrixIncompleteErr(resolutionArmSummaries(sums), ab, abReason) == nil {
				t.Fatalf("%s: err=%v ab=%t (want %t) reason=%q", tc.code, err, ab, tc.fatal, abReason)
			}
			if tc.fatal && (!strings.Contains(abReason, tc.code) || hits.Load() != 2) {
				t.Fatalf("%s: wasted calls hits=%d reason=%q", tc.code, hits.Load(), abReason)
			}
			if !tc.fatal && (sums[1].Loose.NetFailures != 1 || sums[1].Strict.Wrong != 0 || sums[1].Loose.Wrong != 0 || sums[1].Loose.Scored != 1) {
				t.Fatalf("transient error polluted counts: %+v", sums[1])
			}
			if out := strings.Join(errLogs, "\n"); strings.Contains(out, key) || strings.Contains(out, "SECRET_BODY") {
				t.Fatalf("leaked secret/body:\n%s", out)
			}
		})
	}

	t.Run("warmup_401_global_abort", func(t *testing.T) {
		var dials atomic.Int64
		authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dials.Add(1)
			http.Error(w, "invalid api key", http.StatusUnauthorized)
		}))
		t.Cleanup(authSrv.Close)
		sums, ab, abReason, err := runTerraResolutionPaired(t.Context(), terraResolutionRunOptions{
			Endpoint: authSrv.URL, Key: key, Model: terraModel, Effort: "none",
			Start: 1, TotalN: 1, Resolutions: allTerraResolutions, Tasks: tasks[:1],
		})
		if err != nil || !ab || !strings.Contains(abReason, "auth_error") || dials.Load() != 1 ||
			matrixIncompleteErr(resolutionArmSummaries(sums), ab, abReason) == nil {
			t.Fatalf("bad warmup 401 abort: err=%v ab=%t reason=%q dials=%d", err, ab, abReason, dials.Load())
		}
	})
}
