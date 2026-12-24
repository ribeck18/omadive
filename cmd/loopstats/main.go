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
	usageOnly  usageOnlyStats
	tools      toolStats
}

type usageOnlyStats struct {
	total            int
	drained          int
	prefill          int
	withUsage        int
	drainedWithUsage int
	prefillWithUsage int

	// WebSocket attempts whose decision is the HTTP row that follows.
	retry              int
	retryWithUsage     int
	retryAwaitingDrain int
	failedDrains       int // of drainedWithUsage, the ones for a failed look

	inSum         int64
	outSum        int64
	cachedSum     int64
	cacheWriteSum int64
	reasoningSum  int64
	totalSum      int64
	hasIn         bool
	hasOut        bool
	hasCached     bool
	hasCacheWrite bool
	hasReasoning  bool
	hasTotal      bool
}

type decisionStats struct {
	total int

	// Real decision categories (excludes usage-only drained/prefill/retry rows).
	terra   int
	local   int
	preview int
	skipped int

	// Outcomes across all real decisions.
	completed int
	canceled  int
	failed    int
	otherOut  int

	// Terra-only outcomes (excludes local, preview, skipped, usage-only).
	terraCompleted int
	terraCanceled  int
	terraFailed    int
	terraOther     int

	// Preview-only outcomes (transport=preview).
	previewCompleted int
	previewCanceled  int
	previewFailed    int
	previewOther     int

	// Local-only outcomes (transport=local).
	localCompleted int
	localCanceled  int
	localFailed    int
	localOther     int

	// Terra completed breakdown (mutually exclusive for v0.2.1+ rows with calls).
	terraActionable    int
	terraWaitCalls     int // decisions that called wait, however it ended
	terraWaitOnly      int // of those, the ones with no other action
	terraDroppedYields int // decisions that also called yield, counted as acted or escalated
	yieldedLooks       int
	bareWaitYields     int
	escalatedLooks     int
	finalDone          int
	terraLegacyNoCalls int

	// Distributions.
	transports       map[string]int
	missingTransport int

	planning        map[string]int
	missingPlanning int
	steered         int

	tiers       map[string]int
	missingTier int

	efforts       map[string]int
	missingEffort int

	calls map[string]int

	// Terra model latency & first-command metrics (excludes local=0, preview, skipped, usage-only).
	elapsedTerraAll        []time.Duration
	elapsedTerraCompleted  []time.Duration
	elapsedTerraActionable []time.Duration
	firstTerraActionable   []time.Duration

	// Separate preview latency metric (transport=preview, completed).
	elapsedPreviewCompleted []time.Duration

	// Observed token usage across all billable rows (terra, preview, drained, prefill, retry).
	inTokens         tokenMetric
	outTokens        tokenMetric
	cachedTokens     tokenMetric
	cacheWriteTokens tokenMetric
	reasoningTokens  tokenMetric
	totalTokens      tokenMetric

	pairedCacheCount int
	pairedCacheIn    int64
	pairedCacheHit   int64

	// Usage row-level coverage & cancellation caveats.
	terraWithUsage           int
	previewWithUsage         int
	canceledNoUsage          int
	canceledDrainableNoUsage int
	canceledHTTPPreviewNoUse int
	failedNoUsage            int
	failedAwaitingDrain      int
}

type tokenMetric struct {
	values                      []int64
	sum                         int64
	missingNonCanceled          int
	missingCanceledNonDrainable int
	missingCanceledDrainable    int
	observedDrained             int
	missingFailedDrainable      int
	observedFailedDrained       int
}

func (m *tokenMetric) add(v int64) {
	m.values = append(m.values, v)
	m.sum += v
}

func (m *tokenMetric) missing() int {
	// Matched separately, so a late failure cannot stand in for a cancellation.
	unmatched := max(0, m.missingCanceledDrainable-m.observedDrained) +
		max(0, m.missingFailedDrainable-m.observedFailedDrained)
	return m.missingNonCanceled + m.missingCanceledNonDrainable + unmatched
}

type usageRowKind int

const (
	usageRowTerra usageRowKind = iota
	usageRowPreview
	usageRowLocalOrSkipped
	usageRowDrained
	usageRowPrefill
	usageRowAwaitingFailedDrain
	usageRowFailedDrained
)

