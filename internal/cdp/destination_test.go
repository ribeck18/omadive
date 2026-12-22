package cdp

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDestinationTabSelectsDocument(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[
			{"id":"wrong","type":"page","url":"https://private.example.org/draft"},
			{"id":"previous","type":"page","url":"https://example.org/inbox"},
			{"id":"exact","type":"page","url":"https://example.org/draft"}
		]`)
	}))
	defer s.Close()
	c := New(s.Listener.Addr().(*net.TCPAddr).Port)
	for _, tc := range []struct {
		url, id  string
		navigate bool
	}{
		{"https://example.org/", "previous", false},
		{"https://example.org/draft", "exact", false},
		{"https://example.org/draft#message", "previous", true},
		{"https://example.org:8080/", "", false},
	} {
		tab, navigate, err := c.DestinationTab(t.Context(), tc.url, "previous")
		if tc.id == "" && errors.Is(err, ErrNoTab) {
			continue
		}
		if err != nil || tab.ID != tc.id || navigate != tc.navigate {
			t.Errorf("%s: got %+v navigate=%v err=%v", tc.url, tab, navigate, err)
		}
	}
}
