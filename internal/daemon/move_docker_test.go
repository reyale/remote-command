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

func moved(t *testing.T, d *Daemon, q api.MoveRequest) api.MoveStatus {
	t.Helper()
	if r, err := d.Move(t.Context(), "a", q); err != nil || r.Old != nil {
		t.Fatal(r, err)
	}
	var s api.MoveStatus
	eventually(t, "the move ends", time.Minute, func() bool { s, _ = d.moveStatus("a"); return s.State != "working" })
	return s
}

func TestMoveToAnotherHost(t *testing.T) {
	from, c := live(t, "claude", "apikey")
	from.node, from.web.addr = "one", "127.0.0.1:0"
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
	if _, err := from.Move(t.Context(), "a", api.MoveRequest{Target: to.links.id()}); err == nil {
		t.Fatal("moved over another agent")
	}
	to.store.drop("a")
	if stateOf(t, from) != "running" {
		t.Fatal("a refused move stopped the agent")
	}

	if s := moved(t, from, api.MoveRequest{Target: to.links.id(), Keep: true}); s.State != "done" || !strings.Contains(s.Message, "It is on two now") {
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
	// Back again. The old copy is in the way, and has something of its own.
	sh(t, "docker", "exec", t2, "bash", "-c", `cd "$AGENT_DIR" && git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m both && echo newer > 'not saved.txt'`)
	git(t, r.Dir, "commit", "-q", "--allow-empty", "-m", "only here")
	home := from.links.id()
	ask := func() *api.Doomed {
		t.Helper()
		q, err := to.Move(t.Context(), "a", api.MoveRequest{Target: home})
		if err != nil || q.Old == nil {
			t.Fatalf("%+v %v", q, err)
		}
		return q.Old
	}
	old := ask()
	if old.Changes == 0 || old.CommitCount != 1 || !strings.Contains(old.Commits[0], "only here") || stateOf(t, to) != "running" {
		t.Errorf("%+v", old)
	}
	git(t, r.Dir, "commit", "-q", "--allow-empty", "-m", "since then")
	if q, err := to.Move(t.Context(), "a", api.MoveRequest{Target: home, Replace: old.Check}); err != nil || q.Old == nil {
		t.Errorf("replaced a copy that changed after the owner was asked: %+v %v", q, err)
	}
	if s := moved(t, to, api.MoveRequest{Target: home, Replace: ask().Check}); s.State != "done" {
		t.Fatalf("%+v", s)
	}
	ready(t, from)
	if got := session(t, c); got != id {
		t.Errorf("another conversation after coming back: %s", got)
	}
	got = sh(t, "docker", "exec", c, "bash", "-c", `cd "$AGENT_DIR" && cat 'not saved.txt' && git log --format=%s && stat -c %a ro && ls -A . ~ && ls ~/.claude/projects`)
	if !strings.HasPrefix(got, "newer\nboth\nfirst\n500\n") || strings.Contains(got, incoming) || strings.Contains(got, strings.TrimPrefix(n.Dir, "/")) {
		t.Errorf("came back with %q", got)
	}
	// This time the original was not to be kept.
	if _, ok := to.store.get("a"); ok || isDir(n.Dir) || !gone(t, "volume", "inspect", to.volume("a")) || !gone(t, "inspect", t2) {
		t.Error("the original was left behind")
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
	}, get: func(context.Context) (api.Agent, error) { return api.Agent{}, io.EOF }}
	if err := d.carry(t.Context(), r, img, &m, dest, &moveJob{}); err == nil {
		t.Error("half an agent was accepted")
	}
	if _, ok := to.store.get("a"); ok || isDir(to.cfg.CloneDir+"/a") || !gone(t, "volume", "inspect", to.volume("a")) {
		t.Error("the receiver kept half an agent")
	}
	// The same with an old copy there, which must survive.
	r2 := r
	r2.On, r2.Removed = false, true
	d.store.put(r2)
	sh(t, "touch", r.Dir+"/mine")
	p, err := d.Doomed(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	m.Replace = p.Check
	dest.send = func(ctx context.Context, ct string, body io.Reader) error {
		return d.Receive(ctx, "a", ct, &cut{body, 20000})
	}
	if err := d.carry(t.Context(), r, img, &m, dest, &moveJob{}); err == nil {
		t.Error("half an agent replaced the old copy")
	}
	if now, _ := d.store.get("a"); now != r2 {
		t.Errorf("%+v", now)
	}
	if got := sh(t, "ls", "-A", r.Dir); !strings.Contains(got, "mine") || strings.Contains(got, incoming) {
		t.Errorf("the old copy now has %q", got)
	}
	if got := sh(t, "docker", "run", "--rm", "-v", d.volume("a")+":/h", "--entrypoint", "sh", "agentctl/base:latest", "-c", "ls -A /h; cat /h/.agentctl/session"); !strings.Contains(got, id) || strings.Contains(got, incoming) {
		t.Errorf("its home now has %q", got)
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

func TestOriginalStaysIfInDoubt(t *testing.T) {
	d, _ := live(t, "claude", "apikey")
	r, _ := d.store.get("a")
	id, err := d.imageID(t.Context(), r.Image)
	if err != nil {
		t.Fatal(err)
	}
	r.Removed = true
	d.store.put(r)
	var m luggage
	if err := d.weigh(t.Context(), r, id, &m); err != nil {
		t.Fatal(err)
	}
	sh(t, "touch", r.Dir+"/new")
	if err := d.leaveNothing(t.Context(), r, id, m); err == nil || !isDir(r.Dir) {
		t.Errorf("deleted a folder with something new: %v", err)
	}
	sh(t, "rm", r.Dir+"/new")
	back := r
	back.Removed = false
	d.store.put(back)
	if err := d.leaveNothing(t.Context(), r, id, m); err == nil || !isDir(r.Dir) {
		t.Errorf("deleted an agent that was added again: %v", err)
	}
	d.store.put(r)
	if err := d.leaveNothing(t.Context(), r, id, m); err != nil || isDir(r.Dir) {
		t.Errorf("%v", err)
	}
	// One that does not come up at the other end.
	dest := destination{on: func(context.Context) error { return nil }, get: func(context.Context) (api.Agent, error) { return api.Agent{State: "failed"}, nil }}
	if err := d.arrives(t.Context(), dest); err == nil {
		t.Error("took a failed agent for one that runs")
	}
}
