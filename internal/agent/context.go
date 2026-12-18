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
		if strings.HasPrefix(strings.ToLower(b.Key), "mouse") {
			continue
		}
		desc := strings.TrimSpace(b.Description)
		if desc == "" {
			continue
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
	cmds   []OmarchyCommand
	routes map[string]bool
}

// LoadCatalog runs `omarchy commands --json` (≈150 ms; done once at startup).
func LoadCatalog(ctx context.Context) (*Catalog, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "omarchy", "commands", "--json").Output()
	if err != nil {
		return &Catalog{routes: map[string]bool{}}, fmt.Errorf("omarchy commands: %w", err)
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
			return &Catalog{routes: map[string]bool{}}, err
		}
		wrap.Commands = list
	}
	c := &Catalog{routes: map[string]bool{}}
	for _, cmd := range wrap.Commands {
		if cmd.Hidden || cmd.RequiresSudo || skipGroups[cmd.Group] || !strings.HasPrefix(cmd.Route, "omarchy ") {
			continue
		}
		c.cmds = append(c.cmds, cmd)
		c.routes[cmd.Route] = true
	}
	sort.Slice(c.cmds, func(i, j int) bool { return c.cmds[i].Route < c.cmds[j].Route })
	return c, nil
}

// Prompt renders a compact list for the system prompt.
func (c *Catalog) Prompt() string {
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
	for n := len(args); n >= 2; n-- {
		if c.routes[strings.Join(args[:n], " ")] {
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
