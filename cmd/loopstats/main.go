// Command loopstats summarizes Omadive OpenAI streaming decision and tool timing
// logs offline. It reads from stdin or an optional file path and never emits
// free text or secrets.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("loopstats", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: loopstats [file]")
		fmt.Fprintln(stderr, "Reads Omadive daemon logs from file or stdin (or '-') and prints an offline summary.")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		fs.Usage()
		return errors.New("expected at most one log file argument")
	}

	r := stdin
	if fs.NArg() == 1 && fs.Arg(0) != "-" {
		f, err := os.Open(fs.Arg(0))
		if err != nil {
			return err
		}
		defer f.Close()
		r = f
	}

	s, err := summarize(r)
	if err != nil {
		return err
	}
	return s.writeReport(stdout)
}

type summary struct {
	totalLines int
	decisions  decisionStats
	tools      toolStats
}

type decisionStats struct {
	total int

	completed int
	canceled  int
	failed    int
	otherOut  int

	// Usage reported apart from any decision: cancelled looks that the
	// provider finished anyway, and warmed prefixes. Only their tokens count.
	drained int
	prefill int

	yieldedLooks int
	finalDone    int

	tiers       map[string]int
	missingTier int

	efforts       map[string]int
	missingEffort int

	calls map[string]int

	elapsedAll       []time.Duration
	elapsedCompleted []time.Duration
	firstPositive    []time.Duration

	inTokens         intMetric
	outTokens        intMetric
	cachedTokens     intMetric
	cacheWriteTokens intMetric
	reasoningTokens  intMetric
	totalTokens      intMetric

	pairedCacheCount int
	pairedCacheIn    int64
	pairedCacheHit   int64
}

type intMetric struct {
	values []int64
	sum    int64
}

func (m *intMetric) add(v int64) {
	m.values = append(m.values, v)
	m.sum += v
}

type toolStats struct {
	total     int
	succeeded int
	failed    int
	duplicate int
	early     int

	standaloneWaits int
	clickWithWait   int
	otherWithWait   int

	totalClicks     int
	actualClicks    int
	failedClicks    int
	duplicateClicks int

	captureToSend []time.Duration
	frameToCall   []time.Duration
	exec          []time.Duration
	afterSpeech   []time.Duration
	waited        []time.Duration

	ops      map[string]int
	methods  map[string]int
	failures map[string]int
}

func newSummary() *summary {
	return &summary{
		decisions: decisionStats{
			tiers:   make(map[string]int),
			efforts: make(map[string]int),
			calls:   make(map[string]int),
		},
		tools: toolStats{
			ops:      make(map[string]int),
			methods:  make(map[string]int),
			failures: make(map[string]int),
		},
	}
}

func summarize(r io.Reader) (*summary, error) {
	s := newSummary()
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if len(line) > 0 {
			s.totalLines++
			s.consumeLine(line)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return s, nil
}

func (s *summary) consumeLine(line string) {
	kind, fields, ok := extractStreamPayload(line)
	if !ok {
		return
	}
	switch kind {
	case "decision":
		s.consumeDecision(fields)
	case "tool":
		s.consumeTool(fields)
	}
}

// extractStreamPayload strips optional journald/syslog metadata and Go log
// prefixes, returning the line kind ("decision" or "tool") and its key=value
// tail. It never searches inside quoted free text.
func extractStreamPayload(line string) (kind, fields string, ok bool) {
	s := strings.TrimRight(line, "\r\n")
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", "", false
	}
	if rest, found := strings.CutPrefix(s, "MESSAGE="); found {
		s = strings.TrimLeft(rest, " \t")
	}
	if kind, fields, ok = matchStreamOpenAI(s); ok {
		return kind, fields, true
	}

	if stripped, hadGoPrefix := stripGoLogPrefix(s); hadGoPrefix {
		return matchStreamOpenAI(stripped)
	}

	if after, hadJournal := stripJournalHeader(s); hadJournal {
		if stripped, hadGoPrefix := stripGoLogPrefix(after); hadGoPrefix {
			after = stripped
		}
		return matchStreamOpenAI(after)
	}
	return "", "", false
}

