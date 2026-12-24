package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	maxCommandLineBytes = 64 << 10  // bounds a single command line, including long type text
	maxCommandTextBytes = 256 << 10 // bounds total streamed/completed text per response
	maxCommandBatch     = 32        // bounds actionable commands per response (< executor queue cap)
	maxCommandLines     = 256       // bounds total lines processed per response, including noise

	plainTypePrefix = "type "
)

var nextCommandCallID atomic.Uint64

func newCommandCallID() string {
	return fmt.Sprintf("cmd_%d", nextCommandCallID.Add(1))
}

// commandReader turns incremental plaintext command deltas from OpenAI
// Responses into ordered tool calls for a callSink. Each complete line runs
// immediately, plain type lines stream before their newline, and complete
// reconciles the final validated response text without executing anything twice.
type commandReader struct {
	mu      sync.Mutex
	parse   func(string) (Event, error)
	sink    callSink
	started time.Time

	seen      strings.Builder
	line      strings.Builder
	lines     int
	pendingCR bool

	typing       *streamingType
	typeDeclined bool

	calls     []Event // all accepted actionable calls in order (Args complete, Typing nil)
	begunList []Event // calls already handed to sink in order (Typing preserved, Args reconstructed)
	control   *Event  // pending 'yield' or 'escalate' while no real action has won

	firstDur  time.Duration
	stopped   bool   // reached terminal done/reply/monitor, or maxCommandBatch
	cut       bool   // the response went on after that
	completed bool   // complete succeeded
	finalText string // exact text accepted by complete
	aborted   bool
	err       error
}

type streamingType struct {
	id       string
	stream   *TextStream
	begunIdx int
	consumed int // byte offset in r.line already fed into dec
	dec      typeEscapeDecoder
}

func newCommandReader(parse func(string) (Event, error), sink callSink) *commandReader {
	return &commandReader{
		parse:   parse,
		sink:    sink,
		started: time.Now(),
	}
}

// feed processes one incremental output_text delta. Complete lines are parsed and
// forwarded to the sink immediately; an in-progress plain type line opens
// sink.typing before its newline arrives.
func (r *commandReader) feed(delta string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.aborted || r.err != nil {
		return r.err
	}
	if r.completed {
		return fmt.Errorf("%w: command delta after completion", errInvalidOutput)
	}
	if r.parse == nil {
		return r.fail(fmt.Errorf("%w: missing command parser", errInvalidOutput))
	}
	if delta == "" {
		return nil
	}
	if r.seen.Len()+len(delta) > maxCommandTextBytes {
		return r.fail(fmt.Errorf("%w: command output exceeds %d bytes", errInvalidOutput, maxCommandTextBytes))
	}
	r.seen.WriteString(delta)
	if r.stopped {
		r.ignore(delta)
		return nil
	}
	for len(delta) > 0 && !r.stopped {
		if r.pendingCR {
			r.pendingCR = false
			if delta[0] == '\n' {
				delta = delta[1:]
				if err := r.finishCurrentLine(true); err != nil {
					return err
				}
				continue
			}
			if err := r.appendLine("\r"); err != nil {
				return err
			}
		}
		nl := strings.IndexByte(delta, '\n')
		if nl < 0 {
			if strings.HasSuffix(delta, "\r") {
				r.pendingCR = true
				delta = delta[:len(delta)-1]
			}
			if len(delta) > 0 {
				if err := r.appendLine(delta); err != nil {
					return err
				}
			}
			return r.streamTypeIfReady()
		}
		seg := delta[:nl]
		delta = delta[nl+1:]
		if strings.HasSuffix(seg, "\r") {
			seg = seg[:len(seg)-1]
		}
		if len(seg) > 0 {
			if err := r.appendLine(seg); err != nil {
				return err
			}
		}
		if err := r.finishCurrentLine(true); err != nil {
			return err
		}
	}
	r.ignore(delta)
	return nil
}

