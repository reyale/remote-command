package daemon

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

const testPassword = "correct horse"

// site starts a real HTTPS website and returns a browser-like client for it.
func site(t *testing.T) (*website, string, func() *http.Client) {
	t.Helper()
	d := newDaemon(t)
	d.node = "magus"
	d.web.addr = "127.0.0.1:0"
	if err := d.web.SetPassword(testPassword); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.web.stop)
	roots := x509.NewCertPool()
	roots.AddCert(root(t, d).cert)
	client := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Jar: jar, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}
	}
	return d.web, "https://127.0.0.1:" + cpuArg(float64(d.web.port)), client
}

func root(t *testing.T, d *Daemon) *authority {
	t.Helper()
	a, err := d.links.authority()
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func send(t *testing.T, c *http.Client, method, url, body string, headers ...string) (int, string) {
	t.Helper()
	r, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	resp, err := c.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func signIn(t *testing.T, c *http.Client, url, pw string) int {
	t.Helper()
	code, _ := send(t, c, "POST", url+"/login", `{"password":"`+pw+`"}`)
	return code
}

func TestWebNeedsSignIn(t *testing.T) {
	_, url, client := site(t)
	c := client()
	for _, x := range [][2]string{
		{"GET", "/v1/agents"}, {"GET", "/v1/host"}, {"GET", "/v1/nodes"}, {"GET", "/v1/all"}, {"GET", "/v1/notify"}, {"PUT", "/v1/notify/skip"},
		{"POST", "/v1/notify/on"}, {"POST", "/v1/notify/test"}, {"GET", "/v1/nodes/magus/events"},
		{"GET", "/v1/agents/a/sessions"}, {"PUT", "/v1/agents/a/session"}, {"PUT", "/v1/nodes/magus/agents/a/session"}, {"PUT", "/v1/nodes/magus/agents/a/state"}, {"PUT", "/v1/agents/a/state"}, {"POST", "/v1/agents/a/restart"},
		{"POST", "/v1/agents/a/input"}, {"POST", "/v1/nodes/magus/agents/a/input"},
		{"PUT", "/v1/agents/a/limits"}, {"GET", "/v1/agents/a/logs"},
		{"GET", "/v1/nodes/magus/repos"}, {"POST", "/v1/nodes/magus/agents/a/create"}, {"GET", "/v1/nodes/magus/agents/a/signin"},
		{"POST", "/v1/nodes/magus/agents/a/signin"}, {"DELETE", "/v1/nodes/magus/agents/a/signin"}, {"POST", "/v1/nodes/magus/agents/a/signin/code"},
		{"GET", "/v1/nodes/magus/agents/a/purge"}, {"POST", "/v1/nodes/magus/agents/a/purge"},
	} {
		if code, _ := send(t, c, x[0], url+x[1], `{}`); code != 401 {
			t.Errorf("%s %s without signing in: %d", x[0], x[1], code)
		}
	}
	if code := signIn(t, c, url, "wrong password"); code != 401 {
		t.Errorf("wrong password: %d", code)
	}
	if code := signIn(t, c, url, testPassword); code != 200 {
		t.Fatalf("right password: %d", code)
	}
	if code, _ := send(t, c, "GET", url+"/v1/agents", ""); code != 200 {
		t.Errorf("signed in: %d", code)
	}
	send(t, c, "POST", url+"/logout", "")
	if code, _ := send(t, c, "GET", url+"/v1/agents", ""); code != 401 {
		t.Errorf("after signing out: %d", code)
	}
}

func TestWebHidesOwnerOnlyCalls(t *testing.T) {
	_, url, client := site(t)
	c := client()
	signIn(t, c, url, testPassword)
	for _, x := range [][2]string{
		{"POST", "/v1/agents"}, {"DELETE", "/v1/agents/a"}, {"GET", "/v1/agents/a/setup?auth=apikey"},
		{"PUT", "/v1/agents/a/auth"}, {"GET", "/v1/agents/a/attach"}, {"PUT", "/v1/web/password"}, {"DELETE", "/v1/web"},
		{"POST", "/v1/link"}, {"POST", "/v1/join"}, {"POST", "/v1/leave"}, {"POST", "/v1/new-key"}, {"DELETE", "/v1/nodes/magus"},
		{"DELETE", "/v1/nodes/magus/agents/a"}, {"POST", "/v1/peer/check"},
		{"GET", "/v1/agents/a/purge"}, {"POST", "/v1/agents/a/purge"}, {"GET", "/v1/doctor"},
		{"PUT", "/v1/notify"},
	} {
		if code, _ := send(t, c, x[0], url+x[1], `{}`); code != 404 && code != 405 {
			t.Errorf("%s %s is reachable from the website: %d", x[0], x[1], code)
		}
	}
}

func TestWebNotifications(t *testing.T) {
	w, url, client := site(t)
	c := client()
	signIn(t, c, url, testPassword)
	w.d.notify.send(w.d, "blog", "done")
	host := url + "/v1/nodes/" + w.d.links.id()
	if code, body := send(t, c, "GET", host+"/events", ""); code != 200 || !strings.Contains(body, `"agent":"blog"`) {
		t.Errorf("%d %s", code, body)
	}
	if code, _ := send(t, c, "PUT", url+"/v1/notify/skip", `{"skip":["done"]}`); code != 200 {
		t.Errorf("choosing: %d", code)
	}
	for range 2 { // the second time it keeps the topic
		before := w.d.notify.target().URL
		if code, body := send(t, c, "POST", url+"/v1/notify/on", "{}"); code != 200 || before != "" && !strings.Contains(body, before) {
			t.Errorf("turning on: %d %s", code, body)
		}
	}
	if code, body := send(t, c, "GET", url+"/v1/notify", ""); code != 200 || !strings.Contains(body, `"skip":["done"]`) || !strings.Contains(body, "https://ntfy.sh/agentctl-") {
		t.Errorf("%d %s", code, body)
	}
}

func TestWebRefusesOtherSites(t *testing.T) {
	_, url, client := site(t)
	c := client()
	signIn(t, c, url, testPassword)
	for _, h := range [][]string{{"Origin", "https://evil.example"}, {"Sec-Fetch-Site", "cross-site"}} {
		if code, _ := send(t, c, "POST", url+"/v1/agents/a/restart", "", h...); code != 403 {
			t.Errorf("%v: %d", h, code)
		}
	}
}

func TestWebLimitsGuesses(t *testing.T) {
	_, url, client := site(t)
	c := client()
	for range maxFailures {
		signIn(t, c, url, "wrong password")
	}
	if code := signIn(t, c, url, testPassword); code != 429 {
		t.Errorf("after too many guesses: %d", code)
	}
}

func TestNewPasswordSignsEveryoneOut(t *testing.T) {
	w, url, client := site(t)
	c := client()
	signIn(t, c, url, testPassword)
	if err := w.SetPassword("another password"); err != nil {
		t.Fatal(err)
	}
	if code, _ := send(t, c, "GET", url+"/v1/agents", ""); code != 401 {
		t.Errorf("the old session still works: %d", code)
	}
	if w.SetPassword("short") == nil {
		t.Error("accepted a short password")
	}
}

func TestSessionsSurviveARestartAndHoldNoSecrets(t *testing.T) {
	w, url, client := site(t)
	c := client()
	signIn(t, c, url, testPassword)
	b, err := os.ReadFile(filepath.Join(w.d.cfg.Home, "web.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), testPassword) {
		t.Error("the password is stored in the clear")
	}
	again, err := openWebsite(w.d)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.state.Sessions) != 1 {
		t.Errorf("%d sessions after reopening", len(again.state.Sessions))
	}
	for _, f := range []string{"web.json", "ca.pem"} {
		if st, err := os.Stat(filepath.Join(w.d.cfg.Home, f)); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, st.Mode(), err)
		}
	}
}

