package daemon

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTarTail(t *testing.T) {
	for _, x := range []struct {
		parts []string
		whole bool
	}{
		{[]string{"a" + strings.Repeat("\x00", 511), strings.Repeat("\x00", 1024)}, true},
		{[]string{"a" + strings.Repeat("\x00", 511), strings.Repeat("\x00", 512)}, false}, // one too few
		{[]string{strings.Repeat("a", 512), strings.Repeat("\x00", 512)}, false},
		{[]string{strings.Repeat("a", 512), strings.Repeat("\x00", 600), strings.Repeat("\x00", 424)}, true},
		{[]string{strings.Repeat("a", 1024)}, false}, {nil, false},
	} {
		var n atomic.Int64
		tail := &tarTail{w: io.Discard, count: &n}
		for _, p := range x.parts {
			tail.Write([]byte(p))
		}
		if tail.whole() != x.whole {
			t.Errorf("%d parts: %v", len(x.parts), tail.whole())
		}
	}
}

func TestMoveRefusals(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	link(t, a, b)
	a.links.checkAll(t.Context())
	two := b.links.id()
	move := func(target string) string {
		_, body := local(a, "POST", "/v1/agents/blog/move", `{"target":"`+target+`"}`)
		return body
	}
	put := func(r record) { t.Helper(); r.Name = "blog"; r.MemoryMB, r.CPUs = 512, 1; a.store.put(r) }
	for _, x := range []struct {
		r            record
		target, want string
	}{
		{record{Type: "codex", Auth: "apikey"}, two, "only works for Claude"},
		{record{Type: "claude"}, two, "needs setup"},
		{record{Type: "claude", Auth: "apikey", Shared: true, Dir: "/x"}, two, "your own folder"},
		{record{Type: "claude", Auth: "apikey"}, "nowhere", "no such"},
		{record{Type: "claude", Auth: "apikey"}, a.links.id(), "already"},
		{record{Type: "claude", Auth: "apikey"}, two, "already has an agent"},
	} {
		put(x.r)
		if got := move(x.target); !strings.Contains(got, x.want) {
			t.Errorf("%+v to %s: %s", x.r, x.target, got)
		}
	}
	r, _ := b.store.get("blog")
	r.Removed = true
	b.store.put(r)
	if got := move(two); !strings.Contains(got, "remove two/blog --purge") { // it has no clone that agentctl made
		t.Error(got)
	}
	// Nobody touches an agent while it is on the move.
	put(record{Type: "claude", Auth: "apikey", Moving: true})
	for _, x := range [][3]string{{"PUT", "/state", `{"state":"on"}`}, {"PUT", "/limits", `{"memory_mb":600}`}, {"DELETE", "", ""}, {"POST", "/purge", `{"check":"x"}`}, {"POST", "/move", `{"target":"` + two + `"}`}} {
		if code, body := local(a, x[0], "/v1/agents/blog"+x[1], x[2]); code != 400 || !strings.Contains(body, "is being moved") {
			t.Errorf("%v: %d %s", x, code, body)
		}
	}
	// What arrives is checked by the receiver too.
	for _, m := range []luggage{{Type: "codex", Auth: "apikey", Image: "base"}, {Type: "claude", Auth: "", Image: "base"}, {Type: "claude", Auth: "apikey", Image: "no-such-image-here"}, {Type: "claude", Auth: "apikey", Image: "base", Work: amount{1, 1 << 60}}} {
		if _, err := b.arrival(t.Context(), "new", m); err == nil {
			t.Errorf("accepted %+v", m)
		}
	}
	if err := b.Receive(t.Context(), "new", "multipart/form-data; boundary=x", bytes.NewReader([]byte("--x\r\nContent-Disposition: form-data; name=\"agent\"\r\n\r\n{}"))); err == nil {
		t.Error("accepted half a request")
	}
	if _, err := os.Stat(filepath.Join(b.cfg.CloneDir, "new")); err == nil {
		t.Error("left a folder behind")
	}
}
