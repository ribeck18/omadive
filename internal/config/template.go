package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// The config file is a documented template: every setting is listed with
// its default, commented out. Only lines the user uncomments override the
// built-in defaults, so improved defaults reach everyone who hasn't chosen
// otherwise. Settings added in later versions are appended, commented out.

const header = `# Omadive settings.
#
# Every setting is listed with its default value, commented out. To change
# one, remove the leading "# " and edit the value. Lines you leave commented
# follow Omadive's defaults, including improved defaults in future versions.
#
# Apply changes with:  omadive quit && omadive start
# (window workspace, pill, cursor and always-on gate settings also apply with: omadive config-reload)
`

// legacyHeader starts files written by Omadive 0.1.0's setup, which pinned every
// default. Those files are regenerated once as a template.
const legacyHeader = "# Omadive configuration. See `omadive help config`."

type setting struct {
	key     string
	section string
	doc     string
}

// settings lists every config key in file order. TestSettingsCoverConfig
// keeps it in step with the Config struct.
var settings = []setting{
	{"api_key", "OpenRouter", "OpenRouter API key. Prefer `omadive setup` (keyring) or OPENROUTER_API_KEY."},
	{"base_url", "OpenRouter", "API endpoint."},
	{"model", "OpenRouter", `Fast model: does most of the work. It must take images, and speed matters more than
smarts here: every step waits on it. Good picks (OpenRouter ids):
  "meta/muse-ember"                Meta Muse Ember
  "deepseek/deepseek-v4.1-flash"   DeepSeek V4.1 Flash
  "anthropic/claude-haiku-5.5"     Claude Haiku 5.5 (default)`},
	{"deep_model", "OpenRouter", "Stronger model the agent escalates to when stuck."},
	{"reasoning", "OpenRouter", "Thinking for the fast model: none | low | medium | high. none is fastest."},
	{"deep_reasoning", "OpenRouter", "Thinking for the deep model: low | medium | high."},
	{"max_steps", "OpenRouter", "Most screenshot-and-act turns per request."},
	{"provider_sort", "OpenRouter", `OpenRouter provider routing: "latency", "throughput", "price", or "" for OpenRouter's choice.`},
	{"provider_order", "OpenRouter", `Providers tried first (OpenRouter slugs, e.g. "amazon-bedrock", "google-vertex", "anthropic"); others are
still used as fallbacks. [] = each model sticks to the first provider that serves it (saved in
~/.local/state/omadive/providers.json; delete that file to choose again), so the prompt cache stays warm.`},
	{"live_loop", "OpenRouter", "Act while you are still talking: live transcripts and screen frames feed a continuous model loop.\nfalse = the classic listen, then screenshot-and-act turns."},

	{"stt_provider", "Voice", `Speech-to-text backend: "local" (on-device Parakeet via sherpa-onnx) or "deepgram" (cloud streaming WebSocket).`},
	{"deepgram_api_key", "Voice", `Deepgram API key (when stt_provider = "deepgram"). Prefer DEEPGRAM_API_KEY or the keyring.`},
	{"deepgram_model", "Voice", `Deepgram streaming model (e.g. "nova-3", "nova-2").`},
	{"deepgram_language", "Voice", `Deepgram language code: "en", "multi" (multilingual), etc.`},
	{"deepgram_keyterms", "Voice", `Extra words or names boosted on Deepgram nova-3 (e.g. ["Omadive", "Omarchy", "Hyprland", "git"]). Note: Deepgram charges a small add-on fee when keyterms are non-empty.`},
	{"wake_word", "Voice", "Wake word."},
	{"wake_enabled", "Voice", `Listen for the wake word ("Omadive, ...", said oma-dive).`},
	{"mic_device", "Voice", `Microphone (a PipeWire node name, see "pw-record --list-targets"). "" = default.`},
	{"asr_threads", "Voice", "CPU threads for speech recognition."},
	{"models_dir", "Voice", "Where the speech models live."},

	{"always_on", "Always-on", "Listen to everything, no wake word or key needed. Each phrase is judged by the gate model first; only commands run."},
	{"gate_model", "Always-on", "OpenRouter decision model that judges whether a phrase is a command."},
	{"gate_threshold", "Always-on", "Command probability (0 to 1) needed to act. Lower it if Omadive misses commands; raise it if it reacts to chatter."},

	{"screenshot_width", "Screen", "Screenshots are scaled to fit this size before going to the model."},
	{"screenshot_height", "Screen", ""},
	{"screenshot_quality", "Screen", "JPEG quality (1 to 100)."},

	{"cdp_port", "Browser", "Chrome DevTools port. Start Chromium with --remote-debugging-port=<this> for faster browser control."},

	{"window_workspace", "Windows", `Where Omadive opens new windows: "current" for the active workspace or "new" for the next empty workspace. Already open apps and browser tabs can still be reused.`},

	{"bind_push_to_talk", "Keybinds", `Hold to talk. Registered with Hyprland while Omadive runs; your Hyprland config is never edited. "" = no bind.`},
	{"bind_stop", "Keybinds", "Stop the current task."},
	{"bind_command_bar", "Keybinds", "Open the typed command bar."},
	{"command_bar_command", "Keybinds", "What the command-bar bind runs."},

	{"stop_on_mouse_move", "Drive mode", "Moving, clicking or scrolling your mouse or touchpad stops Omadive immediately."},
	{"cursor_glide_ms", "Drive mode", "How long the pointer glides on long moves, in ms. 0 = jump instantly (fastest)."},
	{"hide_cursor", "Drive mode", "Hide the real cursor while Omadive drives; the companion's pointer stands in for it."},

	{"pill_enabled", "Pill", "Show the floating companion (and its cursor while Omadive drives)."},
	{"character", "Pill", `How the companion looks. Each one turns into a matching pointer while Omadive drives.
Options: "pill" | "raindrop" | "octagon" | "dots"`},
	{"palette", "Pill", `The companion's colors.
Options: "aurora" (teal) | "iris" (violet) | "signal" (blue) | "ember" (orange)
         "bloom" (pink) | "moss" (green) | "mono" (silver)`},
	{"pill_position", "Pill", "bottom-center | bottom-left | bottom-right | top-center | top-left | top-right"},
}

