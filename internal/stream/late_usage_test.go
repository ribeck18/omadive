package stream

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLateUsageKeepsLaneExitCause(t *testing.T) {
	for _, cause := range []string{"failed", "cancelled"} {
		t.Run(cause, func(t *testing.T) {
			r := newLaneRig(t)
			l := r.look(responseLink{})
			final := billedAs("r", "nonsense\n")
			if cause == "failed" {
				r.say(l.req.Stream, createdAs("r"), inProgressAs("r"), outputTextDelta("nonsense\n"))
			} else {
				l.cancel()
				final = strings.ReplaceAll(final, "completed", "incomplete")
			}
			res := receive(t, l.result)
			if res.out.timing.DrainCause != cause || res.out.timing.InputTokens != nil ||
				res.err == nil || (cause == "failed" && !errors.Is(res.err, errInvalidOutput)) {
				t.Fatalf("initial result: %+v", res)
			}
			r.say(l.req.Stream, final)
			m := receive(t, r.reports)
			checkBilled(t, m)
			r.w.lanes.close()
			if m.Outcome != "drained" || m.DrainCause != cause || len(r.reports) != 0 || r.http.Load() != 0 {
				t.Fatalf("late usage: %+v", m)
			}
			r.silent(l)
		})
	}
}

func TestIncompleteUsageSurvivesRejection(t *testing.T) {
	raw := `{"id":"r","status":"incomplete","service_tier":"fast","usage":{"input_tokens":92,"output_tokens":4,"input_tokens_details":{"cached_tokens":73,"cache_write_tokens":19}},"output":[]}`
	event := `{"type":"response.incomplete","response":` + raw + `}`
	check := func(t *testing.T, out responseOutput, err error) {
		t.Helper()
		if err == nil || len(out.calls) > 0 || out.link.id != "" {
			t.Fatalf("accepted rejected response: %+v", out)
		}
		m := out.timing
		if m.InputTokens == nil || *m.InputTokens != 92 || *m.OutputTokens != 4 || *m.CachedTokens != 73 ||
			*m.CacheWriteTokens != 19 || m.ServiceTier != "fast" || m.DrainCause != "" {
			t.Fatalf("lost usage: %+v (%v)", m, err)
		}
	}
	t.Run("sse", func(t *testing.T) {
		c := sseServer(t, func(send func(string), _ *http.Request) { send(event) })
		out, err := c.stream(t.Context(), c.request("", "none", nil), newCommandSink(wireCommandParser))
		check(t, out, err)
	})
	t.Run("json", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, raw) }))
		defer server.Close()
		c := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
		out, err := c.do(t.Context(), c.request("", "none", nil))
		check(t, out, err)
	})
	for _, mode := range []string{"lane", "single socket", "malformed output"} {
		t.Run(mode, func(t *testing.T) {
			r := newLaneRig(t)
			r.w.lanes.unsupported.Store(mode == "single socket")
			l := r.look(responseLink{})
			switch mode {
			case "single socket":
				r.send(event)
			case "malformed output":
				r.say(l.req.Stream, strings.Replace(strings.ReplaceAll(event, "incomplete", "completed"), "[]", `[{"type":"bad"}]`, 1))
			default:
				r.say(l.req.Stream, event)
			}
			res := receive(t, l.result)
			check(t, res.out, res.err)
			r.w.lanes.close()
			if !errors.Is(res.err, errInvalidOutput) || len(r.reports) != 0 || r.http.Load() != 0 {
				t.Fatalf("unexpected retry or duplicate report: %+v", res)
			}
		})
	}
}

// Nothing can report what a lost connection cost. The successful retry must
// not hide that.
func TestRetryReportsLostUsage(t *testing.T) {
	for _, mode := range []string{"lane", "single socket", "malformed end"} {
		t.Run(mode, func(t *testing.T) {
			r := newLaneRig(t)
			r.w.lanes.unsupported.Store(mode == "single socket")
			l := r.look(responseLink{})
			switch mode {
			case "single socket":
				r.send(createdAs("r"))
				r.conn.CloseNow()
			case "malformed end":
				r.say(l.req.Stream, createdAs("r"), `{"type":"response.completed","response":{"id":"r","status":1}}`)
			default:
				r.say(l.req.Stream, createdAs("r"))
				r.conn.CloseNow()
			}
			res := receive(t, l.result)
			if res.err != nil || res.out.timing.Transport != "http-fallback" {
				t.Fatalf("missing fallback: %+v", res)
			}
			m := receive(t, r.reports)
			if m.Outcome != "retry" || m.Transport != "websocket" || m.HasUsage() || m.DrainCause != "" {
				t.Fatalf("lost usage: %+v", m)
			}
			r.s.workers.Wait()
			r.w.lanes.close()
			if len(r.reports) != 0 {
				t.Fatalf("extra report: %+v", <-r.reports)
			}
		})
	}
}