func (m *tokenMetric) record(kind usageRowKind, isCanceled, drainableCancel, present bool, val int64) {
	if present {
		m.add(val)
		switch kind {
		case usageRowDrained:
			m.observedDrained++
		case usageRowFailedDrained:
			m.observedFailedDrained++
		}
		return
	}
	switch kind {
	case usageRowAwaitingFailedDrain:
		m.missingFailedDrainable++
	case usageRowDrained, usageRowFailedDrained, usageRowLocalOrSkipped:
		// Drained rows only supply delayed usage for an already-counted WS look;
		// local/skipped rows are $0 and never billed.
	case usageRowPrefill:
		m.missingNonCanceled++
	case usageRowPreview:
		if isCanceled {
			m.missingCanceledNonDrainable++
		} else {
			m.missingNonCanceled++
		}
	case usageRowTerra:
		if isCanceled {
			if drainableCancel {
				m.missingCanceledDrainable++
			} else {
				m.missingCanceledNonDrainable++
			}
		} else {
			m.missingNonCanceled++
		}
	}
}

type toolStats struct {
	total        int
	succeeded    int
	failed       int
	duplicate    int
	early        int
	duringSpeech int
	skipped      map[string]int // never attempted, by reason

	standaloneWaits int
	clickWithWait   int
	otherWithWait   int
	timedWaits      int
	rejectedWaits   int

	totalClicks     int
	actualClicks    int
	failedClicks    int
	duplicateClicks int

	captureToSend  []time.Duration
	frameToCall    []time.Duration
	exec           []time.Duration
	speechToAction []time.Duration
	afterSpeech    []time.Duration
	waited         []time.Duration

	ops       map[string]int
	methods   map[string]int
	failures  map[string]int
	waitModes map[string]int
	waitEnded map[string]int
}

