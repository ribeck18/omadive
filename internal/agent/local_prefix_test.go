package agent

import "testing"

func TestLocalFastCommandMarksNamePrefixes(t *testing.T) {
	chrome := []App{{ID: "chrome.desktop", Name: "Google Chrome"}}
	music := []App{{ID: "ytm.desktop", Name: "YouTube Music"}}
	spotify := []App{{ID: "spotify.desktop", Name: "Spotify", WMClass: "spotify"}}
	for _, tc := range []struct {
		text   string
		apps   []App
		local  bool
		prefix bool
	}{
		{"Open YouTube", nil, true, true},
		{"open youtube.", nil, true, true},
		{"go to Google", nil, true, true},
		{"Open Amazon", nil, true, true},
		{"Open Google", chrome, true, true},
		{"Open YouTube", music, true, true},
		{"Open my Gmail", nil, true, false},
		{"Open GitHub", nil, true, false},
		{"open youtube dot com", nil, true, false},
		{"open youtube.com/watch", nil, true, false},
		{"Open Spotify", spotify, true, false},
		{"Open Chrome", chrome, true, false}, // by its desktop ID
		{"Open YouTube Music", nil, false, false},
		{"Open Google Docs", nil, false, false},
		{"Open Amazon Music", nil, false, false},
		{"Open YouTube Music", music, true, false}, // the app, by its whole name
	} {
		ev, ok := LocalFastCommand(tc.text, tc.apps)
		if ok != tc.local || ev.Prefix != tc.prefix {
			t.Errorf("%q: local=%t prefix=%t, want local=%t prefix=%t (%+v)", tc.text, ok, ev.Prefix, tc.local, tc.prefix, ev)
		}
	}
}