// complete validates the final response text against everything already streamed,
// parses any unseen suffix or unterminated trailing line (including non-streamed
// responses), closes any open type stream, and returns the full ordered history
// of calls. Calls not previously sent to the sink are returned here without
// invoking the sink again.
func (r *commandReader) complete(text string) ([]Event, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.aborted || r.err != nil {
		return nil, r.err
	}
	if r.completed {
		if text != r.finalText {
			return nil, fmt.Errorf("%w: completed text does not match earlier completion", errInvalidOutput)
		}
		return r.resultSnapshot(), nil
	}
	if r.parse == nil {
		return nil, r.fail(fmt.Errorf("%w: missing command parser", errInvalidOutput))
	}
	rest, ok := strings.CutPrefix(text, r.seen.String())
	if !ok {
		return nil, r.fail(fmt.Errorf("%w: completed text does not match streamed output", errInvalidOutput))
	}
	if len(text) > maxCommandTextBytes {
		return nil, r.fail(fmt.Errorf("%w: command output exceeds %d bytes", errInvalidOutput, maxCommandTextBytes))
	}
	r.seen.WriteString(rest)
	if r.stopped {
		r.ignore(rest)
		r.completed, r.finalText = true, text
		return r.resultSnapshot(), nil
	}

	// If a streamed type line is open when complete runs, settle its text and
	// validate it immediately, then finish its TextStream once we know whether
	// any additional actionable call follows in the unseen suffix.
	var settledStream *TextStream
	var settledEnd TextEnd
	var callsAfterType int
	defer func() {
		if settledStream != nil {
			settledEnd.More = r.err == nil && len(r.calls) > callsAfterType
			settledStream.Finish(settledEnd)
		}
	}()

	settleLine := func() error {
		if r.typing != nil {
			ts, end, err := r.settleStreamedType()
			if err != nil {
				return err
			}
			settledStream, settledEnd, callsAfterType = ts, end, len(r.calls)
			return nil
		}
		return r.finishNormalLine(false)
	}

	for len(rest) > 0 && !r.stopped {
		if r.pendingCR {
			r.pendingCR = false
			if rest[0] == '\n' {
				rest = rest[1:]
				if err := settleLine(); err != nil {
					return nil, err
				}
				continue
			}
			if err := r.appendLine("\r"); err != nil {
				return nil, err
			}
		}
		nl := strings.IndexByte(rest, '\n')
		if nl < 0 {
			if strings.HasSuffix(rest, "\r") {
				r.pendingCR = true
				rest = rest[:len(rest)-1]
			}
			if len(rest) > 0 {
				if err := r.appendLine(rest); err != nil {
					return nil, err
				}
			}
			break
		}
		seg := rest[:nl]
		rest = rest[nl+1:]
		if strings.HasSuffix(seg, "\r") {
			seg = seg[:len(seg)-1]
		}
		if len(seg) > 0 {
			if err := r.appendLine(seg); err != nil {
				return nil, err
			}
		}
		if err := settleLine(); err != nil {
			return nil, err
		}
	}

	if r.stopped {
		r.ignore(rest)
	} else {
		if r.pendingCR {
			r.pendingCR = false
			if err := r.appendLine("\r"); err != nil {
				return nil, err
			}
		}
		if r.typing != nil || r.line.Len() > 0 {
			if err := settleLine(); err != nil {
				return nil, err
			}
		}
	}

	if r.firstDur == 0 && len(r.calls) > 0 {
		r.markFirst()
	}
	r.completed, r.finalText = true, text
	return r.resultSnapshot(), nil
}

// abort terminates reading immediately and finishes any open TextStream with
// err so waiting readers unblock. Calls already begun remain available via
// begun() with reconstructed Args.
func (r *commandReader) abort(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		err = context.Canceled
	}
	if r.aborted || r.completed {
		return
	}
	r.aborted = true
	if r.err == nil {
		r.err = err
	}
	r.finishOpenTypingWithErr(err)
}

