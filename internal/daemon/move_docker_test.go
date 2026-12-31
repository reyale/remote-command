//go:build docker

package daemon

import (
	"context"
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

func moved(t *testing.T, d *Daemon, target string) api.MoveStatus {
	t.Helper()
	if err := d.Move(t.Context(), "a", target); err != nil {
		t.Fatal(err)
	}
	var s api.MoveStatus
	eventually(t, "the move ends", time.Minute, func() bool { s, _ = d.moveStatus("a"); return s.State != "working" })
	return s
}

func TestMoveToAnotherHost(t *testing.T) {
	from, c := live(t, "claude", "apikey")
	from.host, from.web.addr = "one", "127.0.0.1:0"
	to := member(t, "two")
	to.cfg.Prefix, to.cfg.Owner = from.cfg.Prefix+"to-", from.cfg.Owner+"-to"
	t.Cleanup(from.web.stop)
	t.Cleanup(func() {
		exec.Command("docker", "rm", "-f", to.cname("a")).Run()
		exec.Command("docker", "volume", "rm", to.volume("a")).Run()
	})
	t.Cleanup(func() { // the test's own clean-up stops at read-only folders
		deleteTree(from.cfg.CloneDir)
		deleteTree(to.cfg.CloneDir)
	})
	link(t, from, to)
	from.links.checkAll(t.Context())

	on(t, from)
	id := session(t, c)
	r, _ := from.store.get("a")
	// Work that is not committed, odd names, links, modes, and a large file.
	sh(t, "docker", "exec", c, "bash", "-c", `cd "$AGENT_DIR" && echo draft > 'not saved.txt' && ln -s 'not saved.txt' link && ln 'not saved.txt' hard &&
		mkdir -p ro/$'new\nline' && echo x > ro/f && chmod 500 ro && head -c 30000000 /dev/urandom > big && sha256sum big > ~/sum &&
		mkdir -p ~/.claude/projects/$(pwd | tr -c 'a-zA-Z0-9\n' -) && echo '{}' > ~/.claude/projects/$(pwd | tr -c 'a-zA-Z0-9\n' -)/`+id+`.jsonl && rm -r ~/.claude/projects/p &&
		echo '{"projects":{"'"$AGENT_DIR"'":{"hasTrustDialogAccepted":true},"/other":{}}}' > ~/.claude.json`)

	// A move that is refused leaves everything as it was.
	busy := record{Name: "a", Type: "claude", Auth: "apikey", MemoryMB: 512, CPUs: 1}
	to.store.put(busy)
	if err := from.Move(t.Context(), "a", to.links.id()); err == nil {
		t.Fatal("moved over another agent")
	}
	to.store.drop("a")
	if stateOf(t, from) != "running" {
		t.Fatal("a refused move stopped the agent")
	}

	if s := moved(t, from, to.links.id()); s.State != "done" || !strings.Contains(s.Message, "It is on two now") {
		t.Fatalf("%+v", s)
	}
	ready(t, to)
	n, _ := to.store.get("a")
	if n.Dir == r.Dir || n.Auth != "apikey" || n.MemoryMB != 512 || !n.On {
		t.Errorf("%+v", n)
	}
	if old, _ := from.store.get("a"); !old.Removed || old.On || old.Moving {
		t.Errorf("the old one: %+v", old)
	}
	if !gone(t, "inspect", from.cname("a")) {
		t.Error("the old container is still there")
	}
	t2 := to.cname("a")
	if got := session(t, t2); got != id {
		t.Errorf("another conversation: %s, was %s", got, id)
	}
	if got := lastCall(t, t2); !strings.Contains(got, "--resume "+id) {
		t.Errorf("it did not resume: %s", got)
	}
	got := sh(t, "docker", "exec", t2, "bash", "-c", `cd "$AGENT_DIR" && cat 'not saved.txt' && readlink link && stat -c '%a %h' ro hard && ls ro | wc -l && sha256sum -c ~/sum && git status --short | wc -l &&
		jq -r '.projects | keys[]' ~/.claude.json && cat ~/.agentctl/apikey && ls ~/.claude/projects`)
	for _, want := range []string{"draft\nnot saved.txt\n500 ", " 2\n", "big: OK", n.Dir + "\n", "/other", "sk-test-key"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	if strings.Contains(got, r.Dir+"\n") {
		t.Errorf("still knows the old folder: %s", got)
	}
	// Back again only once the old copy is gone.
	if err := to.Move(t.Context(), "a", from.links.id()); err == nil || !strings.Contains(err.Error(), "--purge") {
		t.Errorf("%v", err)
	}
}

func TestMoveThatFailsIsUndone(t *testing.T) {
	d, c := live(t, "claude", "apikey")
	on(t, d)
	id := session(t, c)
	r, _ := d.store.get("a")
	img, err := d.imageID(t.Context(), r.Image)
	if err != nil {
		t.Fatal(err)
	}
	// The daemon stops while an agent is on the move.
	r.Moving = true
	d.store.put(r)
	if err := d.stop(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if stateOf(t, d) != "moving" {
		t.Error(stateOf(t, d))
	}
	if err := d.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	ready(t, d)
	if got := session(t, c); got != id {
		t.Errorf("another conversation: %s", got)
	}
	// The receiver gets less than was sent.
	to := member(t, "two")
	to.cfg.Prefix, to.cfg.Owner = d.cfg.Prefix+"to-", d.cfg.Owner+"-to"
	r.Moving = false
	d.stop(t.Context(), "a")
	m := luggage{Type: "claude", Auth: "apikey", Dir: r.Dir, Image: d.imageName(r.Image), MemoryMB: 512, CPUs: 1}
	dest := destination{name: "two", send: func(ctx context.Context, ct string, body io.Reader) error {
		return to.Receive(ctx, "a", ct, &cut{body, 20000})
	}, has: func(context.Context) bool { return false }}
	if err := d.carry(t.Context(), r, img, m, dest, &moveJob{}); err == nil {
		t.Error("half an agent was accepted")
	}
	if _, ok := to.store.get("a"); ok || isDir(to.cfg.CloneDir+"/a") || !gone(t, "volume", "inspect", to.volume("a")) {
		t.Error("the receiver kept half an agent")
	}
}

// cut is a stream that ends too early.
type cut struct {
	r    io.Reader
	left int
}

func (c *cut) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	n, err := c.r.Read(p[:min(len(p), c.left)])
	c.left -= n
	return n, err
}
