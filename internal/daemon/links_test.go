package daemon

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// member starts a daemon that can be linked, with an agent that is off.
func member(t *testing.T, name string) *Daemon {
	t.Helper()
	d := newDaemon(t)
	d.node = name
	d.web.addr = "127.0.0.1:0"
	d.store.put(record{Name: "blog", Type: "claude", Auth: "apikey", MemoryMB: 512, CPUs: 1})
	t.Cleanup(d.web.stop)
	return d
}

func link(t *testing.T, a, b *Daemon) {
	t.Helper()
	c, err := a.links.code()
	if err != nil {
		t.Fatal(err)
	}
	if name, err := b.links.join(t.Context(), c.Code); err != nil || name != a.node {
		t.Fatalf("join: %q %v", name, err)
	}
}

// local makes a call as the command line on d's host would.
func local(d *Daemon, method, path, body string) (int, string) {
	w := httptest.NewRecorder()
	d.localHandler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w.Code, w.Body.String()
}

func linkStatus(d *Daemon, name string) string {
	for _, h := range d.found.Nodes(time.Now()) {
		if h.Name == name {
			return h.Status
		}
	}
	return ""
}

func memoryOf(d *Daemon) int64 { r, _ := d.store.get("blog"); return r.MemoryMB }

func TestLinkedHostsControlEachOther(t *testing.T) {
	a, b, c := member(t, "one"), member(t, "two"), member(t, "three")
	link(t, a, b)
	link(t, b, c) // any linked host can make a code
	for range 2 { // three hears of one from two, then calls it
		c.links.checkAll(t.Context())
	}
	for _, x := range []struct{ from, to *Daemon }{{a, b}, {b, a}, {b, c}, {c, a}, {a, c}} {
		x.to.store.put(record{Name: "blog", Type: "claude", Auth: "apikey", MemoryMB: 512, CPUs: 1})
		code, body := local(x.from, "PUT", "/v1/nodes/"+x.to.node+"/agents/blog/limits", `{"memory_mb":300}`)
		if code != 200 || memoryOf(x.to) != 300 {
			t.Errorf("%s to %s: %d %s", x.from.node, x.to.node, code, body)
		}
	}
	// Errors from the owning host come back as they are.
	if code, body := local(a, "PUT", "/v1/nodes/two/agents/nope/limits", `{"memory_mb":300}`); code != 400 || !strings.Contains(body, "no agent called") {
		t.Errorf("unknown agent: %d %s", code, body)
	}
	if code, _ := local(a, "PUT", "/v1/nodes/nope/agents/blog/limits", `{"memory_mb":300}`); code != 400 {
		t.Errorf("unknown host: %d", code)
	}
	// A host's own name works too.
	if code, _ := local(a, "PUT", "/v1/nodes/one/agents/blog/limits", `{"memory_mb":400}`); code != 200 || memoryOf(a) != 400 {
		t.Errorf("own name: %d", code)
	}
}

func TestCodesWorkOnce(t *testing.T) {
	a, b, c := member(t, "one"), member(t, "two"), member(t, "three")
	k, err := a.links.code()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.links.join(t.Context(), k.Code); err != nil {
		t.Fatal(err)
	}
	if _, err := c.links.join(t.Context(), k.Code); err == nil || c.links.active() {
		t.Error("a code worked twice")
	}
	k, _ = a.links.code()
	for h := range a.links.codes {
		a.links.codes[h] = time.Now().Add(-time.Second)
	}
	if _, err := c.links.join(t.Context(), k.Code); err == nil {
		t.Error("an expired code worked")
	}
	d := member(t, "two")
	k, _ = a.links.code()
	if _, err := d.links.join(t.Context(), k.Code); err == nil {
		t.Error("two hosts with one name were linked")
	}
	if _, err := b.links.join(t.Context(), k.Code); err == nil {
		t.Error("a linked host joined again")
	}
}

