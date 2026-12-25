package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/stream"
)

// errAlreadyTyped means a streamed text turned out to repeat an earlier one.
// Nothing was typed.
var errAlreadyTyped = errors.New("this text was already typed during this request")

// Long chunks are typed in pieces, so a change of window is noticed early
// and an interruption leaves little doubt about what was typed.
const typePiece = 64

// typeStream types a text while the model is still writing it. Texts in done
// were already typed for this request. As long as the new one could be a
// repeat of any of them, it is held back.
func (r *streamRun) typeStream(ctx context.Context, s *stream.TextStream, done []string, stop *stopHold) (typed string, end stream.TextEnd, err error) {
	return r.typeStreamBatch(ctx, s, done, stop, nil)
}

func (r *streamRun) typeStreamBatch(ctx context.Context, s *stream.TextStream, done []string, stop *stopHold, batch *streamBatch) (typed string, end stream.TextEnd, err error) {
	// No window is a valid state too, e.g. a launcher on an empty workspace.
	home, err := r.pointWindow()
	if err == nil && batch != nil && !batch.windowSet && r.FocusedWindow != nil {
		batch.window, batch.windowSet = home, true
	}
	var all strings.Builder // normalized text so far
	var sent int            // bytes of it already typed
	stopped := func(cause error) error {
		n := len([]rune(typed))
		if n == 0 {
			return fmt.Errorf("typing stopped before the first character: %w", cause)
		}
		tail := []rune(typed)[max(0, n-40):]
		return fmt.Errorf("typing stopped after about %d characters, ending in %q. Check the screen and continue from there without repeating them: %w", n, string(tail), cause)
	}
	flush := func() error {
		for rest := []rune(all.String()[sent:]); len(rest) > 0; {
			if err := context.Cause(ctx); err != nil {
				return stopped(err)
			}
			// The caption can become "stop" in the middle of a long line.
			// Recheck focus after a hold before delivering the next piece.
			if stop.held() {
				if err := stop.wait(ctx); err != nil {
					return stopped(err)
				}
			}
			if now, _ := r.window(); !sameWindow(home, now) {
				return stopped(errors.New("another window took the focus"))
			}
			piece := string(rest[:min(typePiece, len(rest))])
			if err := r.Hands.TypeText(ctx, piece); err != nil {
				return stopped(err)
			}
			sent += len(piece)
			typed = all.String()[:sent]
			rest = rest[len([]rune(piece)):]
		}
		return nil
	}
	var cr bool // the previous chunk ended in \r, which may be half of \r\n
	for {
		chunk, last, err := s.Next(ctx)
		if err != nil {
			return typed, end, stopped(err)
		}
		if last != nil {
			end = *last
			break
		}
		if cr {
			chunk = "\r" + chunk
		}
		if cr = strings.HasSuffix(chunk, "\r"); cr {
			chunk = chunk[:len(chunk)-1]
		}
		all.WriteString(strings.ReplaceAll(strings.ReplaceAll(chunk, "\r\n", "\n"), "\r", "\n"))
		if sent == 0 && slices.ContainsFunc(done, func(d string) bool { return strings.HasPrefix(d, all.String()) }) {
			continue
		}
		if err := flush(); err != nil {
			return typed, end, err
		}
	}
	if end.Err != nil {
		// An unfinished text can't be told from a repeat. Leave it held.
		return typed, end, stopped(end.Err)
	}
	if cr || end.Submit && !strings.HasSuffix(all.String(), "\n") {
		all.WriteString("\n")
	}
	if sent == 0 && all.Len() > 0 && slices.Contains(done, all.String()) {
		return "", end, errAlreadyTyped
	}
	err = flush()
	return typed, end, err
}

func sameWindow(a, b *hypr.Window) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Address == b.Address && a.PID == b.PID
}