func matchStreamOpenAI(s string) (kind, fields string, ok bool) {
	if rest, found := strings.CutPrefix(s, "stream openai decision "); found {
		return "decision", rest, true
	}
	if s == "stream openai decision" {
		return "decision", "", true
	}
	if strings.HasPrefix(s, "stream openai tool=") {
		return "tool", s[len("stream openai "):], true
	}
	return "", "", false
}

// stripJournalHeader strips one syslog/journalctl metadata header ending at
// the first ": " before any quote or '='.
func stripJournalHeader(s string) (string, bool) {
	idx := strings.Index(s, ": ")
	if idx <= 0 {
		return s, false
	}
	prefix := s[:idx]
	if strings.ContainsAny(prefix, "\"=") {
		return s, false
	}
	if prefix[len(prefix)-1] == ' ' || prefix[len(prefix)-1] == '\t' {
		return s, false
	}
	return strings.TrimLeft(s[idx+2:], " \t"), true
}

// stripGoLogPrefix strips Go standard log date/time and optional file.go:line:
// prefixes (e.g. "2026/05/01 12:34:56 ", "12:34:56.123456 direct.go:42: ").
func stripGoLogPrefix(s string) (string, bool) {
	cur := s
	matched := false
	if next, ok := stripGoDate(cur); ok {
		cur = next
		matched = true
	}
	if next, ok := stripGoTime(cur); ok {
		cur = next
		matched = true
	}
	if !matched {
		return s, false
	}
	if next, ok := stripGoFileLine(cur); ok {
		cur = next
	}
	return cur, true
}

func stripGoDate(s string) (string, bool) {
	// YYYY/MM/DD followed by space
	if len(s) < 11 {
		return s, false
	}
	if !isDigits(s[0:4]) || s[4] != '/' || !isDigits(s[5:7]) || s[7] != '/' || !isDigits(s[8:10]) || s[10] != ' ' {
		return s, false
	}
	return strings.TrimLeft(s[11:], " "), true
}

func stripGoTime(s string) (string, bool) {
	// HH:MM:SS or HH:MM:SS.ffffff followed by space
	if len(s) < 9 {
		return s, false
	}
	if !isDigits(s[0:2]) || s[2] != ':' || !isDigits(s[3:5]) || s[5] != ':' || !isDigits(s[6:8]) {
		return s, false
	}
	i := 8
	if i < len(s) && s[i] == '.' {
		i++
		start := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == start {
			return s, false
		}
	}
	if i >= len(s) || s[i] != ' ' {
		return s, false
	}
	return strings.TrimLeft(s[i+1:], " "), true
}

func stripGoFileLine(s string) (string, bool) {
	idx := strings.Index(s, ": ")
	if idx <= 0 {
		return s, false
	}
	tok := s[:idx]
	if strings.ContainsAny(tok, " \t\"=") {
		return s, false
	}
	colon := strings.LastIndexByte(tok, ':')
	if colon <= 0 || colon == len(tok)-1 {
		return s, false
	}
	file, lineNum := tok[:colon], tok[colon+1:]
	if !strings.HasSuffix(file, ".go") || !isDigits(lineNum) {
		return s, false
	}
	return strings.TrimLeft(s[idx+2:], " "), true
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// parseFields iterates top-level key=value pairs in s, respecting Go double-quoted
// values with escapes so fields embedded inside quoted words/reason/args are ignored.
func parseFields(s string, visit func(key, val string)) {
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		keyStart := i
		for i < len(s) && s[i] != '=' && s[i] != ' ' && s[i] != '\t' && s[i] != '"' {
			i++
		}
		if i >= len(s) || s[i] != '=' {
			if i < len(s) && s[i] == '"' {
				_, i, _ = readQuoted(s, i)
			}
			for i < len(s) && s[i] != ' ' && s[i] != '\t' {
				i++
			}
			continue
		}
		key := s[keyStart:i]
		i++ // skip '='
		if i >= len(s) || s[i] == ' ' || s[i] == '\t' {
			visit(key, "")
			continue
		}
		if s[i] == '"' {
			val, next, ok := readQuoted(s, i)
			i = next
			// Malformed trailing garbage attached to a closing quote is skipped.
			if i < len(s) && s[i] != ' ' && s[i] != '\t' {
				for i < len(s) && s[i] != ' ' && s[i] != '\t' {
					i++
				}
				continue
			}
			if ok {
				visit(key, val)
			}
			continue
		}
		valStart := i
		for i < len(s) && s[i] != ' ' && s[i] != '\t' {
			i++
		}
		visit(key, s[valStart:i])
	}
}

