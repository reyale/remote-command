package daemon

import (
	"bufio"
	"crypto/tls"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// commandLine is what the command line on d's host uses.
func commandLine(t *testing.T, d *Daemon) *api.Client {
	t.Helper()
	dir, err := os.MkdirTemp("", "sock") // t.TempDir can be too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "s"))
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{Handler: d.localHandler()}
	go s.Serve(l)
	t.Cleanup(func() { s.Close() })
	return api.NewClient(filepath.Join(dir, "s"))
}

var asksForTerminal = []string{"Connection", "Upgrade", "Upgrade", api.TerminalUpgrade}

func TestOnlyLinkedHostsGetTerminals(t *testing.T) {
	w, url, client := site(t)
	w.d.store.put(record{Name: "blog", Type: "claude", Auth: "apikey", MemoryMB: 512, CPUs: 1})
	tok, err := w.d.tokens.add("x")
	if err != nil {
		t.Fatal(err)
	}
	signedIn := client()
	signIn(t, signedIn, url, testPassword)
	for _, path := range []string{"/v1/agents/blog/terminal", "/v1/nodes/magus/agents/blog/terminal", "/v1/hosts/magus/agents/blog/terminal", "/v1/nodes/magus/agents/blog/terminal/"} {
		for who, x := range map[string]struct {
			c    *http.Client
			more []string
		}{"nobody": {client(), nil}, "the website": {signedIn, nil}, "a token": {client(), []string{"Authorization", "Bearer " + tok.Token}}} {
			if code, body := send(t, x.c, "POST", url+path, "", append(slices.Clone(asksForTerminal), x.more...)...); code < 400 || strings.Contains(body, "off") {
				t.Errorf("%s got %d %s for %s", who, code, body, path)
			}
		}
	}
	// Even if a call for it were added by mistake.
	r, _ := http.NewRequest("POST", "/v1/agents/blog/terminal", nil)
	r.Header.Set("Upgrade", api.TerminalUpgrade)
	r.TLS = &tls.ConnectionState{}
	k := &kept{code: 200, header: http.Header{}}
	w.d.Handler().ServeHTTP(k, r)
	if k.code != http.StatusForbidden {
		t.Errorf("without a certificate: %d %s", k.code, k.body.String())
	}
}

func TestTerminalNeedsAnAgentThatIsOn(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	link(t, a, b)
	a.links.checkAll(t.Context())
	c := commandLine(t, a)
	for name, want := range map[string]string{
		"two/blog": "blog: ", "two/nope": "no agent called", "two/..%2Fpeer": "no agent called", "two/a;id": "no agent called", "two/--privileged": "no agent called", "nowhere/blog": "no node called",
	} {
		if _, err := c.Terminal(name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := b.terminals.Load(); n != 0 {
		t.Errorf("%d are counted as open", n)
	}
	h, _, _ := a.links.find("two")
	if code, body, err := a.links.send(t.Context(), h, "POST", "/v1/agents/blog/terminal", []byte(`{"argv":["id"]}`)); err != nil || code != 400 || !strings.Contains(string(body), "upgrade") {
		t.Errorf("as a plain call: %d %s %v", code, body, err)
	}
}

// pipeTerminal shows cmd at the other end of a pipe.
func pipeTerminal(t *testing.T, cmd *exec.Cmd) (*api.Frames, chan bool) {
	t.Helper()
	near, far := net.Pipe()
	cut := make(chan bool, 1)
	go func() {
		f := api.NewFrames(far, bufio.NewReader(far))
		c, err := show(f, cmd, 100, 40)
		if err != nil {
			t.Error(err)
		}
		f.Close()
		cut <- c
	}()
	f := api.NewFrames(near, bufio.NewReader(near))
	t.Cleanup(f.Close)
	return f, cut
}

func waitFor(t *testing.T, f *api.Frames, what string) {
	t.Helper()
	got := ""
	for !strings.Contains(got, what) {
		kind, b, err := f.Receive()
		if err != nil || kind == api.FrameEnd {
			t.Fatalf("no %q in %q: %v", what, got, err)
		}
		got += string(b)
	}
}

func TestShowACommandsTerminal(t *testing.T) {
	f, cut := pipeTerminal(t, exec.Command("sh", "-c", `stty size; read x; echo "got $x"; read x; stty size; exit 3`))
	waitFor(t, f, "40 100")
	f.Send(api.FrameData, []byte("hello\r"))
	waitFor(t, f, "got hello")
	f.Send('?', []byte("a later version's"))
	f.Send(api.FrameSize, []byte("bad"))
	f.Send(api.FrameSize, api.Size(120, 50))
	f.Send(api.FrameData, []byte("\r"))
	waitFor(t, f, "50 120")
	for {
		kind, b, err := f.Receive()
		if err != nil {
			t.Fatal(err)
		}
		if kind == api.FrameEnd {
			if b[0] != 1 {
				t.Error("a failure was passed on as success")
			}
			break
		}
	}
	if <-cut {
		t.Error("it ended by itself")
	}

	cmd := exec.Command("sleep", "600")
	f, cut = pipeTerminal(t, cmd)
	time.Sleep(100 * time.Millisecond)
	f.Close()
	select {
	case c := <-cut:
		if !c || cmd.ProcessState == nil {
			t.Error("the command outlived its connection")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a cut connection was not noticed")
	}
}

func TestTerminalEndsWithTheLink(t *testing.T) {
	ended := make(chan struct{})
	ok := make(chan bool, 3)
	ok <- true
	ok <- false
	stop := whileTrusted(func() bool { return <-ok }, func() { close(ended) })
	defer stop()
	select {
	case <-ended:
	case <-time.After(5 * trustInterval):
		t.Fatal("it went on")
	}
}
