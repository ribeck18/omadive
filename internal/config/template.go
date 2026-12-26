package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Keep provider and stt_provider explicit in new files so upgrades never
// implicitly switch where audio is sent. Other default settings are commented out.

const header = `# Omadive settings.
#
# To change a setting, remove any leading "# " and edit its value.
# Keep provider and stt_provider explicit. Older files without them use
# OpenRouter with local Parakeet STT so upgrades never start sending audio to
# a new service. Other commented settings follow Omadive's defaults as they improve.
#
# Apply changes with:  omadive quit && omadive start
# (desktop preferences, window workspace, pill, cursor, pointer_speed and openai_fast_mode settings also apply with: omadive config-reload)
`

// legacyHeader starts files written by Omadive 0.1.0's setup, which pinned every
// default. Those files are regenerated once as a template.
const legacyHeader = "# Omadive configuration. See `omadive help config`."

// generatedHeader starts every template Omadive has written.
// oldHeader starts the ones from before direct streaming, whose comments
// describe settings and defaults that have since changed.
const (
	generatedHeader = "# Omadive settings.\n"
	oldHeader       = generatedHeader + "#\n# Every setting is listed with its default value"
)

// retired lists settings that earlier versions wrote and nothing reads now.
// When you remove a setting, add its key here so Sync clears it out.
var retired = []string{
	"wake_word", "wake_enabled", "gate_model", "gate_threshold",
	"bind_push_to_talk", "follow_up_seconds", "voice_reply",
	"gemini_api_key", "gemini_model", "pill_color",
}

type setting struct {
	key     string
	section string
	doc     string
}