func readQuoted(s string, start int) (val string, next int, ok bool) {
	j := start + 1
	for j < len(s) {
		switch s[j] {
		case '\\':
			j += 2
		case '"':
			raw := s[start : j+1]
			if unq, err := strconv.Unquote(raw); err == nil {
				return unq, j + 1, true
			}
			return s[start+1 : j], j + 1, true
		default:
			j++
		}
	}
	// Unterminated quote consumes the rest of the line so nothing inside it can spoof fields.
	return "", len(s), false
}

func (s *summary) consumeDecision(fields string) {
	d := &s.decisions

	var (
		hasRevision bool
		revision    uint64

		hasOutcome bool
		outcome    string

		yieldReason bool

		hasTier bool
		tier    string

		hasEffort bool
		effort    string

		hasElapsed bool
		elapsed    time.Duration

		hasFirst bool
		first    time.Duration

		hasCalls bool
		rawCalls string

		hasIn, hasOut, hasCached, hasCacheWrite, hasReasoning, hasTotal bool
		inVal, outVal, cachedVal, cacheWriteVal, reasoningVal, totalVal int64
	)

	parseFields(fields, func(k, v string) {
		switch k {
		case "words":
			// Free text: intentionally discarded.
		case "reason":
			// Free text / error text: never stored or printed; only detect exact yield tag.
			if v == "yield" {
				yieldReason = true
			}
		case "revision":
			if !hasRevision {
				if n, err := strconv.ParseUint(v, 10, 64); err == nil {
					revision, hasRevision = n, true
				}
			}
		case "outcome":
			if !hasOutcome {
				outcome, hasOutcome = v, true
			}
		case "tier":
			if !hasTier && v != "" {
				tier, hasTier = v, true
			}
		case "effort":
			if !hasEffort && v != "" {
				effort, hasEffort = v, true
			}
		case "elapsed":
			if !hasElapsed {
				if dur, ok := parseNonNegDuration(v); ok {
					elapsed, hasElapsed = dur, true
				}
			}
		case "first":
			if !hasFirst {
				if dur, ok := parseNonNegDuration(v); ok {
					first, hasFirst = dur, true
				}
			}
		case "calls":
			if !hasCalls {
				rawCalls, hasCalls = v, true
			}
		case "in", "input", "input_tokens", "input-tokens":
			if !hasIn {
				if n, ok := parseNonNegInt(v); ok {
					inVal, hasIn = n, true
				}
			}
		case "out", "output", "output_tokens", "output-tokens":
			if !hasOut {
				if n, ok := parseNonNegInt(v); ok {
					outVal, hasOut = n, true
				}
			}
		case "cached", "cached_tokens", "cached-tokens", "cache_read", "cache-read", "cache_read_tokens", "cache-read-tokens":
			if !hasCached {
				if n, ok := parseNonNegInt(v); ok {
					cachedVal, hasCached = n, true
				}
			}
		case "cache_write", "cache-write", "cache_write_tokens", "cache-write-tokens",
			"cache_writes", "cache-writes", "cachewrite",
			"cached_write", "cached-write", "cache_creation", "cache-creation",
			"cache_creation_tokens", "cache-creation-tokens", "cache_written", "cache-written":
			if !hasCacheWrite {
				if n, ok := parseNonNegInt(v); ok {
					cacheWriteVal, hasCacheWrite = n, true
				}
			}
		case "reasoning", "reasoning_tokens", "reasoning-tokens":
			if !hasReasoning {
				if n, ok := parseNonNegInt(v); ok {
					reasoningVal, hasReasoning = n, true
				}
			}
		case "total", "total_tokens", "total-tokens":
			if !hasTotal {
				if n, ok := parseNonNegInt(v); ok {
					totalVal, hasTotal = n, true
				}
			}
		}
	})

	isCompleted, usageOnly := false, false
	switch outcome {
	case "drained":
		d.drained++
		usageOnly = true
	case "prefill":
		d.prefill++
		usageOnly = true
	case "completed":
		d.completed++
		isCompleted = true
	case "cancelled", "canceled":
		d.canceled++
	case "failed":
		d.failed++
	default:
		d.otherOut++
	}

	if hasIn {
		d.inTokens.add(inVal)
	}
	if hasOut {
		d.outTokens.add(outVal)
	}
	if hasCached {
		d.cachedTokens.add(cachedVal)
	}
	if hasCacheWrite {
		d.cacheWriteTokens.add(cacheWriteVal)
	}
	if hasReasoning {
		d.reasoningTokens.add(reasoningVal)
	}
	if hasTotal {
		d.totalTokens.add(totalVal)
	}
	if hasIn && hasCached {
		d.pairedCacheCount++
		d.pairedCacheIn += inVal
		d.pairedCacheHit += cachedVal
	}
	if usageOnly {
		return
	}
	d.total++

	if hasTier {
		d.tiers[sanitizeTier(tier)]++
	} else {
		d.missingTier++
	}

	if hasEffort {
		d.efforts[sanitizeEffort(effort)]++
	} else {
		d.missingEffort++
	}

	if hasElapsed {
		d.elapsedAll = append(d.elapsedAll, elapsed)
		if isCompleted {
			d.elapsedCompleted = append(d.elapsedCompleted, elapsed)
		}
	}
	if hasFirst && first > 0 {
		d.firstPositive = append(d.firstPositive, first)
	}

	hasDesktopAction := false
	if hasCalls && rawCalls != "" {
		for _, part := range strings.Split(rawCalls, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			safe := sanitizeCallName(name)
			d.calls[safe]++
			if safe != "done" {
				hasDesktopAction = true
			}
		}
	}

	if yieldReason || (isCompleted && hasRevision && revision > 0 && !hasDesktopAction) {
		d.yieldedLooks++
	} else if isCompleted && !hasDesktopAction {
		d.finalDone++
	}
}