func TestWebOff(t *testing.T) {
	w, url, client := site(t)
	if err := w.Off(); err != nil {
		t.Fatal(err)
	}
	if _, err := client().Get(url); err == nil {
		t.Error("still answering")
	}
	if w.Status().On {
		t.Error("still reported as on")
	}
}

func TestRootCannotVouchForOtherSites(t *testing.T) {
	w, _, _ := site(t)
	roots := x509.NewCertPool()
	ca := root(t, w.d)
	roots.AddCert(ca.cert)
	check := func(name string, ip net.IP) error {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		c := &x509.Certificate{SerialNumber: serial(), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
		host := name
		if ip != nil {
			c.IPAddresses, host = []net.IP{ip}, ip.String()
		} else {
			c.DNSNames = []string{name}
		}
		der, err := x509.CreateCertificate(rand.Reader, c, ca.cert, &key.PublicKey, ca.key)
		if err != nil {
			t.Fatal(err)
		}
		leaf, _ := x509.ParseCertificate(der)
		_, err = leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: host})
		return err
	}
	for _, ok := range []string{"magus", "magus.local"} {
		if err := check(ok, nil); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	if err := check("", net.IPv4(192, 168, 1, 5)); err != nil {
		t.Errorf("private address: %v", err)
	}
	if check("claude.ai", nil) == nil || check("", net.IPv4(8, 8, 8, 8)) == nil {
		t.Error("the root can vouch for a public site")
	}
}

