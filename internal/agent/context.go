package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

// Cheatsheet renders the user's live Hyprland binds (whatever they have set,
// not Omarchy's defaults). Omadive's own binds and mouse binds are left out.
func Cheatsheet(binds []hypr.Bind) string {
	seen := map[string]bool{}
	var lines []string
	for _, b := range binds {
		if b.Mouse || b.Release || strings.HasPrefix(b.Description, "Omadive") {
			continue
		}
		key := strings.ToLower(b.Key)
		if strings.HasPrefix(key, "mouse") || strings.HasPrefix(key, "switch:") {
			continue
		}
		if b.Key == "" && b.Keycode == 0 {
			continue
		}
		desc := strings.TrimSpace(b.Description)
		if desc == "" {
			// Identify occupied chords without leaking executable arguments.
			desc = "Reserved shortcut (no description)"
		}
		combo := b.Combo()
		k := combo + "|" + desc
		if seen[k] {
			continue
		}
		seen[k] = true
		lines = append(lines, combo+" — "+desc)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// OmarchyCommand is one entry of `omarchy commands --json`.
type OmarchyCommand struct {
	Route        string   `json:"route"`
	Routes       []string `json:"routes"` // includes aliases and the filename route
	Group        string   `json:"group"`
	Summary      string   `json:"summary"`
	Args         string   `json:"args"`
	RequiresSudo bool     `json:"requires_sudo"`
	Hidden       bool     `json:"hidden"`
	Examples     []string `json:"examples"`
}

// Groups that are slow, destructive, interactive, or irrelevant to driving
// the desktop; they stay out of the prompt and are refused if requested.
var skipGroups = map[string]bool{
	"boot": true, "branch": true, "channel": true, "dev": true, "drive": true,
	"finalize": true, "hibernation": true, "kernel": true, "migrate": true,
	"reinstall": true, "refresh": true, "remove": true, "snapshot": true,
	"sudo": true, "update": true, "pkg": true, "windows": true, "agent": true,
	"openclaw": true, "hook": true, "setup": true, "install": true, "mise": true,
}

// Catalog holds the allowed Omarchy commands.
type Catalog struct {
	cmds    []OmarchyCommand
	routes  map[string]bool
	blocked map[string]bool
}

// Include hidden commands so their names can block fallback to an allowed
// parent. Only approved canonical routes enter the system prompt.
func LoadCatalog(ctx context.Context) (*Catalog, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "omarchy", "commands", "--all", "--json")
	cmd.Env = CommandEnv()
	out, err := cmd.Output()
	if err != nil {
		return &Catalog{}, fmt.Errorf("omarchy commands: %w", err)
	}
	return ParseCatalog(out)
}

func ParseCatalog(b []byte) (*Catalog, error) {
	var wrap struct {
		Commands []OmarchyCommand `json:"commands"`
	}
	if err := json.Unmarshal(b, &wrap); err != nil || len(wrap.Commands) == 0 {
		var list []OmarchyCommand
		if err2 := json.Unmarshal(b, &list); err2 != nil {
			if err == nil {
				err = err2
			}
			return &Catalog{}, err
		}
		wrap.Commands = list
	}
	c := &Catalog{routes: map[string]bool{}, blocked: map[string]bool{}}
	for _, cmd := range wrap.Commands {
		if cmd.Hidden || cmd.RequiresSudo || skipGroups[cmd.Group] {
			c.blocked[routeKey(cmd.Route)] = true
			for _, alias := range cmd.Routes {
				c.blocked[routeKey(alias)] = true
			}
			continue
		}
		if !strings.HasPrefix(cmd.Route, "omarchy ") {
			continue
		}
		c.cmds = append(c.cmds, cmd)
		c.routes[cmd.Route] = true
	}
	sort.Slice(c.cmds, func(i, j int) bool { return c.cmds[i].Route < c.cmds[j].Route })
	return c, nil
}

// Omarchy's fast dispatcher joins words with hyphens to find a binary. A
// denied subcommand must stay denied if any of those hyphens are typed.
func routeKey(route string) string { return strings.ReplaceAll(route, "-", " ") }

// Prompt renders a compact list for the system prompt.
func (c *Catalog) Prompt() string {
	if c == nil {
		return ""
	}
	var sb strings.Builder
	for _, cmd := range c.cmds {
		sb.WriteString(strings.TrimPrefix(cmd.Route, "omarchy "))
		if cmd.Args != "" && len(cmd.Args) < 90 {
			sb.WriteString(" " + cmd.Args)
		}
		if s := shortSummary(cmd.Summary); s != "" {
			sb.WriteString(" — " + s)
		}
		sb.WriteByte('\n')
	}
	return strings.TrimRight(sb.String(), "\n")
}

// FastPrompt renders a compact route list of allowed Omarchy commands with
// meaningful concise arguments, omitting verbose summaries and blocked aliases.
func (c *Catalog) FastPrompt() string {
	if c == nil || len(c.cmds) == 0 {
		return ""
	}
	var sb strings.Builder
	seen := make(map[string]bool, len(c.cmds))
	for _, cmd := range c.cmds {
		if c.blocked[routeKey(cmd.Route)] {
			continue
		}
		route := strings.TrimSpace(strings.TrimPrefix(cmd.Route, "omarchy "))
		if route == "" || strings.ContainsAny(route, "\r\n") || seen[route] {
			continue
		}
		seen[route] = true
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(route)
		if args := compactCatalogArgs(cmd.Args); args != "" {
			sb.WriteByte(' ')
			sb.WriteString(args)
		}
	}
	return sb.String()
}

func compactCatalogArgs(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	s = strings.Join(strings.Fields(s), " ")
	if s == "" || len(s) > 60 {
		return ""
	}
	return s
}

func shortSummary(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, ".;("); i > 0 {
		s = s[:i]
	}
	if len(s) > 80 {
		s = s[:80]
	}
	return strings.TrimSpace(s)
}