func (s *summary) consumeTool(fields string) {
	t := &s.tools
	t.total++

	var (
		hasOp     bool
		op        string
		hasMethod bool
		method    string
		hasFail   bool
		failure   string

		hasSuccess   bool
		success      bool
		hasEarly     bool
		early        bool
		hasDuplicate bool
		duplicate    bool

		hasCapture bool
		capture    time.Duration
		hasFrame   bool
		frame      time.Duration
		hasExec    bool
		execDur    time.Duration
		hasAfter   bool
		afterDur   time.Duration
		hasWaited  bool
		waitedDur  time.Duration

		hasWait bool
	)

	parseFields(fields, func(k, v string) {
		switch k {
		case "args", "tool":
			// Tool args are ignored; op carries the canonical operation name.
		case "op":
			if !hasOp {
				op, hasOp = v, true
			}
		case "method":
			if !hasMethod && v != "" {
				method, hasMethod = v, true
			}
		case "failure":
			if !hasFail && v != "" {
				failure, hasFail = v, true
			}
		case "success":
			if !hasSuccess {
				if b, err := strconv.ParseBool(v); err == nil {
					success, hasSuccess = b, true
				}
			}
		case "early":
			if !hasEarly {
				if b, err := strconv.ParseBool(v); err == nil {
					early, hasEarly = b, true
				}
			}
		case "duplicate":
			if !hasDuplicate {
				if b, err := strconv.ParseBool(v); err == nil {
					duplicate, hasDuplicate = b, true
				}
			}
		case "capture-to-send":
			if !hasCapture {
				if dur, ok := parseNonNegDuration(v); ok {
					capture, hasCapture = dur, true
				}
			}
		case "frame-to-call":
			if !hasFrame {
				if dur, ok := parseNonNegDuration(v); ok {
					frame, hasFrame = dur, true
				}
			}
		case "exec":
			if !hasExec {
				if dur, ok := parseNonNegDuration(v); ok {
					execDur, hasExec = dur, true
				}
			}
		case "after-speech":
			if !hasAfter {
				if dur, ok := parseNonNegDuration(v); ok {
					afterDur, hasAfter = dur, true
				}
			}
		case "wait":
			if v != "" {
				hasWait = true
			}
		case "waited":
			if !hasWaited {
				if dur, ok := parseNonNegDuration(v); ok {
					waitedDur, hasWaited = dur, true
				}
			}
		}
	})

	safeOp := sanitizeOp(op)
	t.ops[safeOp]++

	if hasMethod {
		t.methods[sanitizeMethod(method)]++
	}
	if hasEarly && early {
		t.early++
	}
	if hasDuplicate && duplicate {
		t.duplicate++
	}

	if hasSuccess {
		if success {
			t.succeeded++
		} else {
			t.failed++
			if hasFail {
				t.failures[sanitizeFailure(failure)]++
			} else {
				t.failures["unspecified"]++
			}
		}
	} else if hasFail {
		t.failed++
		t.failures[sanitizeFailure(failure)]++
	}

	if hasCapture {
		t.captureToSend = append(t.captureToSend, capture)
	}
	if hasFrame {
		t.frameToCall = append(t.frameToCall, frame)
	}
	if hasExec {
		t.exec = append(t.exec, execDur)
	}
	if hasAfter {
		t.afterSpeech = append(t.afterSpeech, afterDur)
	}
	if hasWaited {
		t.waited = append(t.waited, waitedDur)
	}

	if safeOp == "wait" {
		if !duplicate {
			t.standaloneWaits++
		}
	} else if isClickOp(safeOp) {
		t.totalClicks++
		if duplicate {
			t.duplicateClicks++
		} else if hasSuccess && !success {
			t.failedClicks++
		} else if hasSuccess && success {
			t.actualClicks++
		}
		if hasWait && !duplicate {
			t.clickWithWait++
		}
	} else if hasWait && !duplicate {
		t.otherWithWait++
	}
}

