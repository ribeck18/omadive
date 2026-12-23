package agent

import (
	"strings"
	"unicode"
)

// Words on controls that send, spend, delete, publish or confirm something. A
// wrong click there can't be taken back, so a point proposed by the model
// needs a close-up check first. Generic answers are included because their
// effect depends on a dialog this code can't see.
var riskyWords = wordSet(`
	send submit reply forward post publish share tweet comment
	delete remove erase clear trash discard empty destroy wipe drop
	buy pay purchase order checkout place bid donate subscribe upgrade renew
	book reserve transfer withdraw deposit trade sell redeem
	confirm accept agree allow approve authorize authorise grant decline reject deny
	merge deploy release revert reset restore format install uninstall overwrite replace
	unsubscribe unfollow block report leave quit exit end close cancel deactivate disable archive
	logout signout shutdown reboot restart suspend
	save apply update yes no ok okay continue proceed finish done`)

var riskyPhrases = []string{"sign out", "log out", "log off", "shut down", "power off", "turn off", "check out", "move to"}

func wordSet(s string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.Fields(s) {
		set[w] = true
	}
	return set
}

// riskyLabel errs on the side of a check. Labels that aren't plain English
// text can't be judged by a word list, so they count as risky.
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
		if riskyWords[w] {
			return true
		}
	}
	joined := " " + strings.Join(words, " ") + " "
	for _, p := range riskyPhrases {
		if strings.Contains(joined, " "+p+" ") {
			return true
		}
	}
	return false
}