func TestPrivateAddresses(t *testing.T) {
	for ip, want := range map[string]bool{
		"192.168.1.20": true, "10.1.2.3": true, "127.0.0.1": true, "100.100.1.1": true, "::1": true, "fe80::1": true,
		"::ffff:192.168.1.5": true, "8.8.8.8": false, "172.32.0.1": false, "2001:db8::1": false, "::ffff:8.8.8.8": false,
	} {
		if got := isPrivate(net.ParseIP(ip)); got != want {
			t.Errorf("%s: %v", ip, got)
		}
	}
}

func TestTokens(t *testing.T) {
	w, url, client := site(t)
	tok, err := w.d.tokens.add("nightly")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.d.tokens.add("nightly"); err == nil {
		t.Error("two tokens of one name")
	}
	if b, _ := os.ReadFile(w.d.tokens.path); strings.Contains(string(b), tok.Token) {
		t.Error("the token itself is kept")
	}
	agent := "/v1/nodes/magus/agents/a"
	auth := []string{"Authorization", "Bearer " + tok.Token}
	for _, x := range []struct {
		method, path, body string
		code               int
		says               string
	}{
		{"GET", "/v1/all", "", 200, `"name":"magus"`},
		{"GET", "/v1/nodes/magus/events", "", 200, "[]"},
		{"GET", agent, "", 400, "no agent"}, // these get as far as looking for it
		{"PUT", agent + "/state", `{"state":"on"}`, 400, "no agent"},
		{"POST", agent + "/restart", "", 400, "no agent"},
		{"POST", agent + "/input", `{"text":"hi"}`, 400, "no agent"},
		{"POST", agent + "/job", `{"text":"hi"}`, 400, "no agent"}, {"GET", agent + "/job", "", 400, "no agent"},
		{"POST", agent + "/input", `{"key":"enter"}`, 400, "not press keys"},
		{"GET", "/v1/hosts/magus/events", "", 200, "[]"}, // the paths' old name, with the same limits
		{"PUT", "/v1/hosts/magus/agents/a/state", `{"state":"on"}`, 400, "no agent"},
		{"GET", "/v1/hosts/magus/agents/a/logs", "", 403, ""}, {"GET", "/v1/hosts", "", 403, ""}, {"GET", "/v1/hostsmagus/events", "", 403, ""},
		{"GET", agent + "/logs", "", 403, ""}, {"POST", agent + "/purge", "{}", 403, ""}, {"DELETE", agent, "", 403, ""},
		{"POST", agent + "/move", "{}", 403, ""}, {"POST", agent + "/create", "{}", 403, ""}, {"PUT", agent + "/limits", "{}", 403, ""},
		{"PUT", "/v1/notify/skip", "{}", 403, ""}, {"GET", "/v1/notify", "", 403, ""}, {"GET", "/v1/tokens", "", 403, ""}, {"POST", "/v1/tokens", "{}", 403, ""},
	} {
		if code, body := send(t, client(), x.method, url+x.path, x.body, auth...); code != x.code || !strings.Contains(body, x.says) {
			t.Errorf("%s %s: %d %s", x.method, x.path, code, body)
		}
	}
	// Signing in to the website gives no way to make tokens, nor to pass off a bad one.
	c := client()
	signIn(t, c, url, testPassword)
	if code, _ := send(t, c, "POST", url+"/v1/tokens", `{"name":"x"}`); code != 404 && code != 405 {
		t.Errorf("made a token from the website: %d", code)
	}
	for _, bad := range []string{"Bearer " + tok.Token + "x", "Bearer ", "Basic x", "Bearer agentctl_"} {
		if code, _ := send(t, c, "GET", url+"/v1/all", "", "Authorization", bad); code != 401 {
			t.Errorf("%q: %d", bad, code)
		}
	}
	if again, err := openTokens(w.d.cfg.Home); err != nil || !again.valid(tok.Token) {
		t.Errorf("forgotten after a restart: %v", err)
	}
	if err := w.d.tokens.remove("nightly"); err != nil {
		t.Fatal(err)
	}
	if code, _ := send(t, client(), "GET", url+"/v1/all", "", auth...); code != 401 {
		t.Errorf("a deleted token still works: %d", code)
	}
}

