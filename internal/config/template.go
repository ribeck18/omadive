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

// Keep the provider explicit in new files so upgrades never implicitly
// switch where audio is sent. Other default settings are commented out.

const header = `# Omadive settings.
#
# To change a setting, remove any leading "# " and edit its value.
# Keep provider explicit. Older files without a provider use OpenRouter.
# Other commented settings follow Omadive's defaults as they improve.
#
# Apply changes with:  omadive quit && omadive start
# (desktop preferences, window workspace, pill, cursor and gate settings also apply with: omadive config-reload)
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
	{"provider", "Agent", `"gemini" or "openai" for direct audio and screen streaming, "openrouter" for separate speech recognition and screenshot turns.`},
	{"max_steps", "Agent", "Maximum desktop actions per direct request or screenshot turns per OpenRouter request."},
	{"gemini_api_key", "Direct streaming", "Prefer GEMINI_API_KEY or the keyring via omadive setup."},
	{"openai_api_key", "Direct streaming", "Prefer OPENAI_API_KEY or the keyring via omadive setup."},
	{"gemini_model", "Direct streaming", "Gemini Live model ID."},
	{"openai_model", "Direct streaming", "OpenAI Realtime model ID."},
	{"always_live", "Direct streaming", "Continuously send microphone audio and screen updates to the selected provider.\nLeave off to start a session only when triggered."},
	{"follow_up_seconds", "Direct streaming", "Seconds to keep a triggered session open for follow-up requests. 0 disables follow-ups."},
	{"stream_fps_max", "Direct streaming", "Maximum JPEG frames per second when the desktop changes (0.001 to 30). Gemini Live caps video at 1 FPS."},
	{"stream_fps_idle", "Direct streaming", "Heartbeat frames per second on a static desktop (0.001 to stream_fps_max). 0 disables heartbeats."},
	{"fast_cursor", "Direct streaming", "Move and click immediately while the companion animates independently."},
	{"desktop_context", "Direct streaming", "Optional preferences sent to the model, such as your usual webmail service or editor. Omit credentials."},
	{"voice_reply", "Direct streaming", "Play spoken model responses. With playback off, Gemini still generates audio and Omadive uses its transcript."},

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
	{"provider_sort", "OpenRouter", `OpenRouter provider routing: "latency", "throughput", "price", or "" for OpenRouter's choice.`},
	{"provider_order", "OpenRouter", `Providers tried first (OpenRouter slugs, e.g. "amazon-bedrock", "google-vertex", "anthropic"); others are
still used as fallbacks. [] = each model sticks to the first provider that serves it (saved in
~/.local/state/omadive/providers.json; delete that file to choose again), so the prompt cache stays warm.`},
	{"live_loop", "OpenRouter", "Act while you are still talking: live transcripts and screen frames feed a continuous model loop.\nfalse = the classic listen, then screenshot-and-act turns."},

	{"stt_provider", "Voice", `OpenRouter speech recognition uses "local" (on-device Parakeet via sherpa-onnx) or "deepgram" (cloud streaming WebSocket).`},
	{"deepgram_api_key", "Voice", `Deepgram API key (when stt_provider = "deepgram"). Prefer DEEPGRAM_API_KEY or the keyring.`},
	{"deepgram_model", "Voice", `Deepgram streaming model (e.g. "nova-3", "nova-2").`},
	{"deepgram_language", "Voice", `Deepgram language code: "en", "multi" (multilingual), etc.`},
	{"deepgram_keyterms", "Voice", `Extra words or names boosted on Deepgram nova-3 (e.g. ["Omadive", "Omarchy", "Hyprland", "git"]). Note: Deepgram charges a small add-on fee when keyterms are non-empty.`},
	{"wake_word", "Voice", "Wake word."},
	{"wake_enabled", "Voice", `Listen for the wake word ("Omadive, ...", said oma-dive).`},
	{"mic_device", "Voice", `Microphone (a PipeWire node name, see "pw-record --list-targets"). "" = default.`},
	{"asr_threads", "Voice", "CPU threads for speech recognition."},
	{"models_dir", "Voice", "Where the speech models live."},

	{"always_on", "Always-on", "For OpenRouter, listen to everything, no wake word or key needed. Each phrase is judged by the gate model before commands run."},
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

// render writes settings with the chosen provider and non-default values active.
// When appending to older files, all additions are comments.
func render(sb *strings.Builder, list []setting, c Config, appendOnly bool) {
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
		if s.key == "provider" && appendOnly {
			sb.WriteString(`# provider = "openrouter"` + "\n")
		} else if s.key == "provider" || !reflect.DeepEqual(cur[s.key], def[s.key]) {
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
	render(&sb, settings, c, false)
	return sb.String()
}

// Update is for setup and CLI changes to scalar settings. Preserve existing
// comments, omitted defaults and unknown keys instead of replacing the file.
func Update(c Config) error {
	if err := c.validate(); err != nil {
		return err
	}
	p := Path()
	if _, err := os.Stat(p); os.IsNotExist(err) {
		return Save(c)
	}
	if _, err := Sync(); err != nil {
		return err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	text := string(b)
	old, err := decode(text)
	if err != nil || reflect.DeepEqual(old, c) {
		return err
	}
	before, after := fieldValues(old), fieldValues(c)
	for _, s := range settings {
		if !reflect.DeepEqual(before[s.key], after[s.key]) {
			text = setScalar(text, s.key, after[s.key])
		}
	}
	// Refuse unusual syntax (e.g. a changed multiline value) if the edit
	// wouldn't produce exactly the requested settings.
	check, err := decode(text)
	if err != nil || !reflect.DeepEqual(check, c) {
		return fmt.Errorf("could not safely update %s, please edit it directly", p)
	}
	return writeAtomic(p, []byte(text))
}

// Match single-line TOML strings (which may contain '#') or bare scalars.
// Leave any inline comment in place. A commented placeholder can be activated
// only if the file has no active assignment.
func setScalar(text, key string, value any) string {
	// Omadive settings are top-level. Newly added commented defaults at
	// the end of the file may fall inside a user's custom TOML table.
	top := text
	if loc := tableLine.FindStringIndex(text); loc != nil {
		top = text[:loc[0]]
	}
	keyPattern := `(?:` + key + `|"` + key + `"|'` + key + `')[ \t]*=[ \t]*`
	const scalar = `(?:"(?:[^"\\\r\n]|\\.)*"|'[^'\r\n]*'|[a-zA-Z0-9_+.-]+)`
	newLine := line(key, value)
	for _, prefix := range []string{"", "#[ \t]*"} {
		re := regexp.MustCompile(`(?m)^[ \t]*(` + prefix + keyPattern + scalar + `)[ \t]*(?:#[^\n]*)?\r?$`)
		if m := re.FindStringSubmatchIndex(top); m != nil {
			return text[:m[2]] + newLine + text[m[3]:]
		}
	}
	return newLine + "\n" + text
}

var (
	tableLine = regexp.MustCompile(`(?m)^[ \t]*\[`)
	keyLine   = regexp.MustCompile(`(?m)^[ \t]*#?[ \t]*["']?([a-z_]+)["']?[ \t]*=`)
)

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
	c, err := decode(text)
	if err != nil {
		return "", fmt.Errorf("%s: %w", p, err)
	}
	if strings.HasPrefix(text, legacyHeader) {
		if err := writeAtomic(p+".bak", b); err != nil {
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
	render(&sb, add, Default(), true)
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
	tmp, err := os.CreateTemp(filepath.Dir(p), ".config-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(b)
	closeErr := tmp.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), p)
}