func isClickOp(op string) bool {
	switch op {
	case "click", "browser_click", "double_click", "right_click", "middle_click":
		return true
	}
	return false
}

func parseNonNegDuration(v string) (time.Duration, bool) {
	if v == "" {
		return 0, false
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, false
	}
	return d, true
}

func parseNonNegInt(v string) (int64, bool) {
	if v == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func sanitizeTier(v string) string {
	switch v {
	case "default", "fast", "priority", "scale", "flex", "auto", "unspecified":
		return v
	}
	return "other"
}

func sanitizeEffort(v string) string {
	switch v {
	case "none", "minimal", "low", "medium", "high", "xhigh":
		return v
	}
	return "other"
}

func sanitizeCallName(v string) string {
	switch v {
	case "click", "click_icon", "drag", "scroll", "type", "key", "launch",
		"open_url", "omarchy", "shell", "browser", "wait", "reply", "done",
		"double_click", "right_click", "middle_click", "move", "clipboard":
		return v
	}
	return "other"
}

func sanitizeOp(v string) string {
	if v == "" {
		return "unspecified"
	}
	switch v {
	case "click", "drag", "scroll", "type", "key", "launch", "open_url",
		"omarchy", "shell", "wait", "done", "reply",
		"browser_click", "browser_type", "browser_navigate",
		"browser_new_window", "browser_elements", "browser_eval",
		"double_click", "right_click", "middle_click", "move",
		"clipboard", "invalid":
		return v
	}
	return "other"
}

func sanitizeMethod(v string) string {
	switch v {
	case "cdp", "atspi", "ocr", "point-check", "point", "icon", "moved", "unmoved":
		return v
	}
	return "other"
}

func sanitizeFailure(v string) string {
	switch v {
	case "cancelled", "canceled":
		return "cancelled"
	case "timeout", "browser-focus", "missing-tab", "cursor-miss",
		"close-up-rejected", "close-up-unavailable", "outside-window",
		"target-changed", "target-not-found", "ambiguous-target",
		"blocked-target", "lookup-unavailable", "activation-uncertain",
		"dependency-failed", "recheck", "previous-window",
		"invalid-call", "execution-failed":
		return v
	}
	return "other"
}

func percentileDuration(vals []time.Duration, p float64) (time.Duration, bool) {
	if len(vals) == 0 {
		return 0, false
	}
	cp := slices.Clone(vals)
	slices.Sort(cp)
	idx := nearestRankIndex(len(cp), p)
	return cp[idx], true
}

func percentileInt64(vals []int64, p float64) (int64, bool) {
	if len(vals) == 0 {
		return 0, false
	}
	cp := slices.Clone(vals)
	slices.Sort(cp)
	idx := nearestRankIndex(len(cp), p)
	return cp[idx], true
}

func nearestRankIndex(n int, p float64) int {
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		return 0
	}
	if idx >= n {
		return n - 1
	}
	return idx
}