// fieldValues maps toml keys to the field values of c.
func fieldValues(c Config) map[string]any {
	out := map[string]any{}
	v := reflect.ValueOf(c)
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		key := strings.Split(t.Field(i).Tag.Get("toml"), ",")[0]
		if key != "" && key != "-" {
			out[key] = v.Field(i).Interface()
		}
	}
	return out
}

// line renders `key = value` in TOML.
func line(key string, value any) string {
	var b bytes.Buffer
	_ = toml.NewEncoder(&b).Encode(map[string]any{key: value})
	return strings.TrimSpace(b.String())
}

// render writes the settings, active (uncommented) where c differs from the
// defaults and commented out elsewhere.
func render(sb *strings.Builder, list []setting, c Config) {
	def, cur := fieldValues(Default()), fieldValues(c)
	section := ""
	for _, s := range list {
		if s.section != section {
			section = s.section
			fmt.Fprintf(sb, "\n# ---- %s ----\n", section)
		}
		if s.doc != "" {
			for _, l := range strings.Split(s.doc, "\n") {
				sb.WriteString("# " + l + "\n")
			}
		}
		if !reflect.DeepEqual(cur[s.key], def[s.key]) {
			sb.WriteString(line(s.key, cur[s.key]) + "\n")
		} else if s.key == "api_key" {
			sb.WriteString(`# api_key = "sk-or-..."` + "\n")
		} else {
			sb.WriteString("# " + line(s.key, def[s.key]) + "\n")
		}
	}
}

// Template is a complete config file for c.
func Template(c Config) string {
	var sb strings.Builder
	sb.WriteString(header)
	render(&sb, settings, c)
	return sb.String()
}

var keyLine = regexp.MustCompile(`(?m)^[ \t]*#?[ \t]*([a-z_]+)[ \t]*=`)

// missing returns the settings that appear nowhere in the file text, active
// or commented.
func missing(text string) []setting {
	present := map[string]bool{}
	for _, m := range keyLine.FindAllStringSubmatch(text, -1) {
		present[m[1]] = true
	}
	var out []setting
	for _, s := range settings {
		if !present[s.key] {
			out = append(out, s)
		}
	}
	return out
}

// Sync brings the config file up to date and reports what it did ("" when
// nothing changed):
//   - no file: write the template;
//   - a file generated by Omadive 0.1.0: rewrite it as a template, keeping every
//     value that differs from the defaults (the old file is kept as .bak);
//   - otherwise: append settings the file doesn't mention, commented out.
//
// The user's own lines are never edited.
func Sync() (string, error) {
	p := Path()
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return "wrote " + p, Save(Default())
	}
	if err != nil {
		return "", err
	}
	text := string(b)
	if strings.HasPrefix(text, legacyHeader) {
		c, err := Load()
		if err != nil {
			return "", fmt.Errorf("%s: %w", p, err)
		}
		if err := os.WriteFile(p+".bak", b, 0o600); err != nil {
			return "", err
		}
		if err := Save(c); err != nil {
			return "", err
		}
		return fmt.Sprintf("rewrote %s as a documented template (your values kept; old file saved as %s.bak)", p, filepath.Base(p)), nil
	}
	add := missing(text)
	if len(add) == 0 {
		return "", nil
	}
	var sb strings.Builder
	sb.WriteString(text)
	if !strings.HasSuffix(text, "\n") {
		sb.WriteString("\n")
	}
	sb.WriteString("\n# ==== Added by an Omadive update (defaults shown, commented out) ====\n")
	render(&sb, add, Default())
	if err := writeAtomic(p, []byte(sb.String())); err != nil {
		return "", err
	}
	keys := make([]string, len(add))
	for i, s := range add {
		keys[i] = s.key
	}
	return fmt.Sprintf("added new settings to %s: %s", p, strings.Join(keys, ", ")), nil
}

func writeAtomic(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