// settings lists every config key in file order. TestSettingsCoverConfig
// keeps it in step with the Config struct.
var settings = []setting{
	{"provider", "Agent", `"openai" (OpenAI transcription + Responses) or "openrouter" (OpenRouter models + Inworld realtime STT by default, or local Parakeet / Deepgram). Both run on the live fast loop.`},
	{"max_steps", "Agent", "Maximum actions per request. 0 allows unlimited steps."},
	{"openai_api_key", "Direct streaming", "Prefer OPENAI_API_KEY or the keyring via omadive setup."},
	{"openai_model", "Direct streaming", "OpenAI Responses model for desktop actions. Audio goes to transcription only."},
	{"openai_fast_mode", "Direct streaming", "Paid tier only: set true to request OpenAI Fast processing for desktop decisions (off by default).\nReloadable with omadive config-reload. False keeps the OpenAI project's default tier."},
	{"always_live", "Direct streaming", "Start listening at startup when provider = \"openai\". OpenAI receives microphone audio while listening and the latest frame with decisions.\nSet false to start paused. Use omadive stop to pause and omadive live on to resume."},
	{"stream_fps_max", "Direct streaming", "Maximum local JPEG capture rate when the desktop changes (0.001 to 30; default 30 fps).\nFrames stay local until needed; inference samples screen changes about every 300 ms."},
	{"stream_fps_idle", "Direct streaming", "Heartbeat frames per second on a static desktop (0.001 to stream_fps_max). 0 disables heartbeats."},
	{"fast_cursor", "Direct streaming", "Move the real pointer in one step while the companion glides to it (applies to OpenAI and OpenRouter)."},
	{"desktop_context", "Direct streaming", "Optional preferences sent to the model, such as your usual webmail service or editor. Omit credentials."},

	{"api_key", "OpenRouter", "Single OpenRouter API key (used for both models and Inworld realtime STT; no 2nd key required). Prefer `omadive setup` (keyring) or OPENROUTER_API_KEY."},
	{"base_url", "OpenRouter", "OpenRouter API endpoint (default https://openrouter.ai/api/v1)."},
	{"model", "OpenRouter", `Fast model: does most of the work. It must take images, and speed matters more than
smarts here: every step waits on it. You can set model and deep_model independently
(OpenRouter model IDs or preset IDs like "@preset/..."). Examples:
  "deepseek/deepseek-v4.1-flash-1214"  DeepSeek V4.1 Flash (default)
  "meta/muse-ember"                    Meta Muse Ember
  "anthropic/claude-haiku-5.5"         Claude Haiku 5.5`},
	{"deep_model", "OpenRouter", `Escalation model used when the fast model needs a deeper look. Defaults to
"deepseek/deepseek-v4.1-flash-1214" and can be configured independently from model
(model ID or preset ID like "@preset/..."; for example "anthropic/claude-sonnet-5.5").`},
	{"reasoning", "OpenRouter", "Thinking for the fast model: none | minimal | low | medium | high | xhigh | max. none is fastest."},
	{"deep_reasoning", "OpenRouter", "Thinking for the deep model: none | minimal | low | medium | high | xhigh | max."},
	{"provider_sort", "OpenRouter", `OpenRouter provider routing: "latency", "throughput", "price", or "" for OpenRouter's choice.`},
	{"provider_order", "OpenRouter", `Providers tried first (OpenRouter slugs, e.g. "amazon-bedrock", "google-vertex", "anthropic"); others are
still used as fallbacks. Manual provider_order overrides sticky routing. [] = use OpenRouter session_id
sticky routing for per-model provider affinity during this daemon run so the prompt cache stays warm.`},
	{"always_on", "OpenRouter", "Start listening at startup when provider = \"openrouter\". With stt_provider = \"inworld\" (default), OpenRouter receives microphone audio and screenshots; with \"local\", speech stays local and OpenRouter receives transcripts and screenshots.\nSet false to start paused. Use omadive stop to pause and omadive live on to resume."},
	{"live_loop", "OpenRouter", "Act on provisional partial speech during local or Deepgram STT. OpenRouter uses the same fast loop either way; set false to suppress local partials until phrases finalize."},

	{"stt_provider", "Voice", `OpenRouter speech recognition backend:
  "inworld"  (default for new setups) realtime cloud STT via your OpenRouter key — no local models or 2nd key
             (sends mic audio through OpenRouter; may require OpenRouter alpha access — choose "local" if unavailable)
  "local"    on-device Parakeet via sherpa-onnx (keeps mic audio local; run ` + "`omadive models download`" + `)
  "deepgram" explicit legacy Deepgram streaming WebSocket (sends mic audio to Deepgram; requires a 2nd Deepgram key and core VAD model)
Older configs without stt_provider stay on "local" so upgrades never start sending mic audio externally.`},
	{"deepgram_api_key", "Voice", `Second API key needed ONLY for explicit legacy stt_provider = "deepgram". Prefer DEEPGRAM_API_KEY or the keyring.`},
	{"deepgram_model", "Voice", `Deepgram streaming model (when stt_provider = "deepgram"; e.g. "nova-3", "nova-2").`},
	{"deepgram_language", "Voice", `Deepgram language code (when stt_provider = "deepgram"): "en", "multi" (multilingual), etc.`},
	{"deepgram_keyterms", "Voice", `Extra words or names boosted on Deepgram nova-3 (e.g. ["Omadive", "Omarchy", "Hyprland", "git"]). Note: Deepgram charges a small add-on fee when keyterms are non-empty.`},
	{"mic_device", "Voice", `Microphone (a PipeWire node name, see "pw-record --list-targets"). "" = default.`},
	{"asr_threads", "Voice", "CPU threads for local speech recognition (Parakeet)."},
	{"models_dir", "Voice", `Where local speech models live (only used when stt_provider is "local" or "deepgram").`},

	{"screenshot_width", "Screen", "Screenshots are scaled to fit this size before going to the model."},
	{"screenshot_height", "Screen", ""},
	{"screenshot_quality", "Screen", "JPEG quality (1 to 100)."},

	{"cdp_port", "Browser", "Chrome DevTools port. Start Chromium with --remote-debugging-port=<this> for faster browser control."},

	{"window_workspace", "Windows", `Where Omadive opens new windows: "current" for the active workspace or "new" for the next empty workspace. Already open apps and browser tabs can still be reused.`},

	{"bind_stop", "Keybinds", "Stop the current task and pause listening."},
	{"bind_command_bar", "Keybinds", "Open the typed command bar."},
	{"command_bar_command", "Keybinds", "What the command-bar bind runs."},

	{"stop_on_mouse_move", "Drive mode", "Optional immediate stop when you move, click or scroll your mouse or touchpad.\nBoth OpenAI and OpenRouter pause automatically on mouse motion, clicks or scrolls and resume with a fresh view after 2 seconds of stillness."},
	{"pointer_speed", "Drive mode", `Pointer glide speed preset: "instant" | "fast" | "normal" | "slow". Affects the drawn pointer and real pointer glides.`},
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

// render writes settings with the chosen provider, stt_provider, non-default
// values and pinned keys active. When appending to older files, all additions
// are comments reflecting legacy fallbacks so upgrades never silently change
// where audio is sent.
func render(sb *strings.Builder, list []setting, c Config, pinned map[string]bool, appendOnly bool) {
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
		} else if s.key == "stt_provider" && appendOnly {
			sb.WriteString(`# stt_provider = "local"` + "\n")
		} else if s.key == "provider" || s.key == "stt_provider" || pinned[s.key] || !reflect.DeepEqual(cur[s.key], def[s.key]) {
			sb.WriteString(line(s.key, cur[s.key]) + "\n")
		} else if s.key == "api_key" {
			sb.WriteString(`# api_key = "sk-or-..."` + "\n")
		} else {
			sb.WriteString("# " + line(s.key, def[s.key]) + "\n")
		}
	}
}