func TestJoinRefusesTheWrongHost(t *testing.T) {
	a, fake, b := member(t, "one"), member(t, "fake"), member(t, "two")
	k, _ := a.links.code()
	f, _ := fake.links.code()
	secret, fp, _, _ := parseCode(k.Code)
	_, _, addrs, _ := parseCode(f.Code)
	conn, err := tls.Dial("tcp", addrs[0], &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	// A code for "one" whose address leads to "fake".
	_, port, _ := net.SplitHostPort(addrs[0])
	bad := makeCode(secret, fp, port)
	if _, err := b.links.join(t.Context(), bad); err == nil || !strings.Contains(err.Error(), "not the host that made this code") {
		t.Errorf("joined an impostor: %v", err)
	}
	if len(a.links.codes) != 1 {
		t.Error("the code was used up")
	}
}

func makeCode(secret, fp []byte, port string) string {
	n, _ := strconv.Atoi(port)
	b := append(append([]byte{}, secret...), fp...)
	b = append(b, byte(n>>8), byte(n), 127, 0, 0, 1)
	return codePrefix + base64.RawURLEncoding.EncodeToString(b)
}

func TestOnlyLinkedHostsMayCall(t *testing.T) {
	a, b, stranger := member(t, "one"), member(t, "two"), member(t, "stranger")
	link(t, a, b)
	if _, err := stranger.links.code(); err != nil { // linked, but with another key
		t.Fatal(err)
	}
	target := b.links.known()[0]
	if target.Name != "one" {
		t.Fatal(target)
	}
	if code, _, err := stranger.links.send(t.Context(), target, "PUT", "/v1/agents/blog/limits", []byte(`{"memory_mb":300}`)); err == nil {
		t.Errorf("a stranger got through: %d", code)
	}
	// Asking for the host by its internal name without a certificate.
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: target.ID + peerDomain}}}
	if _, _, err := request(t.Context(), c, "PUT", "https://127.0.0.1:"+cpuArg(float64(target.Port))+"/v1/agents/blog/limits", nil); err == nil {
		t.Error("no certificate was needed")
	}
	if memoryOf(a) != 512 {
		t.Error("the agent was changed")
	}
	// A linked host may not ask for anything that runs in a terminal or adds agents.
	for _, x := range [][2]string{{"GET", "/v1/agents/blog/attach"}, {"GET", "/v1/agents/blog/setup"}, {"POST", "/v1/agents"}, {"PUT", "/v1/agents/blog/auth"}, {"POST", "/v1/link"}} {
		if code, _, err := b.links.send(t.Context(), target, x[0], x[1], []byte(`{}`)); err != nil || (code != 404 && code != 405) {
			t.Errorf("%v: %d %v", x, code, err)
		}
	}
	// The command goes to the right host or nowhere: here the address is wrong.
	wrong := target
	wrong.ID = strings.Repeat("0", 32)
	if _, _, err := b.links.send(t.Context(), wrong, "PUT", "/v1/agents/blog/limits", []byte(`{"memory_mb":300}`)); err == nil {
		t.Error("a host answered for another ID")
	}
}

func TestLeaveAndNewKey(t *testing.T) {
	a, b, c := member(t, "one"), member(t, "two"), member(t, "three")
	link(t, a, b)
	link(t, a, c)
	if err := b.links.leave(t.Context()); err != nil {
		t.Fatal(err)
	}
	if linkStatus(a, "two") != "" {
		t.Error("a host that left is still listed")
	}
	if code, _ := local(b, "PUT", "/v1/nodes/one/agents/blog/limits", `{"memory_mb":300}`); code == 200 {
		t.Error("a host that left can still call")
	}
	// "one" made the first key. After a new one, "three" is out, even on the
	// connection it already has open.
	if err := a.links.newKey(); err != nil {
		t.Fatal(err)
	}
	if code, _ := local(c, "PUT", "/v1/nodes/one/agents/blog/limits", `{"memory_mb":300}`); code == 200 || memoryOf(a) != 512 {
		t.Error("the old key still works")
	}
	c.links.checkAll(t.Context())
	if got := linkStatus(c, "one"); got != "not linked" {
		t.Errorf("status after a new key: %q", got)
	}
	if err := c.links.leave(t.Context()); err != nil {
		t.Fatal(err)
	}
	link(t, a, c)
	if got := linkStatus(a, "three"); got != "online" {
		a.links.checkAll(t.Context())
		if got = linkStatus(a, "three"); got != "online" {
			t.Errorf("linked again: %q", got)
		}
	}
	// The host that made the key must not keep it after leaving.
	before := root(t, a).pem
	if err := a.links.leave(t.Context()); err != nil {
		t.Fatal(err)
	}
	if string(root(t, a).pem) == string(before) {
		t.Error("the key was kept after leaving")
	}
}

func TestLinksSurviveARestart(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	link(t, a, b)
	again, err := New(b.cfg)
	if err != nil {
		t.Fatal(err)
	}
	again.node = "two"
	if hs := again.links.known(); len(hs) != 1 || hs[0].Name != "one" {
		t.Fatalf("%+v", hs)
	}
	again.links.checkAll(t.Context())
	if got := linkStatus(again, "one"); got != "online" {
		t.Errorf("after a restart: %q", got)
	}
	if st, err := os.Stat(filepath.Join(b.cfg.Home, "links.json")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("links.json: %v %v", st, err)
	}
	a.web.stop()
	again.links.checkAll(t.Context())
	if got := linkStatus(again, "one"); got != "offline" {
		t.Errorf("after it went away: %q", got)
	}
	if code, body := local(again, "PUT", "/v1/nodes/one/agents/blog/limits", `{"memory_mb":300}`); code != 502 || !strings.Contains(body, "nothing was changed") {
		t.Errorf("command to a host that is away: %d %s", code, body)
	}
	if err := again.links.forget("one"); err != nil || linkStatus(again, "one") != "" {
		t.Errorf("forget: %v", err)
	}
}