func TestUnsentLookOwesNothing(t *testing.T) {
	r := newLaneRig(t)
	r.finish(r.look(responseLink{}), "first", "wait")
	c := r.w.lanes.current
	c.writing <- struct{}{} // another look is being sent
	l := r.launch(responseLink{}, "")
	for waiting := false; !waiting; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		waiting = slices.ContainsFunc(c.lanes, func(l *lane) bool { return l.call != nil })
		c.mu.Unlock()
	}
	l.cancel()
	if res := receive(t, l.result); res.out.timing.Transport != "skipped" || res.out.timing.DrainCause != "" {
		t.Fatalf("unsent look: %+v", res)
	}
	<-c.writing
	r.w.lanes.close()
	if len(r.reports) != 0 {
		t.Fatalf("extra report: %+v", <-r.reports)
	}
}

func TestLostPrefillIsReported(t *testing.T) {
	for _, single := range []bool{false, true} {
		r := newLaneRig(t)
		r.w.lanes.unsupported.Store(single)
		ch := wireDecision(t, r.w, decision{request: r.s.client.request("", "none", nil), prefill: true})
		created := createdAs("p")
		if req := r.nextLook(); req.Stream != "" {
			created = onLane(req.Stream, created)
		}
		r.send(created)
		r.conn.CloseNow()
		if res := receive(t, ch); res.err == nil {
			t.Fatal("prefill succeeded")
		}
		if m := receive(t, r.reports); m.Outcome != "prefill" || m.HasUsage() {
			t.Fatalf("lost prefill: %+v", m)
		}
		r.w.lanes.close()
		if len(r.reports) != 0 {
			t.Fatalf("extra report: %+v", <-r.reports)
		}
	}
}

func TestPrefillReportsMissingUsage(t *testing.T) {
	for _, single := range []bool{false, true} {
		for _, final := range []string{"completed", "incomplete", "malformed"} {
			t.Run(fmt.Sprintf("single=%t %s", single, final), func(t *testing.T) {
				r := newLaneRig(t)
				r.w.lanes.unsupported.Store(single)
				ch := wireDecision(t, r.w, decision{request: r.s.client.request("", "none", nil), prefill: true})
				end := strings.ReplaceAll(completedWith("p"), "completed", final)
				if final == "malformed" {
					end = `{"type":"response.completed","response":{"id":"p","status":1}}`
				}
				lane := r.nextLook().Stream
				for _, msg := range []string{createdAs("p"), end} {
					if !single {
						msg = onLane(lane, msg)
					}
					r.send(msg)
				}
				if res := receive(t, ch); (res.err == nil) != (final == "completed") {
					t.Fatalf("prefill: %+v", res)
				}
				if m := receive(t, r.reports); m.Outcome != "prefill" || m.Transport != "websocket" || m.HasUsage() {
					t.Fatalf("missing usage: %+v", m)
				}
				r.w.lanes.close()
				if len(r.reports) != 0 {
					t.Fatalf("extra report: %+v", <-r.reports)
				}
			})
		}
	}
}

func TestPrefillUsageWithoutNamedLanes(t *testing.T) {
	r := newLaneRig(t)
	r.w.lanes.unsupported.Store(true)
	ch := wireDecision(t, r.w, decision{request: r.s.client.request("", "none", nil), prefill: true})
	r.readResponse("response.create")
	r.send(`{"type":"response.completed","response":{"id":"p","status":"completed",` + billed + `,"output":[]}}`)
	if res := receive(t, ch); res.err != nil || res.out.link.id != "p" {
		t.Fatalf("prefill: %+v", res)
	}
	m := receive(t, r.reports)
	checkBilled(t, m)
	if m.Outcome != "prefill" || len(r.reports) != 0 {
		t.Fatalf("prefill report: %+v", m)
	}
}

func TestRetryUsagePreservesFirstAttempt(t *testing.T) {
	for _, mode := range []string{"inline", "delayed", "absent"} {
		t.Run(mode, func(t *testing.T) {
			r := newLaneRig(t)
			l := r.look(responseLink{})
			switch mode {
			case "inline":
				r.say(l.req.Stream, `{"type":"response.failed","response":{"error":{"code":"server_error"},`+billed+`}}`)
			case "delayed":
				// Malformed event, but a terminal report can still arrive.
				r.say(l.req.Stream, `{"type":"response.output_text.delta","output_index":"bad"}`)
			case "absent":
				r.say(l.req.Stream, `{"type":"response.failed","response":{"error":{"code":"server_error"}}}`)
			}
			res := receive(t, l.result)
			if res.err != nil || res.out.timing.Transport != "http-fallback" || r.http.Load() != 1 {
				t.Fatalf("missing fallback: %+v", res)
			}
			if mode != "absent" {
				m := receive(t, r.reports)
				if m.Outcome != "retry" || m.Transport != "websocket" {
					t.Fatalf("fallback report: %+v", m)
				}
				if mode == "delayed" {
					if m.DrainCause != "failed" || m.HasUsage() {
						t.Fatalf("initial report: %+v", m)
					}
					r.say(l.req.Stream, billedAs("r", "wait"))
					m = receive(t, r.reports)
					if m.Outcome != "drained" || m.DrainCause != "failed" {
						t.Fatalf("late report: %+v", m)
					}
				}
				checkBilled(t, m)
			}
			r.w.lanes.close()
			if len(r.reports) != 0 {
				t.Fatalf("extra report: %+v", <-r.reports)
			}
		})
	}
}