// begun returns the calls already handed to the sink, in order, with
// reconstructed JSON Args for any streamed type call.
func (r *commandReader) begun() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.begunList) == 0 {
		return nil
	}
	out := make([]Event, len(r.begunList))
	for i, e := range r.begunList {
		if e.Typing != nil && len(e.Args) == 0 {
			e.Args = marshalTypeArgs(e.Typing.Written())
		} else {
			e.Args = bytes.Clone(e.Args)
		}
		out[i] = e
	}
	return out
}

// first returns the duration from construction to the first actionable command,
// or zero if none has occurred.
func (r *commandReader) first() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.firstDur
}

func (r *commandReader) markFirst() {
	if r.firstDur != 0 {
		return
	}
	d := time.Since(r.started)
	if d <= 0 {
		d = time.Nanosecond
	}
	r.firstDur = d
}

func (r *commandReader) appendLine(s string) error {
	if strings.ContainsAny(s, "\r\n\x00") {
		return r.fail(fmt.Errorf("%w: command line contains raw CR or NUL", errInvalidOutput))
	}
	if r.line.Len()+len(s) > maxCommandLineBytes {
		return r.fail(fmt.Errorf("%w: command line exceeds %d bytes", errInvalidOutput, maxCommandLineBytes))
	}
	r.line.WriteString(s)
	return nil
}

func (r *commandReader) fail(err error) error {
	if r.err == nil {
		r.err = err
	}
	r.finishOpenTypingWithErr(r.err)
	return r.err
}

func (r *commandReader) finishOpenTypingWithErr(err error) {
	if r.typing == nil {
		return
	}
	ts := r.typing.stream
	idx := r.typing.begunIdx
	r.typing = nil
	ts.Finish(TextEnd{Err: err})
	r.begunList[idx].Args = marshalTypeArgs(ts.Written())
}

// streamTypeIfReady opens sink.typing for an in-progress plain "type " line
// once decoded text is ready, or appends newly decoded text to the open stream.
func (r *commandReader) streamTypeIfReady() error {
	if r.sink == nil || r.typeDeclined {
		return nil
	}
	if r.typing != nil {
		r.pumpTyping()
		return nil
	}
	raw := r.line.String()
	if !strings.HasPrefix(raw, plainTypePrefix) || len(raw) == len(plainTypePrefix) {
		return nil
	}
	var dec typeEscapeDecoder
	ready := dec.feed(raw[len(plainTypePrefix):])
	if ready == "" {
		return nil
	}
	if r.lines+1 > maxCommandLines {
		return r.fail(fmt.Errorf("%w: command output exceeds %d lines", errInvalidOutput, maxCommandLines))
	}
	id := newCommandCallID()
	ts := r.sink.typing(id)
	if ts == nil {
		r.typeDeclined = true
		return nil
	}
	r.control = nil
	r.markFirst()
	r.begunList = append(r.begunList, Event{
		Kind:        EventToolCall,
		ID:          id,
		Name:        "type",
		Typing:      ts,
		MoreInBatch: true,
	})
	r.typing = &streamingType{
		id:       id,
		stream:   ts,
		begunIdx: len(r.begunList) - 1,
		consumed: len(raw),
		dec:      dec,
	}
	ts.Append(ready)
	return nil
}

func (r *commandReader) pumpTyping() {
	st := r.typing
	if st == nil {
		return
	}
	raw := r.line.String()
	if st.consumed < len(raw) {
		if ready := st.dec.feed(raw[st.consumed:]); ready != "" {
			st.stream.Append(ready)
		}
		st.consumed = len(raw)
	}
}

func (r *commandReader) finishCurrentLine(emitToSink bool) error {
	if r.typing != nil {
		ts, end, err := r.settleStreamedType()
		if err != nil {
			return err
		}
		end.More = true
		ts.Finish(end)
		return nil
	}
	return r.finishNormalLine(emitToSink)
}

