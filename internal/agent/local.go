package agent

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/ribeck18/omadive/internal/stream"
)

// Local fast paths: simple requests handled without a model call ($0, ~instant).

var (
	reOpen   = regexp.MustCompile(`(?i)^(?:please\s+)?(?:open|launch|start|run|bring up|switch to|show me)\s+(?:up\s+)?(?:the\s+|my\s+)?(.+?)(?:\s+app(?:lication)?)?[.!?]*$`)
	reGoTo   = regexp.MustCompile(`(?i)^(?:please\s+)?(?:go to|open(?:\s+up)?|visit|navigate to|pull up)\s+(?:the\s+)?([a-z0-9][a-z0-9.-]*\.(?:com|org|net|io|dev|app|ai|co|tv|gg|me|edu|gov|us|uk|ca|de|so|sh|xyz|news)(?:/\S*)?)[.!?]*$`)
	reStop   = regexp.MustCompile(`(?i)^(?:stop|cancel|never ?mind|nevermind|abort|forget it)[.!?]*$`)
	reSpoken = regexp.MustCompile(`(?i)\s+dot\s+`)
	reSite   = regexp.MustCompile(`(?i)^(?:please\s+)?(?:go to|open(?:\s+up)?|pull up|bring up)\s+(?:my\s+)?(youtube|gmail|github|google|reddit|netflix|twitter|x|amazon|wikipedia|chatgpt|claude|spotify web|hacker news)[.!?]*$`)
)

var knownSites = map[string]string{
	"youtube": "youtube.com", "gmail": "mail.google.com", "github": "github.com", "google": "google.com",
	"reddit": "reddit.com", "netflix": "netflix.com", "twitter": "x.com", "x": "x.com", "amazon": "amazon.com",
	"wikipedia": "wikipedia.org", "chatgpt": "chatgpt.com", "claude": "claude.ai", "spotify web": "open.spotify.com",
	"hacker news": "news.ycombinator.com",
}

// compoundDestinations are named places that begin with another openable name,
// so "Open YouTube" heard mid-sentence may still turn into "Open YouTube Music".
var compoundDestinations = []string{
	"youtube music", "youtube tv", "google docs", "google sheets", "google slides", "google drive",
	"google maps", "google calendar", "google photos", "google meet", "amazon music", "amazon prime",
}

// openName is the app or site a spoken open names, if it does not give a URL.
func openName(text string) string {
	t := strings.Trim(strings.TrimSpace(text), " ,")
	if reGoTo.MatchString(reSpoken.ReplaceAllString(t, ".")) {
		return ""
	}
	for _, re := range []*regexp.Regexp{reOpen, reSite} {
		if m := re.FindStringSubmatch(t); m != nil {
			return m[1]
		}
	}
	return ""
}

// growsBeyond reports whether a longer installed app or compound destination
// starts with exactly these words.
func growsBeyond(name string, apps []App) bool {
	words := strings.Fields(name)
	if len(words) == 0 {
		return false
	}
	longer := func(candidate string) bool {
		c := strings.Fields(candidate)
		if len(c) <= len(words) {
			return false
		}
		for i, w := range words {
			if normalize(c[i]) != normalize(w) {
				return false
			}
		}
		return true
	}
	for _, d := range compoundDestinations {
		if longer(d) {
			return true
		}
	}
	for _, a := range apps {
		if longer(a.Name) {
			return true
		}
	}
	return false
}

// LocalKind says what a local match does.
type LocalKind int

const (
	LocalNone LocalKind = iota
	LocalStop
	LocalAction
)

// IsStop is an exact local takeback, independent of any command routing.
func IsStop(text string) bool {
	return reStop.MatchString(strings.TrimSpace(text))
}

// MatchLocal returns an action for requests that need no model. Installed
// apps win over website names ("open spotify" opens the app when installed).
func MatchLocal(text string, apps []App) (LocalKind, Action) {
	t := strings.TrimSpace(text)
	t = strings.Trim(t, " ,")
	if t == "" {
		return LocalNone, Action{}
	}
	if reStop.MatchString(t) {
		return LocalStop, Action{}
	}
	spoken := reSpoken.ReplaceAllString(t, ".")
	if m := reGoTo.FindStringSubmatch(spoken); m != nil {
		return LocalAction, Action{Op: "open_url", URL: strings.ToLower(m[1])}
	}
	if m := reOpen.FindStringSubmatch(t); m != nil {
		name := strings.TrimSpace(m[1])
		if app, score := FindApp(apps, name); score >= 0.95 {
			return LocalAction, Action{Op: "launch", App: app.Name}
		}
	}
	if m := reSite.FindStringSubmatch(t); m != nil {
		if host, ok := knownSites[strings.ToLower(m[1])]; ok {
			return LocalAction, Action{Op: "open_url", URL: host}
		}
	}
	return LocalNone, Action{}
}

// LocalFastCommand turns exact local open matches ("open Spotify",
// "go to github.com") into a final validated stream tool call event.
func LocalFastCommand(text string, apps []App) (stream.Event, bool) {
	kind, act := MatchLocal(text, apps)
	if kind != LocalAction {
		return stream.Event{}, false
	}
	var name string
	var payload any
	switch act.Op {
	case "launch":
		name = "launch"
		payload = struct {
			App  string `json:"app"`
			Last bool   `json:"last"`
		}{App: act.App, Last: true}
	case "open_url":
		name = "open_url"
		payload = struct {
			URL  string `json:"url"`
			Last bool   `json:"last"`
		}{URL: localURLWithOriginalCase(text, act.URL), Last: true}
	default:
		return stream.Event{}, false
	}
	args, err := json.Marshal(payload)
	if err != nil {
		return stream.Event{}, false
	}
	if _, err := ParseStreamTool(name, args); err != nil {
		return stream.Event{}, false
	}
	// Only live speech waits on Prefix. Once the words are final, or typed,
	// the match stands.
	return stream.Event{Kind: stream.EventToolCall, Name: name, Args: args, Prefix: growsBeyond(openName(text), apps)}, true
}

// localURLWithOriginalCase lowercases only the matched host while keeping any
// case-sensitive path, query, or fragment suffix intact.
func localURLWithOriginalCase(text, matched string) string {
	t := strings.Trim(strings.TrimSpace(text), " ,")
	spoken := reSpoken.ReplaceAllString(t, ".")
	m := reGoTo.FindStringSubmatch(spoken)
	if m == nil {
		return matched
	}
	raw := m[1]
	if i := strings.IndexAny(raw, "/?#"); i >= 0 {
		return strings.ToLower(raw[:i]) + raw[i:]
	}
	return strings.ToLower(raw)
}

// RunLocal executes a local action. It needs no screenshot.
func (a *Agent) RunLocal(ctx context.Context, task string, act Action) (Result, error) {
	a.emit(Event{Kind: "state", State: "acting", Step: 1})
	a.emit(Event{Kind: "action", Op: act.Op, Summary: act.Summary()})
	d := newDesktopRequest(ctx)
	defer d.cancel()
	out, err := d.execClassic(ctx, a, act, nil, task, 0)
	if err != nil && a.LLM != nil && ctx.Err() == nil {
		return a.Run(ctx, task, nil)
	}
	res := Result{Steps: 1, Done: err == nil}
	a.mu.Lock()
	a.lastTask, a.lastSay = task, out
	a.mu.Unlock()
	return res, err
}
