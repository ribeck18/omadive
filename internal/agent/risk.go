package agent

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/ribeck18/omadive/internal/hypr"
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

// fastPointNeedsVerify is pointNeedsVerify for the fast loop. It skips two more
// close-ups that can't help: a bare point on a canvas shows no control to
// confirm, and a plainly described navigation icon does nothing irreversible.
// w is the focused window, or nil if the point is outside it.
func fastPointNeedsVerify(a Action, instruction string, w *hypr.Window) bool {
	switch {
	case a.Icon != "":
		return !navigationIcon(a.Icon, w)
	case a.Label != "":
		return irreversibleLabel(a.Label)
	}
	return irreversibleInstruction(instruction) && !(eraseThenDraws(instruction) && showsCanvas(w))
}

var (
	navIconWords = wordSet(`
		back newer older next previous search magnifying glass
		to inbox message messages email emails mail conversation conversations thread threads
		arrow chevron left right pointing top corner toolbar gmail
		icon button bar box field in the a an of for go`)
	navIconCores = []string{
		"back", "newer", "older", "search", "magnifying glass",
		"next message", "next email", "next conversation", "next thread",
		"previous message", "previous email", "previous conversation", "previous thread",
	}
)

// navigationIcon reports whether a description names back, newer, older or
// search and nothing else. Every word must be known, so "search and delete",
// "back up" or an emoji keep the close-up. Other arrows do too, as they often
// mean send. In Gmail a left arrow is its way back.
func navigationIcon(desc string, w *hypr.Window) bool {
	for _, c := range desc {
		if !(c <= unicode.MaxASCII && unicode.IsLetter(c)) && !strings.ContainsRune(" -,.()'\"", c) {
			return false
		}
	}
	words := strings.FieldsFunc(strings.ToLower(desc), func(c rune) bool { return !unicode.IsLetter(c) })
	for _, w := range words {
		if !navIconWords[w] {
			return false
		}
	}
	joined := " " + strings.Join(words, " ") + " "
	for _, core := range navIconCores {
		if strings.Contains(joined, " "+core+" ") {
			return true
		}
	}
	return (strings.Contains(joined, " left arrow ") || strings.Contains(joined, " left pointing arrow ")) && showsGmail(w)
}

// eraseBeforeDrawing matches an erase of everything, "this" or the drawing
// itself that leads straight into an instruction to draw. Named things, as in
// "delete this file and draw", don't match.
var eraseBeforeDrawing = regexp.MustCompile(`(?i)\b(?:erase|delete|remove|wipe)\s+` +
	`(?:(?:all|everything|this|that|it)(?:\s+(?:of\s+)?(?:this|that|it))?|` +
	`(?:all\s+(?:of\s+)?)?(?:the|this|that|my)\s+(?:\w+\s+)?(?:canvas|whiteboard|drawing|diagram|sketch))` +
	`(?:\s+(?:on|from)\s+(?:the|this)\s+(?:canvas|whiteboard))?` +
	`[\s,.;]+(?:and|then)\s+(?:(?:then|now|instead)\s+)?` +
	`(?:(?:re)?draw|sketch|(?:make|create)\s+(?:\w+\s+){1,3}?(?:diagram|flowchart|drawing|sketch))\b`)

var (
	negated = regexp.MustCompile(`(?i)\b(?:don['’]?t|not|never)\b`)
	// "Draw from my account", "draw up a contract" and any mention of money. A
	// number alone is fine: "draw 3 branches of government".
	drawsOther = regexp.MustCompile(`(?i)^\s+(?:from|up|down)\b|\p{Sc}|` +
		`\b(?:money|cash|funds|dollars?|euros?|pounds?|bucks|cents?|usd|eur|gbp|salary|wages)\b|` +
		`\bfrom\s+(?:\w+\s+){0,3}(?:bank|account|checking|savings)\b`)
)

// eraseThenDraws reports whether the only irreversible part of a request is
// erasing a drawing to make room for the next one. The caller must know that
// the click is on a canvas: the words alone could be about an inbox.
func eraseThenDraws(text string) bool {
	m := eraseBeforeDrawing.FindStringIndex(text)
	return m != nil && !negated.MatchString(text[:m[0]]) && !drawsOther.MatchString(text[m[1]:]) &&
		!hasIrreversibleText(text[:m[0]]) && !hasIrreversibleText(text[m[1]:])
}

var (
	browserTitleSuffix = regexp.MustCompile(`\s[-—]\s[^-—]*(?:chromium|chrome|brave|vivaldi|edge|firefox)[^-—]*$`)
	canvasTitle        = regexp.MustCompile(`(?:^|\s[-—|•]\s)(?:excalidraw(?:\+| whiteboard)?|tldraw)$`)
	// Full titles that put the app name first.
	canvasTaglines = map[string]bool{
		"excalidraw | hand-drawn look & feel • collaborative • secure": true,
		"excalidraw — collaborative whiteboarding made easy":           true,
		"tldraw • very good free whiteboard":                           true,
	}
)

// pageTitle is the lowercase title of the page a browser window shows, or ""
// for any other window: a file manager can show a folder named Excalidraw.
//
// Pages choose their titles, so a match is a hint and never enough to skip a
// check by itself. An app name counts only at the end, after any document
// name, email subject or search.
func pageTitle(w *hypr.Window) string {
	if w == nil || !browserWindow(w) && !strings.Contains(strings.ToLower(w.Class), "firefox") {
		return ""
	}
	return strings.TrimSpace(browserTitleSuffix.ReplaceAllString(strings.ToLower(w.Title), ""))
}

func showsCanvas(w *hypr.Window) bool {
	title := pageTitle(w)
	return canvasTitle.MatchString(title) || canvasTaglines[title]
}

func showsGmail(w *hypr.Window) bool {
	title := pageTitle(w)
	return title == "gmail" || strings.HasSuffix(title, " - gmail")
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