func formatMs(d time.Duration) string {
	return fmt.Sprintf("%.1fms", float64(d)/float64(time.Millisecond))
}

func formatDurationLine(label string, vals []time.Duration) string {
	if len(vals) == 0 {
		return fmt.Sprintf("    %-20s n=0  p50=n/a  p95=n/a", label+":")
	}
	p50, _ := percentileDuration(vals, 0.50)
	p95, _ := percentileDuration(vals, 0.95)
	return fmt.Sprintf("    %-20s n=%d  p50=%s  p95=%s", label+":", len(vals), formatMs(p50), formatMs(p95))
}

func formatTokenLine(label string, m intMetric, totalDecisions int, extra string) string {
	missing := totalDecisions - len(m.values)
	if len(m.values) == 0 {
		return fmt.Sprintf("    %-12s n=0 (missing=%d)  not present", label+":", missing)
	}
	p50, _ := percentileInt64(m.values, 0.50)
	p95, _ := percentileInt64(m.values, 0.95)
	line := fmt.Sprintf("    %-12s n=%d (missing=%d)  sum=%d  p50=%d  p95=%d",
		label+":", len(m.values), missing, m.sum, p50, p95)
	if extra != "" {
		line += "  " + extra
	}
	return line
}

func formatCounts(counts map[string]int, missing int) string {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	if missing > 0 {
		parts = append(parts, fmt.Sprintf("missing=%d", missing))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, " ")
}