// settleStreamedType flushes remaining decoded text into the open TextStream,
// validates the completed raw line through parse, and records the call. The
// caller finishes the returned TextStream with the appropriate More flag.
func (r *commandReader) settleStreamedType() (*TextStream, TextEnd, error) {
	st := r.typing
	r.pumpTyping()
	if tail := st.dec.flush(); tail != "" {
		st.stream.Append(tail)
	}
	raw := r.line.String()
	r.line.Reset()
	r.typeDeclined = false

	r.lines++
	if r.lines > maxCommandLines {
		return nil, TextEnd{}, r.fail(fmt.Errorf("%w: command output exceeds %d lines", errInvalidOutput, maxCommandLines))
	}
	ev, err := r.parse(raw)
	if err != nil {
		return nil, TextEnd{}, r.fail(fmt.Errorf("%w: %w", errInvalidOutput, err))
	}
	args, end, err := validateStreamedType(ev, st.stream.Written())
	if err != nil {
		return nil, TextEnd{}, r.fail(fmt.Errorf("%w: %w", errInvalidOutput, err))
	}
	r.typing = nil
	r.begunList[st.begunIdx].Args = bytes.Clone(args)
	r.calls = append(r.calls, Event{
		Kind: EventToolCall,
		ID:   st.id,
		Name: "type",
		Args: args,
	})
	r.checkFull()
	return st.stream, end, nil
}

func (r *commandReader) finishNormalLine(emitToSink bool) error {
	raw := r.line.String()
	r.line.Reset()
	r.typeDeclined = false

	r.lines++
	if r.lines > maxCommandLines {
		return r.fail(fmt.Errorf("%w: command output exceeds %d lines", errInvalidOutput, maxCommandLines))
	}
	ev, err := r.parse(raw)
	if err != nil {
		return r.fail(fmt.Errorf("%w: %w", errInvalidOutput, err))
	}
	if isNoiseEvent(ev) {
		return nil
	}
	if ev.Name == "" {
		return r.fail(fmt.Errorf("%w: parsed command missing name", errInvalidOutput))
	}
	if len(ev.Args) > 0 && !json.Valid(ev.Args) {
		return r.fail(fmt.Errorf("%w: invalid arguments for %q", errInvalidOutput, ev.Name))
	}
	if ev.Name == "yield" || ev.Name == "escalate" {
		if len(r.calls) == 0 {
			ev.Args = bytes.Clone(ev.Args)
			ev.MoreInBatch = false
			ev.Typing = nil
			if r.control == nil || (r.control.Name == "yield" && ev.Name == "escalate") {
				cp := ev
				r.control = &cp
			}
		}
		return nil
	}
	if ev.Kind != 0 && ev.Kind != EventToolCall {
		return r.fail(fmt.Errorf("%w: unexpected event kind for %q", errInvalidOutput, ev.Name))
	}
	r.control = nil
	ev.Kind = EventToolCall
	ev.ID = newCommandCallID()
	ev.Args = bytes.Clone(ev.Args)
	ev.rawLine = fastOriginalLine(ev.Name, ev.Args, raw)
	ev.Typing = nil
	ev.MoreInBatch = false
	r.calls = append(r.calls, ev)
	if emitToSink {
		r.markFirst()
		if r.sink != nil {
			sent := ev
			sent.Args = bytes.Clone(ev.Args)
			sent.MoreInBatch = true
			r.begunList = append(r.begunList, sent)
			r.sink.call(sent)
		}
	}
	r.stopped = isTerminalCommand(ev.Name)
	r.checkFull()
	return nil
}

// checkFull stops reading after the last command that one response may run.
// Nothing past it is parsed, so that no later command can start. The next look
// decides how to go on.
func (r *commandReader) checkFull() {
	if len(r.calls) == maxCommandBatch {
		r.stopped = true
	}
}

// ignore takes note of text after the reader has stopped.
func (r *commandReader) ignore(text string) {
	if strings.TrimSpace(text) != "" {
		r.cut = true
	}
}

