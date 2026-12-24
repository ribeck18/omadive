package agent

import (
	"strings"
	"unicode"
)

// Narrow irreversible actions that send, spend, permanently delete, publish,
// authorize, or end a session/machine. Ordinary navigation, dialog buttons
// (OK, Save, Apply, Close, Back, Forward, Cancel, Restart, Yes, No, Continue,
// Done), and non-English text do not automatically trigger a slow close-up on
// the point-first fast path.
var irreversibleWords = wordSet(`
	send submit publish post tweet
	delete remove erase trash discard destroy wipe purge format uninstall overwrite
	buy pay payment purchase order checkout bid donate subscribe unsubscribe upgrade renew
	book reserve transfer withdraw deposit trade sell redeem
	confirm approve authorize authorise revoke
	merge deploy
	logout signout shutdown`)

var irreversiblePhrases = []string{
	"sign out", "signing out", "log out", "logging out", "log off",
	"shut down", "shutting down", "power off",
	"check out", "checking out", "place order", "place bid", "move to trash",
}

// Legacy words retained for riskyLabel on the old OCR-fallback path.
var legacyRiskyWords = wordSet(`
	reply forward share comment clear empty drop place
	accept agree allow grant decline reject deny
	release revert reset restore install replace
	unfollow block report leave quit exit end close cancel deactivate disable archive
	reboot restart suspend
	save apply update yes no ok okay continue proceed finish done`)

var legacyRiskyPhrases = []string{"turn off", "move to"}

func wordSet(s string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.Fields(s) {
		set[w] = true
	}
	return set
}

func irreversibleWord(w string) bool {
	if irreversibleWords[w] {
		return true
	}
	if stem, ok := strings.CutSuffix(w, "ing"); ok && len(stem) >= 3 {
		if irreversibleWords[stem] || irreversibleWords[stem+"e"] {
			return true
		}
		if n := len(stem); stem[n-1] == stem[n-2] && irreversibleWords[stem[:n-1]] {
			return true
		}
	}
	return false
}

func hasIrreversibleText(s string) bool {
	words := strings.FieldsFunc(strings.ToLower(s), func(c rune) bool { return !unicode.IsLetter(c) })
	if len(words) == 0 {
		return false
	}
	for i, w := range words {
		if irreversibleWord(w) && !harmlessUse(words, i) {
			return true
		}
	}
	joined := " " + strings.Join(words, " ") + " "
	for _, p := range irreversiblePhrases {
		if strings.Contains(joined, " "+p+" ") {
			return true
		}
	}
	return false
}

var (
	textFormatWords = wordSet(`text bold italic underline strikethrough`)
	storageWords    = wordSet(`disk drive partition volume usb card ssd hdd nvme storage device filesystem`)
)

// harmlessUse recognizes the few unmistakably reversible readings of a word
// that is otherwise irreversible. Anything it does not recognize stays risky.
func harmlessUse(words []string, i int) bool {
	next := ""
	if i+1 < len(words) {
		next = words[i+1]
	}
	switch words[i] {
	case "order":
		return next == "history"
	case "remove", "removing":
		return next == "filter" || next == "filters"
	case "format", "formatting":
		formatting := false
		for _, w := range words {
			if storageWords[w] {
				return false
			}
			formatting = formatting || textFormatWords[w]
		}
		return formatting
	}
	return false
}

// irreversibleLabel reports whether a label names a truly irreversible action
// that requires a close-up check on the point-first path.
func irreversibleLabel(label string) bool {
	return hasIrreversibleText(label)
}

// irreversibleInstruction reports whether a user instruction for a bare-point
// click asks for a truly irreversible action.
func irreversibleInstruction(text string) bool {
	return hasIrreversibleText(text)
}

// pointNeedsVerify reports whether a point-first click requires a close-up
// visual check and post-verification recheck before pressing.
func pointNeedsVerify(a Action, instruction string) bool {
	if a.Icon != "" {
		return true
	}
	if a.Label != "" {
		return irreversibleLabel(a.Label)
	}
	return irreversibleInstruction(instruction)
}

// Symbols that commonly send, delete, buy or shut down.
var irreversibleSymbols = wordSet(`
	plane airplane bin garbage rubbish dustbin wastebasket recycle recycling
	cart basket bag card power`)

// iconHoverFirst reports whether an icon may be hovered before its close-up.
// Anything that might be irreversible, or that the English word lists can't
// judge, is confirmed at rest first and again if hovering changes it.
func iconHoverFirst(a Action, instruction string) bool {
	if a.Icon == "" || irreversibleLabel(a.Icon) || irreversibleInstruction(instruction) {
		return false
	}
	for _, c := range a.Icon + instruction {
		if c > unicode.MaxASCII && unicode.IsLetter(c) {
			return false
		}
	}
	words := strings.FieldsFunc(strings.ToLower(a.Icon), func(c rune) bool { return !unicode.IsLetter(c) })
	for _, w := range words {
		if irreversibleSymbols[w] || irreversibleSymbols[strings.TrimSuffix(w, "s")] {
			return false
		}
	}
	return len(words) > 0
}

// riskyLabel errs on the side of a check on the legacy OCR-fallback path.
// Labels that aren't plain English text can't be judged by a word list, so
// they count as risky.
func riskyLabel(label string) bool {
	letters := false
	for _, c := range label {
		if unicode.IsLetter(c) {
			letters = true
			if c > unicode.MaxASCII {
				return true
			}
		}
	}
	if !letters {
		return true
	}
	words := strings.FieldsFunc(strings.ToLower(label), func(c rune) bool { return !unicode.IsLetter(c) })
	for _, w := range words {
		if irreversibleWords[w] || legacyRiskyWords[w] {
			return true
		}
	}
	joined := " " + strings.Join(words, " ") + " "
	for _, p := range irreversiblePhrases {
		if strings.Contains(joined, " "+p+" ") {
			return true
		}
	}
	for _, p := range legacyRiskyPhrases {
		if strings.Contains(joined, " "+p+" ") {
			return true
		}
	}
	return false
}