func TestPasswordIsShared(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	if err := b.web.SetPassword("password of two"); err != nil {
		t.Fatal(err)
	}
	link(t, a, b) // "one" has none, so it gets the one of "two"
	if !a.web.Status().On {
		t.Fatal("the password did not reach the other host")
	}
	if err := a.web.SetPassword(testPassword); err != nil {
		t.Fatal(err)
	}
	a.links.checkAll(t.Context())
	if !reflect.DeepEqual(a.web.password(), b.web.password()) {
		t.Error("the new password did not spread")
	}
	if err := b.web.Off(); err != nil {
		t.Fatal(err)
	}
	b.links.checkAll(t.Context())
	if a.web.Status().On || a.web.httpsPort() == 0 {
		t.Error("web off should turn off the site everywhere but keep the port for linked hosts")
	}
}

func TestStatusMessages(t *testing.T) {
	as := []api.Agent{
		{Name: "blog", Type: "claude", State: "running", On: true, RemoteControl: true, Activity: api.ActivityWaiting, UsedCPUs: 1.25, UsedMemoryMB: 3000},
		{Name: "x", Type: "agy", State: "needs setup"},
		{Name: "y", Type: "claude", State: "running", On: true, Activity: api.ActivityError},
	}
	p := encodeStatus(hostID{7}, 99, as)
	id, rev, got, ok := decodeStatus(p)
	if !ok || id != (hostID{7}) || rev != 99 || !reflect.DeepEqual(got, as) {
		t.Errorf("%v %d %+v %v", id, rev, got, ok)
	}
	if _, ok := decodeBeat(append(p, make([]byte, 96)...)); ok {
		t.Error("a status was taken for an announcement")
	}
	if _, _, old, ok := decodeStatus(p[:len(p)-18]); !ok || len(old) != 3 || old[0].UsedCPUs != 0 {
		t.Errorf("without usage, as from an older version: %+v %v", old, ok)
	}
	for n := range len(p) - 18 {
		if _, _, _, ok := decodeStatus(p[:n]); ok {
			t.Errorf("accepted the first %d bytes", n)
		}
	}
	var many []api.Agent
	for range 1000 {
		many = append(many, as[0])
	}
	if p := encodeStatus(hostID{}, 1, many); len(p) > 2*maxStatus {
		t.Errorf("%d bytes", len(p))
	}
}

func FuzzDecodeStatus(f *testing.F) {
	f.Add(encodeStatus(hostID{1}, 1, []api.Agent{{Name: "blog", Type: "claude", State: "running"}}))
	f.Fuzz(func(t *testing.T, p []byte) {
		if _, _, as, ok := decodeStatus(p); ok {
			for _, a := range as {
				if !nameOK(a.Name) {
					t.Errorf("bad name %q", a.Name)
				}
			}
		}
	})
}

func TestBroadcastStatusIsOnlyForDisplay(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	link(t, a, b)
	a.links.checkAll(t.Context())
	id := b.links.id()
	c := a.links.contacts[id]
	c.agents, c.rev = []api.Agent{{Name: "blog", State: "off", MemoryMB: 512}}, 100
	say := func(rev int64, state string) string {
		a.links.heardStatus(id, rev, []api.Agent{{Name: "blog", State: state}})
		return c.agents[0].State
	}
	if say(99, "failed") != "off" {
		t.Error("an old message was used")
	}
	if say(101, "running") != "running" || c.agents[0].MemoryMB != 512 {
		t.Error("a new message was not used, or it lost the details")
	}
	if c.rev != 100 {
		t.Error("a broadcast must not hold back the next real check")
	}
	for len(a.links.wake) > 0 {
		<-a.links.wake
	}
	c.agents[0].Auth = "apikey"
	if say(102, "off"); len(a.links.wake) != 0 {
		t.Error("an ordinary change needs no extra check")
	}
	a.links.heardStatus(id, 103, []api.Agent{{Name: "blog", State: "off"}, {Name: "new", State: "running"}})
	if len(a.links.wake) != 1 {
		t.Error("a new agent's details were not asked for")
	}
	a.links.heardStatus("someone else", 500, []api.Agent{{Name: "blog"}})
	if len(a.links.contacts) != 1 {
		t.Error("a host that is not linked was listed")
	}
}

func TestCheckRepliesAllowNewFields(t *testing.T) {
	var m checkMessage
	if err := json.Unmarshal([]byte(`{"host":{"name":"x"},"something_new":1}`), &m); err != nil || m.Host.Name != "x" {
		t.Error(err)
	}
}
