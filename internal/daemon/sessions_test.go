package daemon

import (
	"testing"

	"github.com/reyale/remote-command/internal/api"
)

func TestNewSessionID(t *testing.T) {
	a, b := newSessionID(), newSessionID()
	if a == b || !sessionRE.MatchString(a) || a[14] != '4' {
		t.Error(a, b)
	}
}

func TestPickSession(t *testing.T) {
	all := []api.Session{{ID: "aaaa1111"}, {ID: "aaaa2222"}, {ID: "bbbb3333"}}
	for id, want := range map[string]string{"b": "bbbb3333", "AAAA1": "aaaa1111", "aaaa": "", "c": ""} {
		if s, err := pick(all, id); s.ID != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q %v", id, s.ID, err)
		}
	}
}
