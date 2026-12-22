package cdp

import (
	"context"
	"net/url"
	"strings"
)

// DestinationTab selects an existing tab for a URL. Prefer a matching
// document over another page at the same origin, using a previous selection
// to break ties. A request for the site root preserves ongoing work there.
func (c *Client) DestinationTab(ctx context.Context, target, previous string) (*Tab, bool, error) {
	want, err := url.Parse(target)
	if err != nil || want.Host == "" {
		return nil, false, ErrNoTab
	}
	tabs, err := c.Tabs(ctx)
	if err != nil {
		return nil, false, err
	}
	var best *Tab
	bestScore := 0
	for i := range tabs {
		t := &tabs[i]
		u, err := url.Parse(t.URL)
		if err != nil || t.ID == "" || !strings.EqualFold(u.Host, want.Host) || u.Scheme != want.Scheme {
			continue
		}
		score := 1
		if samePage(want, u) {
			score += 2
		}
		if t.ID == previous {
			score++
		}
		if score > bestScore {
			best, bestScore = t, score
		}
	}
	if best == nil {
		return nil, false, ErrNoTab
	}
	root := (want.Path == "" || want.Path == "/") && want.RawQuery == "" && want.Fragment == ""
	return best, !root && bestScore < 3, nil
}

func samePage(a, b *url.URL) bool {
	path := func(u *url.URL) string {
		if u.Path == "" {
			return "/"
		}
		return u.EscapedPath()
	}
	return path(a) == path(b) && a.RawQuery == b.RawQuery && a.Fragment == b.Fragment
}
