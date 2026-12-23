package stream

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTextFieldDecodesAcrossEverySplit(t *testing.T) {
	for _, raw := range []string{
		`{"text":"plain","submit":true}`,
		`{"last":true,"submit":false,"text":"a \"quoted\" \\ line\nnext\t\/ end"}`,
		`{ "text" : "\u00e9\u4F60 \ud83d\ude00 naïve 😀" , "x" : "text" }`,
		`{"note":"text","other":{"text":"no"},"list":["text",{"text":"no"}],"text":"yes"}`,
		`{"te\u0078t":"escaped key"}`,
		`{"text":"lone \ud83d! \ude00 \ud83d\n \ud83d\ud83d\ude00"}`,
		`{"text":""}`, `{"submit":true}`,
	} {
		var want struct{ Text string }
		if err := json.Unmarshal([]byte(raw), &want); err != nil {
			t.Fatal(raw, err)
		}
		for i := range len(raw) + 1 {
			for _, parts := range [][]string{{raw[:i], raw[i:]}, strings.Split(raw, "")} {
				var f textField
				var got strings.Builder
				for _, p := range parts {
					got.WriteString(f.feed(p))
				}
				if got.String() != want.Text {
					t.Fatalf("%s split at %d: got %q, want %q", raw, i, got.String(), want.Text)
				}
			}
		}
	}
}
