package agent

import (
	"context"
	"regexp"
	"strings"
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
