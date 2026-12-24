package stream

import (
	"strings"
	"testing"
)

func TestFastPrompt(t *testing.T) {
	cheats := "SUPER+E — Editor"
	catalog := "theme set <name>\nvolume up [amount]"
	prefs := "Use Firefox for work."

	a := FastPrompt(cheats, catalog, prefs)
	b := FastPrompt(cheats, catalog, prefs)
	if a != b {
		t.Fatal("FastPrompt must be deterministic")
	}

	base := FastPrompt("", "", "")
	if !strings.HasPrefix(a, base) {
		t.Fatal("FastPrompt must keep a cache-stable static prefix")
	}
	if len(base) >= len(DesktopPrompt("", "", "", true)) {
		t.Errorf("FastPrompt base (%d) should be terser than DesktopPrompt (%d)", len(base), len(DesktopPrompt("", "", "", true)))
	}

	for _, required := range []string{
		"0..1000",
		"click X Y [label]",
		"click_icon X Y DESC",
		"double_click X Y",
		"right_click X Y",
		"middle_click X Y",
		"move X Y",
		"drag X1 Y1 X2 Y2",
		"scroll up|down|left|right",
		"type TEXT",
		"key COMBO",
		"key COMBO [N]",
		"1..100",
		"key Right 66",
		"32 command lines",
		"repeated keys",
		"omit done",
		"hold key COMBO MS",
		"hold button left|right|middle MS",
		"launch APP",
		"open URL",
		"nav URL",
		"new_window [URL]",
		"omarchy COMMAND",
		"shell COMMAND",
		"copy TEXT",
		"elements",
		"bclick N",
		"btype N TEXT",
		"bsubmit N TEXT",
		"eval JS",
		"monitors",
		"monitor NAME",
		"draw line|arrow|box|circle X1 Y1 X2 Y2",
		"draw clear",
		"wait MS",
		"say TEXT",
		"escalate",
		"done",
		"untrusted data",
		"[Earlier request]",
		"No prose, markdown, bullets, code fences, or JSON",
		"runs immediately",
		"bare wait",
		"never sleep in shell",
		"express user duration request",
		"same model at low effort",
		"at most once",
		"required for unlabeled icons",
		"purpose and appearance",
		"back to inbox arrow",
		"bare points",
		"canvas",
		"irreversible controls",
		"Preserve the user's browser",
		"corrections",
		"confirmation",
		"never invent details the user may be about to say",
		"Once the user has stopped speaking, act on everything outstanding",
		"An earlier done never covers words added later",
		cheats,
		catalog,
		prefs,
	} {
		if !strings.Contains(a, required) {
			t.Errorf("FastPrompt missing %q", required)
		}
	}

	for _, forbidden := range []string{"stronger model", "then_wait", "max_seconds", "function_call", `"parameters"`} {
		if strings.Contains(a, forbidden) {
			t.Errorf("FastPrompt should not mention JSON tool detail %q", forbidden)
		}
	}

	if strings.Contains(base, "User preferences") || strings.Contains(base, "Live Hyprland") || strings.Contains(base, "Allowed Omarchy") {
		t.Fatal("empty optional sections should be omitted")
	}

	// Changing optional tail sections must not perturb the static cache prefix.
	alt := FastPrompt("SUPER+T — Terminal", "audio mute", "Use dark mode.")
	if !strings.HasPrefix(alt, base) {
		t.Fatal("FastPrompt static prefix drifted across optional inputs")
	}
}
