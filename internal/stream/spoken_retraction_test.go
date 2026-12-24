package stream

import "testing"

func TestRetractsSpokenCorrections(t *testing.T) {
	for _, c := range []struct{ said, now string }{
		{"click the note and type Copper", "click the note and type Copper actually, make that Cobalt"},
		{"press Tab then Return", "Press Tab then Return, actually make that Down"},
		{"press Tab then Return", "press Tab then Return no wait don't"},
		{"press Return", "press Return wait, don't"},
		{"press Return", "press Return. No wait, stop."},
		{"press Return", "press Return and um, no wait don't"},
		{"email Jane", "email Jane no, Jake"},
		{"email Jane", "email Jane sorry, Jake"},
		{"email Jane", "email Jane I mean Jake"},
		{"type Copper and press Return", "type Copper and press Return not Copper, Cobalt"},
		{"type Copper and press Return", "type Copper and press Return no, not Copper, Cobalt"},
		{"press Return", "press Return wait no"},
		{"open Mail", "open Mail stop"},
		{"click Delete", "click Delete scratch that"},
		{"click Delete", "click Delete never mind"},
	} {
		if !Retracts(c.said, c.now) || StillAsks(c.said, c.now) {
			t.Errorf("%q → %q: retracts=%v stillAsks=%v, want a retraction", c.said, c.now, Retracts(c.said, c.now), StillAsks(c.said, c.now))
		}
	}
}

func TestRetractsLeavesAdditionsAndLiteralText(t *testing.T) {
	for _, c := range []struct{ said, now string }{
		{"click Save", "click Save and make him brave"},
		{"press Return", "press Return and then make that bold"},
		{"press Return", "press Return then stop the music"},
		{"press Return", "press Return and don't close the window"},
		{"click Save", "click Save, not Cancel"},
		{"type hello", "type hello no wait for me"},
		{"type hello", "type hello I think so"},
		{"press Tab", "press Tab, then wait ten seconds"},
		{"open Mail", "open Mail and make it big"},
		{"email Jane", "email Jane and say that I mean it"},
	} {
		if Retracts(c.said, c.now) || !StillAsks(c.said, c.now) {
			t.Errorf("%q → %q: retracts=%v stillAsks=%v, want work to continue", c.said, c.now, Retracts(c.said, c.now), StillAsks(c.said, c.now))
		}
	}
}

// Text the user is dictating can say anything. Only an unmistakable phrase
// takes it back, so a casual correction word never stops a type in progress.
func TestRetractsExplicitStaysStrictForDictation(t *testing.T) {
	for _, now := range []string{"type hello no wait don't", "type hello I mean it", "type hello sorry, Jake", "type hello stop"} {
		if RetractsExplicit("type hello", now) {
			t.Errorf("%q should not retract dictated text", now)
		}
	}
	for _, now := range []string{"type hello scratch that", "type hello actually no", "type hello never mind"} {
		if !RetractsExplicit("type hello", now) {
			t.Errorf("%q should retract dictated text", now)
		}
	}
}