// Template is a complete config file for c.
func Template(c Config) string { return template(c, nil) }

func template(c Config, pinned map[string]bool) string {
	var sb strings.Builder
	sb.WriteString(header)
	render(&sb, settings, c, pinned, false)
	return sb.String()
}

// refresh rebuilds an outdated generated file from the current template,
// keeping every active setting. It reports false for files that are current,
// hand-written, or hold settings Omadive doesn't know.
func refresh(text string, c Config) (string, bool) {
	if !strings.HasPrefix(text, generatedHeader) {
		return "", false
	}
	outdated := strings.HasPrefix(text, oldHeader)
	for _, m := range keyLine.FindAllStringSubmatch(text, -1) {
		outdated = outdated || slices.Contains(retired, m[1])
	}
	if !outdated {
		return "", false
	}
	raw := Default()
	md, err := toml.Decode(text, &raw)
	if err != nil {
		return "", false
	}
	for _, k := range md.Undecoded() {
		if !slices.Contains(retired, k.String()) {
			return "", false
		}
	}
	// A setting the user left active stays active even at its default value,
	// unless decode replaced the value (an old OpenAI model).
	was, now := fieldValues(raw), fieldValues(c)
	pinned := map[string]bool{}
	for _, s := range settings {
		pinned[s.key] = md.IsDefined(s.key) && reflect.DeepEqual(was[s.key], now[s.key])
	}
	fresh := template(c, pinned)
	if check, err := decode(fresh); err != nil || !reflect.DeepEqual(check, c) {
		return "", false
	}
	return fresh, true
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
	if errors.Is(err, ErrGemini) {
		err = nil // being replaced below
	}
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
//   - an outdated template: rebuild it without retired settings or stale
//     comments, keeping every active setting (the old file is kept as .bak);
//   - otherwise: append settings the file doesn't mention, commented out.
//
// Lines in hand-written files are never edited.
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
	if err != nil && !errors.Is(err, ErrGemini) {
		return "", fmt.Errorf("%s: %w", p, err)
	}
	if strings.HasPrefix(text, legacyHeader) {
		bak, err := backup(p, b)
		if err != nil {
			return "", err
		}
		if err := Save(c); err != nil {
			return "", err
		}
		return fmt.Sprintf("rewrote %s as a documented template (your values kept; old file saved as %s)", p, filepath.Base(bak)), nil
	}
	// A file that still names Gemini waits until another provider is chosen.
	if err == nil {
		if fresh, ok := refresh(text, c); ok {
			bak, err := backup(p, b)
			if err != nil {
				return "", err
			}
			if err := writeAtomic(p, []byte(fresh)); err != nil {
				return "", err
			}
			return fmt.Sprintf("cleaned up %s (your settings kept, retired ones removed; old file saved as %s)", p, filepath.Base(bak)), nil
		}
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
	render(&sb, add, Default(), nil, true)
	if err := writeAtomic(p, []byte(sb.String())); err != nil {
		return "", err
	}
	keys := make([]string, len(add))
	for i, s := range add {
		keys[i] = s.key
	}
	return fmt.Sprintf("added new settings to %s: %s", p, strings.Join(keys, ", ")), nil
}

// backup saves b beside p under the first free name: .bak, .bak.1, ...
func backup(p string, b []byte) (string, error) {
	bak := p + ".bak"
	for i := 1; ; i++ {
		if _, err := os.Lstat(bak); errors.Is(err, os.ErrNotExist) {
			return bak, writeAtomic(bak, b)
		} else if err != nil {
			return "", err
		}
		bak = fmt.Sprintf("%s.bak.%d", p, i)
	}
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