func newSummary() *summary {
	return &summary{
		decisions: decisionStats{
			transports: make(map[string]int),
			planning:   make(map[string]int),
			tiers:      make(map[string]int),
			efforts:    make(map[string]int),
			calls:      make(map[string]int),
		},
		tools: toolStats{
			ops:       make(map[string]int),
			methods:   make(map[string]int),
			failures:  make(map[string]int),
			skipped:   make(map[string]int),
			waitModes: make(map[string]int),
			waitEnded: make(map[string]int),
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
		s.consumeDecision(fields, false)
	case "legacy_decision":
		s.consumeDecision(fields, true)
	case "tool":
		s.consumeTool(fields)
	}
}

// extractStreamPayload strips optional journald/syslog metadata and Go log
// prefixes, returning the line kind ("decision", "legacy_decision", or "tool")
// and its key=value tail. It never searches inside quoted free text.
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
	if strings.HasPrefix(s, "stream openai revision=") {
		rest := s[len("stream openai "):]
		hasDecisionDur := false
		parseFields(rest, func(k, v string) {
			if k == "decision" {
				if _, valid := parseNonNegDuration(v); valid {
					hasDecisionDur = true
				}
			}
		})
		if hasDecisionDur {
			return "legacy_decision", rest, true
		}
		return "", "", false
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

func (s *summary) consumeDecision(fields string, legacy bool) {
	d := &s.decisions
	u := &s.usageOnly

	var (
		hasRevision bool
		revision    uint64

		hasOutcome bool
		outcome    string

		yieldReason     bool
		drainForFailure bool

		hasTransport bool
		transport    string

		hasTier bool
		tier    string

		hasEffort bool
		effort    string

		hasPlanning bool
		planning    string

		hasSteered bool
		steered    bool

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
			// Free text (transcript): intentionally discarded.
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
		case "drain_for":
			drainForFailure = v == "failed"
		case "transport":
			if !hasTransport && v != "" {
				transport, hasTransport = v, true
			}
		case "tier":
			if !hasTier && v != "" {
				tier, hasTier = v, true
			}
		case "effort":
			if !hasEffort && v != "" {
				effort, hasEffort = v, true
			}
		case "planning":
			if !hasPlanning && v != "" {
				planning, hasPlanning = v, true
			}
		case "depth":
			// Validated numeric metadata only; never echoed.
			_, _ = parseNonNegInt(v)
		case "steered":
			if !hasSteered {
				if b, err := strconv.ParseBool(v); err == nil {
					steered, hasSteered = b, true
				}
			}
		case "elapsed":
			if !hasElapsed {
				if dur, ok := parseNonNegDuration(v); ok {
					elapsed, hasElapsed = dur, true
				}
			}
		case "decision":
			// Historical v0.2.0 format logged decision=<elapsed>.
			if legacy && !hasElapsed {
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

	if legacy && !hasOutcome {
		outcome, hasOutcome = "completed", true
	}

	safeTransport := ""
	if hasTransport {
		safeTransport = sanitizeTransport(transport)
	}

	hasAnyToken := hasIn || hasOut || hasCached || hasCacheWrite || hasReasoning || hasTotal
	recordUsage := func(kind usageRowKind, isCanceled, drainableCancel bool) {
		d.inTokens.record(kind, isCanceled, drainableCancel, hasIn, inVal)
		d.outTokens.record(kind, isCanceled, drainableCancel, hasOut, outVal)
		d.cachedTokens.record(kind, isCanceled, drainableCancel, hasCached, cachedVal)
		d.cacheWriteTokens.record(kind, isCanceled, drainableCancel, hasCacheWrite, cacheWriteVal)
		d.reasoningTokens.record(kind, isCanceled, drainableCancel, hasReasoning, reasoningVal)
		d.totalTokens.record(kind, isCanceled, drainableCancel, hasTotal, totalVal)
		if hasIn && hasCached {
			d.pairedCacheCount++
			d.pairedCacheIn += inVal
			d.pairedCacheHit += cachedVal
		}
	}

	// Usage-only rows (drained WS looks, WS prefills, dedicated prefill transport,
	// and WS attempts retried over HTTP) retain token sums but are excluded from
	// decision counts, outcomes, tier, effort, transport, planning, calls, and
	// latency metrics.
	isPrefill := outcome == "prefill" || safeTransport == "prefill"
	awaitingFailedDrain := drainForFailure && !hasAnyToken
	if isPrefill || outcome == "drained" || outcome == "retry" {
		u.total++
		var withUsage *int
		switch {
		case isPrefill:
			u.prefill++
			withUsage = &u.prefillWithUsage
			recordUsage(usageRowPrefill, false, false)
		case outcome == "retry":
			u.retry++
			withUsage = &u.retryWithUsage
			if awaitingFailedDrain {
				u.retryAwaitingDrain++
				recordUsage(usageRowAwaitingFailedDrain, false, false)
			} else {
				recordUsage(usageRowTerra, false, false)
			}
		default:
			u.drained++
			withUsage = &u.drainedWithUsage
			if drainForFailure {
				if hasAnyToken {
					u.failedDrains++
				}
				recordUsage(usageRowFailedDrained, false, false)
			} else {
				recordUsage(usageRowDrained, false, false)
			}
		}
		if hasAnyToken {
			u.withUsage++
			*withUsage++
			if hasIn {
				u.inSum += inVal
				u.hasIn = true
			}
			if hasOut {
				u.outSum += outVal
				u.hasOut = true
			}
			if hasCached {
				u.cachedSum += cachedVal
				u.hasCached = true
			}
			if hasCacheWrite {
				u.cacheWriteSum += cacheWriteVal
				u.hasCacheWrite = true
			}
			if hasReasoning {
				u.reasoningSum += reasoningVal
				u.hasReasoning = true
			}
			if hasTotal {
				u.totalSum += totalVal
				u.hasTotal = true
			}
		}
		return
	}

	// Real decision row.
	d.total++
	if hasTransport {
		d.transports[safeTransport]++
	} else {
		d.missingTransport++
	}

	isCompleted, isCanceled, isFailed := false, false, false
	switch outcome {
	case "completed":
		d.completed++
		isCompleted = true
	case "cancelled", "canceled":
		d.canceled++
		isCanceled = true
	case "failed":
		d.failed++
		isFailed = true
	default:
		d.otherOut++
	}

	// Parse and sanitize calls across real decisions (never usage-only).
	hasActionableCall := false
	hasYieldCall := false
	hasEscalateCall := false
	hasWaitCall, hasOtherAction := false, false
	if hasCalls && rawCalls != "" {
		for _, part := range strings.Split(rawCalls, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			safe := sanitizeCallName(name)
			d.calls[safe]++
			switch safe {
			case "done", "verify":
			case "yield":
				hasYieldCall = true
			case "escalate":
				hasEscalateCall = true
			case "wait":
				hasWaitCall = true
			default:
				hasActionableCall = true
				hasOtherAction = true
			}
		}
	}
	// A decision's wait call says nothing about how the wait ended. Only the
	// tool results know whether it was timed.
	if hasWaitCall {
		hasActionableCall = true
	}

	// Partition real decisions into local ($0), skipped ($0), preview (close-up check),
	// and Terra model decisions.
	switch safeTransport {
	case "local":
		d.local++
		switch {
		case isCompleted:
			d.localCompleted++
		case isCanceled:
			d.localCanceled++
		case isFailed:
			d.localFailed++
		default:
			d.localOther++
		}
		recordUsage(usageRowLocalOrSkipped, isCanceled, false)
		return

	case "skipped":
		d.skipped++
		recordUsage(usageRowLocalOrSkipped, isCanceled, false)
		return

	case "preview":
		d.preview++
		switch {
		case isCompleted:
			d.previewCompleted++
			if hasElapsed {
				d.elapsedPreviewCompleted = append(d.elapsedPreviewCompleted, elapsed)
			}
		case isCanceled:
			d.previewCanceled++
		case isFailed:
			d.previewFailed++
		default:
			d.previewOther++
		}
		if hasAnyToken {
			d.previewWithUsage++
		} else if isCanceled {
			d.canceledNoUsage++
			d.canceledHTTPPreviewNoUse++
		} else if isFailed {
			d.failedNoUsage++
		}
		recordUsage(usageRowPreview, isCanceled, false)
		return
	}

	// Terra model decision (websocket, http, http-fallback, prepared, historical/empty, other).
	d.terra++
	switch {
	case isCompleted:
		d.terraCompleted++
	case isCanceled:
		d.terraCanceled++
	case isFailed:
		d.terraFailed++
	default:
		d.terraOther++
	}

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
	if hasPlanning {
		d.planning[sanitizePlanning(planning)]++
	} else {
		d.missingPlanning++
	}
	if hasSteered && steered {
		d.steered++
	}

	if hasElapsed {
		d.elapsedTerraAll = append(d.elapsedTerraAll, elapsed)
		if isCompleted {
			d.elapsedTerraCompleted = append(d.elapsedTerraCompleted, elapsed)
		}
	}

	if isCompleted {
		switch {
		case legacy && !hasCalls:
			d.terraLegacyNoCalls++
		case hasActionableCall:
			d.terraActionable++
			if hasWaitCall {
				d.terraWaitCalls++
				if !hasOtherAction && !hasEscalateCall {
					d.terraWaitOnly++
				}
			}
			if hasYieldCall {
				d.terraDroppedYields++
			}
			if hasElapsed {
				d.elapsedTerraActionable = append(d.elapsedTerraActionable, elapsed)
			}
			if hasFirst && first > 0 {
				d.firstTerraActionable = append(d.firstTerraActionable, first)
			}
		case hasEscalateCall:
			d.escalatedLooks++
			if hasYieldCall {
				d.terraDroppedYields++
			}
		case yieldReason || hasYieldCall || (hasRevision && revision > 0):
			d.yieldedLooks++
			if hasYieldCall {
				d.bareWaitYields++
			}
		default:
			d.finalDone++
		}
	}

	drainableCancel := isCanceled && !hasAnyToken && safeTransport != "http" && safeTransport != "http-fallback"
	if hasAnyToken {
		d.terraWithUsage++
	} else if awaitingFailedDrain {
		// The outcome may still be cancelled, if that came right after the failure.
		d.failedNoUsage++
		d.failedAwaitingDrain++
		recordUsage(usageRowAwaitingFailedDrain, false, false)
		return
	} else if isCanceled {
		d.canceledNoUsage++
		if drainableCancel {
			d.canceledDrainableNoUsage++
		} else {
			d.canceledHTTPPreviewNoUse++
		}
	} else if isFailed {
		d.failedNoUsage++
	}
	recordUsage(usageRowTerra, isCanceled, drainableCancel)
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

		hasSuccess      bool
		success         bool
		hasEarly        bool
		early           bool
		hasDuplicate    bool
		duplicate       bool
		hasDuringSpeech bool
		duringSpeech    bool

		hasCapture bool
		capture    time.Duration
		hasFrame   bool
		frame      time.Duration
		hasExec    bool
		execDur    time.Duration
		hasSpeech  bool
		speechDur  time.Duration
		hasAfter   bool
		afterDur   time.Duration
		hasWaited  bool
		waitedDur  time.Duration

		hasWait      bool
		waitMode     string
		hasWaitEnded bool
		waitEnded    string
	)

	parseFields(fields, func(k, v string) {
		switch k {
		case "args", "tool":
			// Free/fingerprint text or raw tool name: ignored so secrets can never leak.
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
		case "during-speech":
			if !hasDuringSpeech {
				if b, err := strconv.ParseBool(v); err == nil {
					duringSpeech, hasDuringSpeech = b, true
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
		case "speech-to-action":
			if !hasSpeech {
				if dur, ok := parseNonNegDuration(v); ok {
					speechDur, hasSpeech = dur, true
				}
			}
		case "after-speech":
			if !hasAfter {
				if dur, ok := parseNonNegDuration(v); ok {
					afterDur, hasAfter = dur, true
				}
			}
		case "wait":
			if !hasWait && v != "" {
				waitMode, hasWait = v, true
			}
		case "max":
			// Validated duration metadata only; never echoed.
			_, _ = parseNonNegDuration(v)
		case "waited":
			if !hasWaited {
				if dur, ok := parseNonNegDuration(v); ok {
					waitedDur, hasWaited = dur, true
				}
			}
		case "ended":
			if !hasWaitEnded && v != "" {
				waitEnded, hasWaitEnded = v, true
			}
		}
	})

	// Calls dropped before they ran have a timing row but no outcome or latency.
	switch failure {
	case "dependency-failed", "context-changed":
		t.skipped[failure]++
		return
	}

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
	if hasDuringSpeech && duringSpeech {
		t.duringSpeech++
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
	if hasSpeech {
		t.speechToAction = append(t.speechToAction, speechDur)
	}
	if hasAfter {
		t.afterSpeech = append(t.afterSpeech, afterDur)
	}
	if hasWaited {
		t.waited = append(t.waited, waitedDur)
	}

	safeWaitMode := ""
	if hasWait {
		safeWaitMode = sanitizeWaitMode(waitMode)
		t.waitModes[safeWaitMode]++
	}
	if hasWaitEnded {
		t.waitEnded[sanitizeWaitEnded(waitEnded)]++
	}

	if safeOp == "wait" {
		if !duplicate {
			if hasSuccess && !success && !hasWait && !hasWaited {
				t.rejectedWaits++
			} else {
				t.standaloneWaits++
				if safeWaitMode == "time" {
					t.timedWaits++
				}
			}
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
			if safeWaitMode == "time" {
				t.timedWaits++
			}
		}
	} else if hasWait && !duplicate {
		t.otherWithWait++
		if safeWaitMode == "time" {
			t.timedWaits++
		}
	}
}

func isClickOp(op string) bool {
	switch op {
	case "click", "click_icon", "browser_click", "double_click", "right_click", "middle_click":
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

func sanitizeTransport(v string) string {
	switch v {
	case "websocket", "http", "http-fallback", "local", "preview", "prepared", "skipped", "prefill":
		return v
	}
	return "other"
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
	case "none", "minimal", "low", "medium", "high", "xhigh", "unspecified":
		return v
	}
	return "other"
}

func sanitizePlanning(v string) string {
	switch v {
	case "cancelled", "canceled":
		return "cancelled"
	case "none", "used", "miss":
		return v
	}
	return "other"
}

func sanitizeCallName(v string) string {
	switch v {
	case "click", "click_icon", "double_click", "right_click", "middle_click",
		"move", "drag", "scroll",
		"type", "key", "hold_key", "hold_button",
		"launch", "open_url", "omarchy", "shell", "clipboard",
		"browser", "browser_click", "browser_type", "browser_navigate",
		"browser_new_window", "browser_elements", "browser_eval",
		"monitor", "monitors", "draw",
		"wait", "yield", "escalate", "reply", "done",
		"verify":
		return v
	}
	return "other"
}

func sanitizeOp(v string) string {
	if v == "" {
		return "unspecified"
	}
	switch v {
	case "click", "click_icon", "double_click", "right_click", "middle_click",
		"move", "drag", "scroll",
		"type", "key", "hold_key", "hold_button",
		"launch", "open_url", "omarchy", "shell", "clipboard",
		"browser", "browser_click", "browser_type", "browser_navigate",
		"browser_new_window", "browser_elements", "browser_eval",
		"monitor", "monitors", "draw",
		"wait", "yield", "escalate", "reply", "done",
		"invalid":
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
		"recheck", "previous-window",
		"invalid-call", "execution-failed":
		return v
	}
	return "other"
}

func sanitizeWaitMode(v string) string {
	switch v {
	case "settled", "change", "text", "time":
		return v
	}
	return "other"
}

func sanitizeWaitEnded(v string) string {
	switch v {
	case "cancelled", "canceled":
		return "cancelled"
	case "settled", "changed", "found", "elapsed", "unchanged",
		"moving", "missing", "unavailable", "speech":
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

func formatDurationLine(width int, label string, vals []time.Duration) string {
	if len(vals) == 0 {
		return fmt.Sprintf("    %-*s n=0  p50=n/a  p95=n/a", width, label+":")
	}
	p50, _ := percentileDuration(vals, 0.50)
	p95, _ := percentileDuration(vals, 0.95)
	return fmt.Sprintf("    %-*s n=%d  p50=%s  p95=%s", width, label+":", len(vals), formatMs(p50), formatMs(p95))
}

func formatTokenLine(label string, m tokenMetric, extra string) string {
	missing := m.missing()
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

func formatOutcomes(completed, canceled, failed, other int) string {
	if other > 0 {
		return fmt.Sprintf("completed=%d canceled=%d failed=%d other=%d", completed, canceled, failed, other)
	}
	return fmt.Sprintf("completed=%d canceled=%d failed=%d", completed, canceled, failed)
}

func (s *summary) writeReport(w io.Writer) error {
	d := &s.decisions
	u := &s.usageOnly
	t := &s.tools
	var b strings.Builder

	fmt.Fprintln(&b, "Omadive OpenAI Loop Summary")
	fmt.Fprintf(&b, "Lines: total=%d matched=%d (decisions=%d usage_only=%d tools=%d)\n\n",
		s.totalLines, d.total+u.total+t.total, d.total, u.total, t.total)

	if d.skipped > 0 {
		fmt.Fprintf(&b, "Decisions: total=%d (terra=%d local=%d preview=%d skipped=%d)\n",
			d.total, d.terra, d.local, d.preview, d.skipped)
	} else {
		fmt.Fprintf(&b, "Decisions: total=%d (terra=%d local=%d preview=%d)\n",
			d.total, d.terra, d.local, d.preview)
	}
	fmt.Fprintf(&b, "  outcomes: %s\n", formatOutcomes(d.completed, d.canceled, d.failed, d.otherOut))
	if d.local > 0 || d.preview > 0 || d.skipped > 0 {
		fmt.Fprintf(&b, "  terra outcomes: %s\n", formatOutcomes(d.terraCompleted, d.terraCanceled, d.terraFailed, d.terraOther))
	}
	if d.preview > 0 {
		fmt.Fprintf(&b, "  preview outcomes: %s\n", formatOutcomes(d.previewCompleted, d.previewCanceled, d.previewFailed, d.previewOther))
	}
	if d.local > 0 && d.local != d.localCompleted {
		fmt.Fprintf(&b, "  local outcomes: %s\n", formatOutcomes(d.localCompleted, d.localCanceled, d.localFailed, d.localOther))
	}
	if d.terraLegacyNoCalls > 0 {
		fmt.Fprintf(&b, "  looks (terra completed): actionable=%d (wait_calls=%d wait_only=%d) yielded=%d (bare_wait=%d dropped_yield=%d) escalated=%d final_done=%d legacy_no_calls=%d\n",
			d.terraActionable, d.terraWaitCalls, d.terraWaitOnly, d.yieldedLooks, d.bareWaitYields, d.terraDroppedYields, d.escalatedLooks, d.finalDone, d.terraLegacyNoCalls)
	} else {
		fmt.Fprintf(&b, "  looks (terra completed): actionable=%d (wait_calls=%d wait_only=%d) yielded=%d (bare_wait=%d dropped_yield=%d) escalated=%d final_done=%d\n",
			d.terraActionable, d.terraWaitCalls, d.terraWaitOnly, d.yieldedLooks, d.bareWaitYields, d.terraDroppedYields, d.escalatedLooks, d.finalDone)
	}
	fmt.Fprintf(&b, "  usage-only (excluded from decisions): total=%d (drained=%d prefill=%d",
		u.total, u.drained, u.prefill)
	if u.retry > 0 {
		fmt.Fprintf(&b, " retry=%d", u.retry)
	}
	fmt.Fprintln(&b, ")")
	fmt.Fprintf(&b, "  transport: %s\n", formatCounts(d.transports, d.missingTransport))
	if d.steered > 0 {
		fmt.Fprintf(&b, "  planning (terra): %s (steered=%d)\n", formatCounts(d.planning, d.missingPlanning), d.steered)
	} else {
		fmt.Fprintf(&b, "  planning (terra): %s\n", formatCounts(d.planning, d.missingPlanning))
	}
	fmt.Fprintf(&b, "  tier (terra): %s\n", formatCounts(d.tiers, d.missingTier))
	fmt.Fprintf(&b, "  effort (terra): %s\n", formatCounts(d.efforts, d.missingEffort))
	fmt.Fprintln(&b, "  timing (ms; terra only, excludes local=0/preview/usage-only):")
	fmt.Fprintln(&b, formatDurationLine(28, "elapsed (terra all)", d.elapsedTerraAll))
	fmt.Fprintln(&b, formatDurationLine(28, "elapsed (terra completed)", d.elapsedTerraCompleted))
	fmt.Fprintln(&b, formatDurationLine(28, "elapsed (terra actionable)", d.elapsedTerraActionable))
	fmt.Fprintln(&b, formatDurationLine(28, "first (actionable >0ms)", d.firstTerraActionable))
	if d.preview > 0 {
		fmt.Fprintln(&b, formatDurationLine(28, "elapsed (preview completed)", d.elapsedPreviewCompleted))
	}
	fmt.Fprintln(&b, "  usage (tokens; includes preview & usage-only; missing distinct from 0):")
	fmt.Fprintln(&b, formatTokenLine("in", d.inTokens, ""))
	fmt.Fprintln(&b, formatTokenLine("out", d.outTokens, ""))
	cacheExtra := ""
	if d.pairedCacheCount > 0 && d.pairedCacheIn > 0 {
		pct := 100 * float64(d.pairedCacheHit) / float64(d.pairedCacheIn)
		cacheExtra = fmt.Sprintf("(%.1f%% of paired in, n=%d)", pct, d.pairedCacheCount)
	}
	fmt.Fprintln(&b, formatTokenLine("cached", d.cachedTokens, cacheExtra))
	fmt.Fprintln(&b, formatTokenLine("cache_write", d.cacheWriteTokens, ""))
	fmt.Fprintln(&b, formatTokenLine("reasoning", d.reasoningTokens, ""))
	fmt.Fprintln(&b, formatTokenLine("total", d.totalTokens, ""))
	if u.total > 0 || d.preview > 0 || d.local > 0 || d.skipped > 0 {
		fmt.Fprintf(&b, "    sources (rows with usage): terra=%d preview=%d drained=%d prefill=%d",
			d.terraWithUsage, d.previewWithUsage, u.drainedWithUsage, u.prefillWithUsage)
		if u.retry > 0 {
			fmt.Fprintf(&b, " retry=%d", u.retryWithUsage)
		}
		if d.local > 0 || d.skipped > 0 {
			var excl []string
			if d.local > 0 {
				excl = append(excl, fmt.Sprintf("local=%d", d.local))
			}
			if d.skipped > 0 {
				excl = append(excl, fmt.Sprintf("skipped=%d", d.skipped))
			}
			fmt.Fprintf(&b, " (excluded $0: %s)", strings.Join(excl, " "))
		}
		fmt.Fprintln(&b)
	}
	if u.withUsage > 0 {
		var parts []string
		if u.hasIn {
			parts = append(parts, fmt.Sprintf("in=%d", u.inSum))
		}
		if u.hasOut {
			parts = append(parts, fmt.Sprintf("out=%d", u.outSum))
		}
		if u.hasCached {
			parts = append(parts, fmt.Sprintf("cached=%d", u.cachedSum))
		}
		if u.hasCacheWrite {
			parts = append(parts, fmt.Sprintf("cache_write=%d", u.cacheWriteSum))
		}
		if u.hasReasoning {
			parts = append(parts, fmt.Sprintf("reasoning=%d", u.reasoningSum))
		}
		if u.hasTotal {
			parts = append(parts, fmt.Sprintf("total=%d", u.totalSum))
		}
		fmt.Fprintf(&b, "    usage-only token sums: %s\n", strings.Join(parts, " "))
	}
	writeUsageCaveats(&b, d, u)
	fmt.Fprintf(&b, "  calls: %s\n\n", formatCounts(d.calls, 0))

	totalWaits := t.standaloneWaits + t.clickWithWait + t.otherWithWait
	fmt.Fprintf(&b, "Tools: total=%d\n", t.total)
	fmt.Fprintf(&b, "  outcomes: succeeded=%d failed=%d duplicate=%d early=%d during_speech=%d\n",
		t.succeeded, t.failed, t.duplicate, t.early, t.duringSpeech)
	if len(t.skipped) > 0 {
		fmt.Fprintf(&b, "  skipped (never attempted): %s\n", formatCounts(t.skipped, 0))
	}
	waitParts := fmt.Sprintf("standalone=%d, click_with_wait=%d", t.standaloneWaits, t.clickWithWait)
	if t.otherWithWait > 0 {
		waitParts += fmt.Sprintf(", other=%d", t.otherWithWait)
	}
	waitMeta := fmt.Sprintf("timed=%d", t.timedWaits)
	if t.rejectedWaits > 0 {
		waitMeta += fmt.Sprintf(", rejected=%d", t.rejectedWaits)
	}
	fmt.Fprintf(&b, "  waits vs actual clicks: waits=%d (%s; %s) actual_clicks=%d (total_click_calls=%d, failed=%d, duplicate=%d)\n",
		totalWaits, waitParts, waitMeta,
		t.actualClicks, t.totalClicks, t.failedClicks, t.duplicateClicks)
	if len(t.waitModes) > 0 {
		fmt.Fprintf(&b, "  wait_modes: %s\n", formatCounts(t.waitModes, 0))
	}
	if len(t.waitEnded) > 0 {
		fmt.Fprintf(&b, "  wait_ended: %s\n", formatCounts(t.waitEnded, 0))
	}
	fmt.Fprintln(&b, "  timing (ms):")
	fmt.Fprintln(&b, formatDurationLine(20, "capture-to-send", t.captureToSend))
	fmt.Fprintln(&b, formatDurationLine(20, "frame-to-call", t.frameToCall))
	fmt.Fprintln(&b, formatDurationLine(20, "exec", t.exec))
	fmt.Fprintln(&b, formatDurationLine(20, "speech-to-action", t.speechToAction))
	fmt.Fprintln(&b, formatDurationLine(20, "after-speech", t.afterSpeech))
	fmt.Fprintln(&b, formatDurationLine(20, "waited", t.waited))
	fmt.Fprintf(&b, "  ops: %s\n", formatCounts(t.ops, 0))
	fmt.Fprintf(&b, "  methods: %s\n", formatCounts(t.methods, 0))
	fmt.Fprintf(&b, "  failures: %s\n", formatCounts(t.failures, 0))

	_, err := io.WriteString(w, b.String())
	return err
}

func writeUsageCaveats(b *strings.Builder, d *decisionStats, u *usageOnlyStats) {
	canceledDrains := u.drainedWithUsage - u.failedDrains
	unrecoveredDrainable := d.canceledDrainableNoUsage - canceledDrains
	if unrecoveredDrainable < 0 {
		unrecoveredDrainable = 0
	}
	unrecoveredCanceled := d.canceledHTTPPreviewNoUse + unrecoveredDrainable
	extraDrained := canceledDrains - d.canceledDrainableNoUsage
	if extraDrained < 0 {
		extraDrained = 0
	}

	if d.canceledNoUsage > 0 {
		if unrecoveredCanceled > 0 {
			fmt.Fprintf(b, "    caveat: %d canceled decision(s) have unknown usage (canceled_without_usage=%d, drained_with_usage=%d",
				unrecoveredCanceled, d.canceledNoUsage, canceledDrains)
			if d.canceledHTTPPreviewNoUse > 0 {
				fmt.Fprintf(b, ", non_drainable_http_or_preview=%d", d.canceledHTTPPreviewNoUse)
			}
			fmt.Fprintln(b, "); canceled HTTP/preview requests, closed sockets, or unfinished drains are not logged — reconcile actual charges with provider usage.")
		} else {
			fmt.Fprintf(b, "    caveat: %d canceled decision(s) without inline usage matched by %d drained WS row(s); failed drains, disconnects, or canceled HTTP/preview requests still have unknown server-side usage — reconcile actual charges with provider usage.\n",
				d.canceledNoUsage, canceledDrains)
		}
	}
	if extraDrained > 0 {
		fmt.Fprintf(b, "    caveat: %d drained usage-only row(s) had no matching canceled decision in this log window (log may start mid-turn).\n",
			extraDrained)
	}
	awaiting := d.failedAwaitingDrain + u.retryAwaitingDrain
	if extra := u.failedDrains - awaiting; extra > 0 {
		fmt.Fprintf(b, "    caveat: %d drained usage-only row(s) had no matching failed decision in this log window (log may start mid-turn).\n",
			extra)
	}
	if n := d.failedNoUsage + u.retry - u.retryWithUsage - min(awaiting, u.failedDrains); n > 0 {
		kind := "decision(s)"
		if u.retry > 0 {
			kind = "decision(s) or retried attempt(s)"
		}
		fmt.Fprintf(b, "    caveat: %d failed %s omitted usage; partial server-side usage may be unlogged — reconcile with provider usage.\n",
			n, kind)
	}
}