func (s *summary) writeReport(w io.Writer) error {
	d := &s.decisions
	t := &s.tools
	var b strings.Builder

	usage := d.drained + d.prefill
	fmt.Fprintln(&b, "Omadive OpenAI Loop Summary")
	fmt.Fprintf(&b, "Lines: total=%d matched=%d (decisions=%d tools=%d)\n\n",
		s.totalLines, d.total+usage+t.total, d.total, t.total)

	fmt.Fprintf(&b, "Decisions: total=%d\n", d.total)
	if d.otherOut > 0 {
		fmt.Fprintf(&b, "  outcomes: completed=%d canceled=%d failed=%d other=%d\n",
			d.completed, d.canceled, d.failed, d.otherOut)
	} else {
		fmt.Fprintf(&b, "  outcomes: completed=%d canceled=%d failed=%d\n",
			d.completed, d.canceled, d.failed)
	}
	fmt.Fprintf(&b, "  looks: yielded=%d final_done=%d\n", d.yieldedLooks, d.finalDone)
	fmt.Fprintf(&b, "  tier: %s\n", formatCounts(d.tiers, d.missingTier))
	fmt.Fprintf(&b, "  effort: %s\n", formatCounts(d.efforts, d.missingEffort))
	fmt.Fprintln(&b, "  timing (ms):")
	fmt.Fprintln(&b, formatDurationLine("elapsed (all)", d.elapsedAll))
	fmt.Fprintln(&b, formatDurationLine("elapsed (completed)", d.elapsedCompleted))
	fmt.Fprintln(&b, formatDurationLine("first (>0ms)", d.firstPositive))
	fmt.Fprintln(&b, "  usage (tokens; missing distinct from 0):")
	if usage > 0 {
		fmt.Fprintf(&b, "    includes, apart from the decisions above: drained=%d prefill=%d\n", d.drained, d.prefill)
	}
	fmt.Fprintln(&b, formatTokenLine("in", d.inTokens, d.total+usage, ""))
	fmt.Fprintln(&b, formatTokenLine("out", d.outTokens, d.total+usage, ""))
	cacheExtra := ""
	if d.pairedCacheCount > 0 && d.pairedCacheIn > 0 {
		pct := 100 * float64(d.pairedCacheHit) / float64(d.pairedCacheIn)
		cacheExtra = fmt.Sprintf("(%.1f%% of paired in, n=%d)", pct, d.pairedCacheCount)
	}
	fmt.Fprintln(&b, formatTokenLine("cached", d.cachedTokens, d.total+usage, cacheExtra))
	fmt.Fprintln(&b, formatTokenLine("cache_write", d.cacheWriteTokens, d.total+usage, ""))
	fmt.Fprintln(&b, formatTokenLine("reasoning", d.reasoningTokens, d.total+usage, ""))
	fmt.Fprintln(&b, formatTokenLine("total", d.totalTokens, d.total+usage, ""))
	fmt.Fprintf(&b, "  calls: %s\n\n", formatCounts(d.calls, 0))

	totalWaits := t.standaloneWaits + t.clickWithWait + t.otherWithWait
	fmt.Fprintf(&b, "Tools: total=%d\n", t.total)
	fmt.Fprintf(&b, "  outcomes: succeeded=%d failed=%d duplicate=%d early=%d\n",
		t.succeeded, t.failed, t.duplicate, t.early)
	if t.otherWithWait > 0 {
		fmt.Fprintf(&b, "  waits vs actual clicks: waits=%d (standalone=%d, click_with_wait=%d, other=%d) actual_clicks=%d (total_click_calls=%d, failed=%d, duplicate=%d)\n",
			totalWaits, t.standaloneWaits, t.clickWithWait, t.otherWithWait,
			t.actualClicks, t.totalClicks, t.failedClicks, t.duplicateClicks)
	} else {
		fmt.Fprintf(&b, "  waits vs actual clicks: waits=%d (standalone=%d, click_with_wait=%d) actual_clicks=%d (total_click_calls=%d, failed=%d, duplicate=%d)\n",
			totalWaits, t.standaloneWaits, t.clickWithWait,
			t.actualClicks, t.totalClicks, t.failedClicks, t.duplicateClicks)
	}
	fmt.Fprintln(&b, "  timing (ms):")
	fmt.Fprintln(&b, formatDurationLine("capture-to-send", t.captureToSend))
	fmt.Fprintln(&b, formatDurationLine("frame-to-call", t.frameToCall))
	fmt.Fprintln(&b, formatDurationLine("exec", t.exec))
	fmt.Fprintln(&b, formatDurationLine("after-speech", t.afterSpeech))
	fmt.Fprintln(&b, formatDurationLine("waited", t.waited))
	fmt.Fprintf(&b, "  ops: %s\n", formatCounts(t.ops, 0))
	fmt.Fprintf(&b, "  methods: %s\n", formatCounts(t.methods, 0))
	fmt.Fprintf(&b, "  failures: %s\n", formatCounts(t.failures, 0))

	_, err := io.WriteString(w, b.String())
	return err
}