// Len is the number of allowed commands.
func (c *Catalog) Len() int { return len(c.cmds) }

// Resolve validates a command line like "omarchy theme set tokyo-night" (the
// leading "omarchy" is optional) and returns argv. The longest matching
// route must be in the catalog.
func (c *Catalog) Resolve(line string) ([]string, error) {
	args, err := splitArgs(line)
	if err != nil {
		return nil, err
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("empty omarchy command")
	}
	if args[0] != "omarchy" {
		args = append([]string{"omarchy"}, args...)
	}
	// One quoted argument containing spaces cannot name multiple words
	// of a child executable. Never use it to authorize a denied parent.
	end := len(args)
	for i, arg := range args {
		if strings.ContainsAny(arg, " \t\r\n") {
			end = i
			break
		}
	}
	for n := len(args); n >= 2; n-- {
		route := strings.Join(args[:n], " ")
		if c.blocked[routeKey(route)] {
			break
		}
		if n <= end && c.routes[route] {
			if route == "omarchy launch browser" {
				launch, err := browserLaunchArgs(args[n:])
				if err != nil {
					return nil, err
				}
				// Classic callers may execute a catalog entry directly.
				// Preserve valid flags, never forward a stray positional word.
				if launch.URL != "" {
					args = args[:n]
					if launch.privateBrowser {
						args = append(args, "--private")
					} else if launch.Op == "browser_new_window" {
						args = append(args, "--new-window")
					}
					args = append(args, launch.URL)
				}
			}
			return args, nil
		}
	}
	return nil, fmt.Errorf("not an allowed omarchy command: %q", line)
}

// splitArgs is a small shell-word splitter (quotes, backslashes). It rejects
// shell operators so a command can't smuggle a pipeline.
func splitArgs(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inWord := false
	var quote rune
	esc := false
	for _, r := range s {
		switch {
		case esc:
			cur.WriteRune(r)
			esc = false
		case r == '\\' && quote != '\'':
			esc = true
			inWord = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inWord = true
		case r == ' ' || r == '\t' || r == '\n':
			if inWord {
				args = append(args, cur.String())
				cur.Reset()
				inWord = false
			}
		case strings.ContainsRune(";|&`$<>", r):
			return nil, fmt.Errorf("shell operator %q not allowed", r)
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote")
	}
	if inWord {
		args = append(args, cur.String())
	}
	return args, nil
}
