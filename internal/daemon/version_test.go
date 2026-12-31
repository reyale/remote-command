package daemon

import (
	"net/http"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

func nodeOf(d *Daemon, name string) api.Node {
	for _, h := range d.found.Nodes(time.Now()) {
		if h.Name == name {
			return h
		}
	}
	return api.Node{}
}

func TestHostsKnowEachOthersVersion(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	noon := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	a.links.version = api.Version{Protocol: 1, Build: "aaa", Time: noon}
	b.links.version = api.Version{Protocol: 1, Build: "bbb", Time: noon.Add(-time.Hour)}
	link(t, a, b)
	a.links.checkAll(t.Context())
	two := nodeOf(a, "two")
	if two.Version == nil || two.Version.Build != "bbb" || !two.Outdated || nodeOf(a, "one").Outdated {
		t.Errorf("one sees %+v %+v", two, two.Version)
	}
	if !nodeOf(b, "two").Outdated || nodeOf(b, "one").Outdated {
		t.Error("two does not know that it is the older one")
	}
	// A build from before versions were told is older, and still works.
	b.links.version = api.Version{}
	a.links.checkAll(t.Context())
	if two = nodeOf(a, "two"); two.Status != "online" || !two.Outdated {
		t.Errorf("without a version: %+v", two)
	}
	b.links.version = api.Version{Build: "x\x1b[31m"}
	a.links.checkAll(t.Context())
	if v := nodeOf(a, "two").Version; v == nil || v.Build != "" {
		t.Errorf("%+v is shown as it came", v)
	}
}

func TestIncompatibleHostsLeaveEachOtherAlone(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	link(t, a, b)
	a.links.checkAll(t.Context())
	a.links.version = api.Version{Protocol: 9, Oldest: 5, Build: "new"} // after a break with the past
	if err := a.web.SetPassword(testPassword); err != nil {
		t.Fatal(err)
	}
	a.links.checkAll(t.Context())
	b.links.checkAll(t.Context())
	for _, x := range []struct {
		from *Daemon
		to   string
	}{{a, "two"}, {b, "one"}} {
		if s := linkStatus(x.from, x.to); s != statusIncompatible {
			t.Errorf("%s calls %s %q", x.from.node, x.to, s)
		}
		code, body := local(x.from, "PUT", "/v1/nodes/"+x.to+"/agents/blog/limits", `{"memory_mb":300}`)
		if code != 400 || !strings.Contains(body, "update two") { // the older one, whoever asks
			t.Errorf("from %s: %d %s", x.from.node, code, body)
		}
	}
	// It does not depend on the caller behaving.
	h, _, _ := b.links.find("one")
	if code, _, err := b.links.send(t.Context(), h, "PUT", "/v1/agents/blog/limits", []byte(`{"memory_mb":300}`)); err != nil || code != 400 {
		t.Errorf("one took a call from two: %d %v", code, err)
	}
	if memoryOf(a) != 512 || memoryOf(b) != 512 {
		t.Error("an agent was changed")
	}
	if len(b.web.password().Hash) != 0 {
		t.Error("two took over a setting")
	}
	// An update puts things right by itself.
	b.links.version = a.links.version
	a.links.checkAll(t.Context())
	b.links.checkAll(t.Context())
	if linkStatus(a, "two") != "online" || linkStatus(b, "one") != "online" || len(b.web.password().Hash) == 0 {
		t.Error("they do not work together after the update")
	}
}

func TestCallsThatTheOtherHostLacks(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	link(t, a, b)
	a.links.version = api.Version{Protocol: 2, Build: "new"}
	b.links.version = api.Version{Protocol: 1, Build: "old"}
	a.links.checkAll(t.Context())
	h, _, _ := a.links.find("two")
	w := &kept{code: http.StatusOK, header: http.Header{}}
	r, _ := http.NewRequest("POST", "/", strings.NewReader("{}"))
	a.links.forward(w, r, h, "/v1/agents/blog/from-the-future")
	if w.code != 400 || !strings.Contains(w.body.String(), "two has an older agentctl (old) that cannot do this") {
		t.Errorf("%d %s", w.code, w.body.String())
	}
	if err := a.links.unknownCall(h, 200); err != nil {
		t.Error(err)
	}
	b.links.version = api.Version{Protocol: 3, Build: "newer"}
	a.links.checkAll(t.Context())
	if err := a.links.unknownCall(h, 404); err == nil || !strings.Contains(err.Error(), "update one") {
		t.Error(err)
	}
}

func TestVersions(t *testing.T) {
	at := time.Now()
	v := func(p, oldest int, t time.Time) api.Version { return api.Version{Protocol: p, Oldest: oldest, Time: t} }
	if !compatible(v(1, 0, at), v(0, 0, at)) || compatible(v(5, 3, at), v(2, 0, at)) || compatible(v(2, 0, at), v(5, 3, at)) || !compatible(v(5, 3, at), v(3, 0, at)) {
		t.Error("compatible")
	}
	if !older(v(1, 0, at), v(2, 0, at.Add(-time.Hour))) || !older(v(1, 0, at), v(1, 0, at.Add(time.Hour))) || older(v(1, 0, time.Time{}), v(1, 0, at)) || older(v(1, 0, at), v(1, 0, at)) {
		t.Error("older")
	}
	if s, when := buildOf(&debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "0123456789"}, {Key: "vcs.time", Value: "2026-12-31T10:00:00Z"}, {Key: "vcs.modified", Value: "true"}}}); s != "0123456+changes" || when.Year() != 2026 {
		t.Error(s, when)
	}
	if s, _ := buildOf(&debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}); s != "devel" {
		t.Error(s)
	}
	if !compatible(Version(), Version()) || Version().Protocol < Version().Oldest {
		t.Error("this build does not work with itself")
	}
}
