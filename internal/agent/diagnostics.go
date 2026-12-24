package agent

import (
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"strings"

	"github.com/ribeck18/omadive/internal/accessibility"
	"github.com/ribeck18/omadive/internal/cdp"
	"github.com/ribeck18/omadive/internal/grounding"
)

// A process-local fingerprint ties repeated destinations together in timing
// logs without persisting URLs, account names, queries or control labels.
var diagnosticSeed = maphash.MakeSeed()

func actionArguments(a Action) string {
	switch a.Op {
	case "browser_new_window", "browser_navigate", "open_url":
		if a.URL == "" {
			return "blank"
		}
		return fmt.Sprintf("destination=%08x", uint32(maphash.String(diagnosticSeed, actionIdentity(a))))
	case "launch":
		return fmt.Sprintf("app=%08x", uint32(maphash.String(diagnosticSeed, a.App)))
	case "type", "browser_type":
		return fmt.Sprintf("bytes=%d submit=%t", len(a.Text), a.Submit || strings.HasSuffix(a.Text, "\n"))
	case "key":
		kind := "key"
		if switchesTab(a) {
			kind = "tab-switch"
		} else if switchesWindow(a) {
			kind = "window-switch"
		}
		if a.Count > 1 {
			kind += fmt.Sprintf(" count=%d", a.Count)
		}
		return kind
	case "click":
		if a.Label != "" {
			return fmt.Sprintf("label=%08x", uint32(maphash.String(diagnosticSeed, a.Label)))
		}
		if a.Icon != "" {
			return "icon"
		}
		return fmt.Sprintf("point count=%d", a.Count)
	case "scroll":
		at := "pointer"
		if a.X != nil && a.Y != nil {
			at = fmt.Sprintf("%.0f,%.0f", *a.X, *a.Y)
		}
		return fmt.Sprintf("dx=%d dy=%d at=%s", a.DX, a.DY, at)
	case "omarchy", "shell":
		return fmt.Sprintf("words=%d", len(strings.Fields(a.Command)))
	}
	return ""
}

// Never log arbitrary provider arguments, command output or raw error text.
func failureReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, errBrowserFocus), errors.Is(err, cdp.ErrNoFocusedTab):
		return "browser-focus"
	case errors.Is(err, cdp.ErrNoTab):
		return "missing-tab"
	case errors.Is(err, errCursorMiss):
		return "cursor-miss"
	case errors.Is(err, errCheckRejected):
		return "close-up-rejected"
	case errors.Is(err, errCheckFailed):
		return "close-up-unavailable"
	case errors.Is(err, errOutsideWindow):
		return "outside-window"
	case errors.Is(err, errTargetChanged), errors.Is(err, cdp.ErrLabelChanged):
		return "target-changed"
	case errors.Is(err, grounding.ErrNotFound), errors.Is(err, cdp.ErrLabelNotFound), errors.Is(err, accessibility.ErrNotFound):
		return "target-not-found"
	case errors.Is(err, grounding.ErrAmbiguous), errors.Is(err, cdp.ErrLabelAmbiguous), errors.Is(err, accessibility.ErrAmbiguous):
		return "ambiguous-target"
	case errors.Is(err, cdp.ErrLabelBlocked), errors.Is(err, accessibility.ErrBlocked):
		return "blocked-target"
	case errors.Is(err, grounding.ErrUnavailable), errors.Is(err, accessibility.ErrUnavailable):
		return "lookup-unavailable"
	case errors.Is(err, accessibility.ErrActivation):
		return "activation-uncertain"
	case errors.Is(err, errBatchFailed), errors.Is(err, errContextChanged):
		return "dependency-failed"
	case errors.Is(err, errRecheck):
		return "recheck"
	case errors.Is(err, errPreviousWindow):
		return "previous-window"
	default:
		return "execution-failed"
	}
}
