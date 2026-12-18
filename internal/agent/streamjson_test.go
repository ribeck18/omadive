package agent

import (
	"encoding/json"
	"testing"
)

func TestActionStreamer(t *testing.T) {
	full := `{"say":"ok \"quoted\" {not}","actions":[{"op":"key","keys":"super+space"},{"op":"type","text":"he said \"}]\" ok"},{"op":"click","x":10,"y":20,"nested":{"a":[1,2]}}],"done":true}`
	for _, chunk := range []int{1, 2, 3, 7, 50, len(full)} {
		s := newActionStreamer()
		var got []map[string]any
		for i := 0; i < len(full); i += chunk {
			end := i + chunk
			if end > len(full) {
				end = len(full)
			}
			for _, a := range s.Feed(full[i:end]) {
				var m map[string]any
				if err := json.Unmarshal(a, &m); err != nil {
					t.Fatalf("chunk %d: bad element %q: %v", chunk, a, err)
				}
				got = append(got, m)
			}
		}
		if len(got) != 3 {
			t.Fatalf("chunk %d: got %d actions: %v", chunk, len(got), got)
		}
		if got[1]["text"] != `he said "}]" ok` || got[2]["op"] != "click" {
			t.Fatalf("chunk %d: wrong content %v", chunk, got)
		}
	}
}

func TestActionStreamerIgnoresOtherArrays(t *testing.T) {
	s := newActionStreamer()
	out := s.Feed(`{"notes":[{"op":"x"}],"actions":[]}`)
	if len(out) != 0 {
		t.Fatalf("got %v", out)
	}
}