func TestIdle(t *testing.T) {
	for word, ok := range map[string]bool{"ready": true, "done": true, "error": true, "working": false, "waiting": false, "unanswered": false, "": false} {
		if err := idle(record{Name: "a", Type: "claude"}, word); (err == nil) != ok {
			t.Errorf("%q: %v", word, err)
		}
	}
	if idle(record{Name: "a", Type: "codex"}, "ready") == nil {
		t.Error("codex reports nothing")
	}
}

func TestWork(t *testing.T) {
	w, url, client := site(t)
	d := w.d
	now := time.Now()
	copying := &moveJob{to: "robo", target: "x", state: "working", message: "Copying it to robo", copying: true, total: 9 << 20, started: now}
	copying.copied.Store(3 << 20)
	d.moves = map[string]*moveJob{"a": copying, "b": {state: "done", started: now.Add(-3 * time.Hour), ended: now.Add(-2 * time.Hour)}}
	d.jobs.all["c"] = &job{Job: api.Job{Text: strings.Repeat("é", 300), State: api.JobFailed, Note: "why", Started: now.Add(-time.Minute), Ended: now}}
	failed := &build{started: now.Add(-time.Hour), done: make(chan struct{}), err: errors.New("x"), ended: now}
	close(failed.done)
	d.builds.last["node"] = failed
	got := d.Work()
	if len(got) != 3 || got[0].Name != "a" || got[0].DoneMB != 3 || got[0].TotalMB != 9 || got[0].Target != d.links.id() || !got[0].Ended.IsZero() ||
		got[1].Message != "why" || len([]rune(got[1].Text)) != 201 || got[2].State != "failed" {
		t.Errorf("%+v", got)
	}
	d.says(copying, "Starting it")
	if x := d.Work()[0]; x.TotalMB != 0 || x.Message != "Starting it" {
		t.Errorf("after copying: %+v", x)
	}
	c := client()
	if code, _ := send(t, c, "GET", url+"/v1/nodes/magus/work", ""); code != 401 {
		t.Errorf("without signing in: %d", code)
	}
	signIn(t, c, url, testPassword)
	if code, body := send(t, c, "GET", url+"/v1/nodes/magus/work", ""); code != 200 || !strings.Contains(body, `"to":"robo"`) {
		t.Errorf("%d %s", code, body)
	}
}