// wasCut reports whether part of the response was dropped because it followed
// the last command that may run.
func (r *commandReader) wasCut() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cut
}

func (r *commandReader) resultSnapshot() []Event {
	if len(r.calls) > 0 {
		return cloneEvents(r.calls)
	}
	if r.control != nil {
		return cloneEvents([]Event{*r.control})
	}
	return nil
}

func cloneEvents(src []Event) []Event {
	out := make([]Event, len(src))
	for i, e := range src {
		e.Args = bytes.Clone(e.Args)
		out[i] = e
	}
	return out
}

func isNoiseEvent(e Event) bool {
	return e.Kind == 0 && e.Name == "" && len(e.Args) == 0 && e.Text == "" && e.ID == "" && e.Err == nil && e.Typing == nil
}

func isTerminalCommand(name string) bool {
	switch name {
	case "done", "reply", "monitor":
		return true
	}
	return false
}

func validateStreamedType(ev Event, written string) (json.RawMessage, TextEnd, error) {
	if ev.Kind != 0 && ev.Kind != EventToolCall {
		return nil, TextEnd{}, errors.New("unexpected event kind for type")
	}
	if ev.Name != "type" {
		return nil, TextEnd{}, fmt.Errorf("streamed type parsed as %q", ev.Name)
	}
	var p struct {
		Text   *string `json:"text"`
		Submit bool    `json:"submit"`
		Last   bool    `json:"last"`
	}
	if err := json.Unmarshal(ev.Args, &p); err != nil || p.Text == nil {
		return nil, TextEnd{}, errors.New("invalid type arguments")
	}
	if *p.Text != written {
		return nil, TextEnd{}, errors.New("streamed text does not match parsed type call")
	}
	return bytes.Clone(ev.Args), TextEnd{Submit: p.Submit, Last: p.Last}, nil
}

func marshalTypeArgs(text string) json.RawMessage {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		Text string `json:"text"`
	}{Text: text})
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// typeEscapeDecoder incrementally decodes plain type escapes (\\, \n, \t)
// while carrying incomplete escapes and multi-byte UTF-8 sequences across
// arbitrary chunk boundaries.
type typeEscapeDecoder struct {
	pendingEsc bool
	utf8Carry  []byte
}

func (d *typeEscapeDecoder) feed(src string) string {
	if src == "" {
		return ""
	}
	buf := make([]byte, len(d.utf8Carry), len(d.utf8Carry)+len(src)+1)
	copy(buf, d.utf8Carry)
	d.utf8Carry = d.utf8Carry[:0]

	for i := range len(src) {
		c := src[i]
		if d.pendingEsc {
			d.pendingEsc = false
			switch c {
			case 'n':
				buf = append(buf, '\n')
			case 't':
				buf = append(buf, '\t')
			case '\\':
				buf = append(buf, '\\')
			default:
				buf = append(buf, '\\', c)
			}
			continue
		}
		if c == '\\' {
			d.pendingEsc = true
			continue
		}
		buf = append(buf, c)
	}
	ready, carry := splitCompleteUTF8(buf)
	if len(carry) > 0 {
		d.utf8Carry = append(d.utf8Carry[:0], carry...)
	}
	return string(ready)
}

func (d *typeEscapeDecoder) flush() string {
	if !d.pendingEsc && len(d.utf8Carry) == 0 {
		return ""
	}
	buf := make([]byte, len(d.utf8Carry), len(d.utf8Carry)+1)
	copy(buf, d.utf8Carry)
	d.utf8Carry = d.utf8Carry[:0]
	if d.pendingEsc {
		d.pendingEsc = false
		buf = append(buf, '\\')
	}
	return string(buf)
}

func splitCompleteUTF8(b []byte) (ready, carry []byte) {
	n := len(b)
	if n == 0 {
		return nil, nil
	}
	start := max(0, n-3)
	for i := n - 1; i >= start; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i], b[i:]
			}
			return b, nil
		}
	}
	return b, nil
}
