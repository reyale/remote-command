//go:build docker

package daemon

// These tests run real containers with stand-in CLIs:
//   agentctl image update && go test -tags docker ./internal/daemon

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/reyale/remote-command/images/base"
	"github.com/reyale/remote-command/internal/api"
)

const (
	testImage = "agentctl/test:latest"
	llmImage  = "agentctl/test-llm:latest" // the real CLIs, with agy using a scripted API
)

func TestMain(m *testing.M) {
	if out, err := exec.Command("docker", "build", "-q", "-t", testImage, "testdata").CombinedOutput(); err != nil {
		fmt.Printf("building the test image: %v\n%s", err, out)
		os.Exit(1)
	}
	p := exec.Command("docker", "build", "-q", "-t", llmImage, "-")
	p.Stdin = strings.NewReader("FROM " + DefaultImage + "\nENV GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:9000\n")
	if out, err := p.CombinedOutput(); err != nil {
		fmt.Printf("building the test image: %v\n%s", err, out)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func sh(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func eventually(t *testing.T, what string, limit time.Duration, f func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out waiting until %s", what)
}

// live makes a daemon with one agent that is set up, and removes it afterwards.
func live(t *testing.T, typ, auth string) (*Daemon, string) {
	t.Helper()
	return liveImage(t, typ, auth, testImage)
}

func liveImage(t *testing.T, typ, auth, image string) (*Daemon, string) {
	t.Helper()
	d := newDaemon(t)
	id := strings.ToLower(rand.Text()[:12])
	d.cfg.Prefix, d.cfg.Owner = "agentctl-test-"+id+"-", "test-"+id
	src := filepath.Join(t.TempDir(), "src")
	sh(t, "git", "init", "-q", src)
	sh(t, "git", "-C", src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "first")
	t.Cleanup(func() {
		exec.Command("docker", "rm", "-f", d.cname("a")).Run()
		exec.Command("docker", "volume", "rm", d.volume("a")).Run()
	})
	if err := d.Add(t.Context(), api.AddRequest{Name: "a", Type: typ, Repo: src, Image: image, MemoryMB: 512, CPUs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetState(t.Context(), "a", "on"); err == nil {
		t.Fatal("turned on before setup")
	}
	c, err := d.SetupCommand(t.Context(), "a", auth)
	if err != nil {
		t.Fatal(err)
	}
	p := exec.Command(c.Argv[0], c.Argv[1:]...)
	p.Stdin = strings.NewReader("sk-test-key\n")
	if out, err := p.CombinedOutput(); err != nil {
		t.Fatalf("setup: %v\n%s", err, out)
	} else if strings.Contains(string(out), "sk-test-key") {
		t.Fatal("setup printed the API key")
	}
	if err := d.SetAuth("a", auth); err != nil {
		t.Fatal(err)
	}
	return d, d.cname("a")
}

func on(t *testing.T, d *Daemon) {
	t.Helper()
	if err := d.SetState(t.Context(), "a", "on"); err != nil {
		t.Fatal(err)
	}
	ready(t, d)
}

func ready(t *testing.T, d *Daemon) {
	t.Helper()
	eventually(t, "the CLI is ready", 20*time.Second, func() bool {
		s, err := d.Logs(context.Background(), "a")
		return err == nil && strings.Contains(s, "ready")
	})
}

func stateOf(t *testing.T, d *Daemon) string {
	t.Helper()
	a, err := d.Get(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	return a.State
}

func lastCall(t *testing.T, c string) string {
	t.Helper()
	return sh(t, "docker", "exec", c, "tail", "-n1", "/home/agent/calls")
}

func session(t *testing.T, c string) string {
	t.Helper()
	return sh(t, "docker", "exec", c, "cat", "/home/agent/.agentctl/session")
}

func typeIn(t *testing.T, c, text string) {
	t.Helper()
	sh(t, "docker", "exec", c, "tmux", "send-keys", "-t", "main", text, "Enter")
}

func TestClaudeKeepsItsConversation(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAccount)
	on(t, d)
	first := session(t, c)
	if got := lastCall(t, c); !strings.Contains(got, "--session-id "+first) || !strings.Contains(got, "--remote-control a") ||
		!strings.Contains(got, "--permission-mode default") {
		t.Fatalf("first start: %s", got)
	}
	if err := d.Restart(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	ready(t, d)
	if got := lastCall(t, c); !strings.Contains(got, "--resume "+first) {
		t.Fatalf("after restart: %s", got)
	}
	// /clear starts a new conversation; that is the one to come back to.
	typeIn(t, c, "/clear")
	eventually(t, "the session changes", 10*time.Second, func() bool { return session(t, c) != first })
	second := session(t, c)
	// Quitting the CLI by accident brings it back.
	typeIn(t, c, "/exit")
	eventually(t, "it resumes after /exit", 30*time.Second, func() bool {
		out, err := exec.Command("docker", "exec", c, "tail", "-n1", "/home/agent/calls").Output()
		return err == nil && strings.Contains(string(out), "--resume "+second)
	})
	// Off and on again, with a new container in between.
	if err := d.SetState(t.Context(), "a", "off"); err != nil {
		t.Fatal(err)
	}
	if s := stateOf(t, d); s != "off" {
		t.Fatalf("state is %q", s)
	}
	sh(t, "docker", "rm", c)
	on(t, d)
	if got := lastCall(t, c); !strings.Contains(got, "--resume "+second) {
		t.Fatalf("after recreating the container: %s", got)
	}
}

func TestAPIKeyMeansNoRemoteControl(t *testing.T) {
	t.Parallel()
	for _, typ := range []string{"claude", "codex", "agy"} {
		t.Run(typ, func(t *testing.T) {
			t.Parallel()
			d, c := live(t, typ, api.AuthAPIKey)
			on(t, d)
			if got := lastCall(t, c); strings.Contains(got, "remote-control") {
				t.Errorf("started with remote control: %s", got)
			}
			a, _ := d.Get(t.Context(), "a")
			if a.RemoteControl {
				t.Error("reported remote control")
			}
			if s := sh(t, "docker", "inspect", c); strings.Contains(s, "sk-test-key") {
				t.Error("the API key is visible in docker inspect")
			}
		})
	}
}

func TestContainment(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAccount)
	on(t, d)
	if err := d.SetLimits(t.Context(), "a", api.LimitsRequest{MemoryMB: 768, CPUs: 2}); err != nil {
		t.Fatal(err)
	}
	got := sh(t, "docker", "inspect", "-f", "{{.HostConfig.Memory}} {{.HostConfig.NanoCpus}} {{.HostConfig.CapDrop}} {{.HostConfig.Privileged}} {{len .Mounts}}", c)
	if want := "805306368 2000000000 [ALL] false 3"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	if out := sh(t, "docker", "exec", c, "sh", "-c", "ls /home; ls /var/run/docker.sock 2>&1 || true"); !strings.HasPrefix(out, "agent\n") || !strings.Contains(out, "No such file") {
		t.Errorf("the container can see too much: %s", out)
	}
}

func TestStopOutsideIsLeftAlone(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAccount)
	on(t, d)
	sh(t, "docker", "stop", "-t", "3", c)
	if err := d.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s := stateOf(t, d); s != "stopped outside agentctl" {
		t.Errorf("state is %q", s)
	}
}

func TestReconcileFinishesHalfDoneChanges(t *testing.T) {
	t.Parallel()
	d, _ := live(t, "claude", api.AuthAccount)
	r, _ := d.store.get("a")
	r.On = true // the daemon died after saving, before starting
	d.store.put(r)
	d.reconcile(t.Context())
	if s := stateOf(t, d); s != "running" {
		t.Errorf("half-done on: %q", s)
	}
	r.On = false
	d.store.put(r)
	d.reconcile(t.Context())
	if s := stateOf(t, d); s != "off" {
		t.Errorf("half-done off: %q", s)
	}
}

func TestCrashLoopIsStopped(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAccount)
	on(t, d)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.watch(ctx)
	sh(t, "docker", "exec", c, "touch", "/home/agent/crash")
	typeIn(t, c, "/exit")
	eventually(t, "the agent is marked failed", 60*time.Second, func() bool { return stateOf(t, d) == "failed" })
	if s, err := d.Logs(t.Context(), "a"); err != nil || !strings.Contains(s, "boom") {
		t.Errorf("the logs do not show the crash: %v\n%s", err, s)
	}
}

func TestConflictingCommandsEndValid(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAccount)
	srv := httptest.NewServer(d.Handler())
	defer srv.Close()
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			want := []string{"on", "off"}[i%2]
			if err := d.SetState(context.Background(), "a", want); err != nil {
				t.Errorf("%s: %v", want, err)
			}
		}()
	}
	wg.Wait()
	r, _ := d.store.get("a")
	want := map[bool]string{true: "running", false: "off"}[r.On]
	if s := stateOf(t, d); s != want {
		t.Errorf("saved on=%v but the state is %q", r.On, s)
	}
	if n := sh(t, "docker", "ps", "-aq", "--filter", "name=^"+c+"$"); strings.Contains(n, "\n") {
		t.Error("more than one container")
	}
}

func TestRemoveKeepsData(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAccount)
	on(t, d)
	id := session(t, c)
	r, _ := d.store.get("a")
	if err := d.Remove(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	if !isDir(r.Dir) {
		t.Error("the clone was deleted")
	}
	if err := d.Add(t.Context(), api.AddRequest{Name: "a", Type: "claude", Repo: r.Dir, Image: testImage, MemoryMB: 512, CPUs: 1}); err != nil {
		t.Fatal(err)
	}
	on(t, d)
	if got := lastCall(t, c); !strings.Contains(got, "--resume "+id) {
		t.Errorf("added back without its conversation: %s", got)
	}
}

func gone(t *testing.T, args ...string) bool {
	t.Helper()
	return exec.Command("docker", args...).Run() != nil
}

func TestPurge(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAccount)
	on(t, d)
	r, _ := d.store.get("a")
	git := func(args ...string) {
		sh(t, "docker", append([]string{"exec", c, "git", "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	}
	look := func() api.Doomed {
		t.Helper()
		p, err := d.Doomed(t.Context(), "a")
		if err != nil || p.Unchecked != "" || !p.DeletesDir {
			t.Fatalf("%+v %v", p, err)
		}
		return p
	}
	if p := look(); p.Changes != 0 || p.CommitCount != 0 {
		t.Errorf("a fresh clone has nothing to lose: %+v", p)
	}

	git("commit", "-q", "--allow-empty", "-m", "work\x1b[2J one")
	git("checkout", "-q", "-b", "side")
	git("commit", "-q", "--allow-empty", "-m", "two")
	sh(t, "docker", "exec", c, "sh", "-c", "echo x > new-file; mkdir -p cache/deep; echo y > cache/deep/f; chmod -R a-w cache")
	// An agent can make git run programs. They must not run on the host.
	trap := filepath.Join(r.Dir, "trapped")
	sh(t, "docker", "exec", c, "git", "config", "core.fsmonitor", "touch "+trap+" && false")
	first := look()
	if first.CommitCount != 2 || first.Changes != 2 || !strings.Contains(strings.Join(first.Commits, "\n"), "work[2J one") {
		t.Errorf("%+v", first)
	}
	if _, err := os.Stat(trap); err == nil {
		t.Error("the agent's git settings could write outside the container")
	}

	// The owner fetches one branch, which leaves one commit.
	branch := sh(t, "git", "-C", r.Source, "rev-parse", "--abbrev-ref", "HEAD")
	sh(t, "git", "-C", r.Source, "fetch", "-q", r.Dir, branch+":refs/heads/fetched")
	if p := look(); p.CommitCount != 1 {
		t.Errorf("after fetching one of two: %+v", p)
	}
	if err := d.Purge(t.Context(), "a", first.Check); err == nil || !isDir(r.Dir) || gone(t, "volume", "inspect", d.volume("a")) {
		t.Fatalf("deleted although things had changed: %v", err)
	}
	if got := stateOf(t, d); got != "off" {
		t.Errorf("after a refused purge: %s", got)
	}

	if err := d.Purge(t.Context(), "a", look().Check); err != nil {
		t.Fatal(err)
	}
	if isDir(r.Dir) || !gone(t, "volume", "inspect", d.volume("a")) || !gone(t, "inspect", c) {
		t.Error("something was left behind")
	}
	if !isDir(r.Source) {
		t.Fatal("the owner's repository was deleted")
	}
	if _, ok := d.store.get("a"); ok {
		t.Error("the agent is still known")
	}
}

func TestPurgeAfterRemove(t *testing.T) {
	t.Parallel()
	d, _ := live(t, "claude", api.AuthAccount)
	r, _ := d.store.get("a")
	if err := d.Remove(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	p, err := d.Doomed(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	// Someone already deleted part of it by hand.
	sh(t, "docker", "volume", "rm", d.volume("a"))
	if err := d.Purge(t.Context(), "a", p.Check); err != nil || isDir(r.Dir) {
		t.Errorf("purge: %v", err)
	}
	if err := d.Purge(t.Context(), "a", p.Check); err == nil {
		t.Error("purged an agent that does not exist")
	}
}

func TestConversations(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAccount)
	on(t, d)
	list := func() []api.Session {
		t.Helper()
		s, err := d.Sessions(t.Context(), "a")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := session(t, c)
	typeIn(t, c, "title First one")
	eventually(t, "the title is saved", 5*time.Second, func() bool { return list()[0].Title == "First one" })
	if s := list(); len(s) != 1 || s[0].ID != first || !s[0].Current {
		t.Fatalf("%+v", s)
	}

	second, err := d.Switch(t.Context(), "a", "")
	if err != nil {
		t.Fatal(err)
	}
	ready(t, d)
	if got := lastCall(t, c); !strings.Contains(got, "--session-id "+second.ID) || strings.Contains(got, "--continue") || strings.Contains(got, "--resume") {
		t.Errorf("a new conversation was started with: %s", got)
	}
	if session(t, c) != second.ID || second.ID == first {
		t.Error("the new conversation is not the current one")
	}
	// Restarted before its first message, when Claude has not saved it yet.
	sh(t, "docker", "exec", c, "sh", "-c", "rm ~/.claude/projects/p/"+second.ID+".jsonl")
	if err := d.Restart(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	ready(t, d)
	if got := lastCall(t, c); !strings.Contains(got, "--session-id "+second.ID) {
		t.Errorf("an unused new conversation was lost: %s", got)
	}

	for _, bad := range []string{"zzzz", second.ID[:8] + "x", "../../etc"} {
		if _, err := d.Switch(t.Context(), "a", bad); err == nil {
			t.Errorf("resumed %q", bad)
		}
	}
	if got := stateOf(t, d); got != "running" {
		t.Errorf("a refused switch left it %s", got)
	}
	back, err := d.Switch(t.Context(), "a", first[:8])
	if err != nil || back.ID != first || back.Title != "First one" {
		t.Fatalf("%+v %v", back, err)
	}
	ready(t, d)
	if got := lastCall(t, c); !strings.Contains(got, "--resume "+first) {
		t.Errorf("went back with: %s", got)
	}
	if _, err := d.Switch(t.Context(), "a", first); err == nil {
		t.Error("switched to the conversation it already had")
	}

	// The list waits for a change under way, so that it is never out of date.
	unlock := d.lock("a")
	listed := make(chan error, 1)
	go func() { _, err := d.Sessions(t.Context(), "a"); listed <- err }()
	select {
	case <-listed:
		t.Error("listed in the middle of a change")
	case <-time.After(2 * time.Second):
	}
	unlock()
	if err := <-listed; err != nil {
		t.Error(err)
	}

	// It works while the agent is off, and leaves it off.
	if err := d.SetState(t.Context(), "a", "off"); err != nil {
		t.Fatal(err)
	}
	if n := len(list()); n != 2 {
		t.Errorf("%d conversations", n)
	}
	if _, err := d.Switch(t.Context(), "a", second.ID); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(t, d); got != "off" {
		t.Errorf("switching turned it %s", got)
	}
	on(t, d)
	if got := lastCall(t, c); !strings.Contains(got, "--resume "+second.ID) {
		t.Errorf("turned on with: %s", got)
	}
}

func TestContainersGetTheDaemonsScripts(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAPIKey)
	on(t, d)
	want, _ := base.Files.ReadFile("agent-run")
	if got := sh(t, "docker", "exec", c, "cat", "/usr/local/bin/agent-run"); got != strings.TrimSpace(string(want)) {
		t.Error("the script in the container is not the daemon's")
	}
	if got := sh(t, "docker", "exec", c, "stat", "-c", "%U %a", "/usr/local/bin/agent-run", "/opt/agentctl/claude-settings.json"); got != "root 755\nroot 644" {
		t.Errorf("owner and mode: %s", got)
	}
	// Codex's prompts depend on this one.
	if got := sh(t, "docker", "exec", c, "stat", "-c", "%U %a", "/etc/codex", "/etc/codex/requirements.toml"); got != "root 755\nroot 644" {
		t.Errorf("Codex's managed settings: %s", got)
	}
}

// TestRealClaudeActivity runs the real Claude CLI against a scripted API inside
// the container, so it notices if a new version reports things differently.
func TestRealClaudeActivity(t *testing.T) {
	t.Parallel()
	d, c := liveImage(t, "claude", api.AuthAPIKey, DefaultImage)
	r, _ := d.store.get("a")
	if _, err := d.inVolume(t.Context(), r, true, "", "sh", "-c",
		`f=~/.claude/settings.json; jq '.env = {ANTHROPIC_BASE_URL: "http://127.0.0.1:9000", CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: "1"}' $f > $f.new && mv $f.new $f`); err != nil {
		t.Fatal(err)
	}
	if err := d.SetState(t.Context(), "a", "on"); err != nil {
		t.Fatal(err)
	}
	fake, err := os.ReadFile("testdata/fake_api.py")
	if err != nil {
		t.Fatal(err)
	}
	sh(t, "docker", "exec", "-d", c, "python3", "-I", "-c", string(fake))
	is := func(what, want string, limit time.Duration) {
		t.Helper()
		eventually(t, what+": "+want, limit, func() bool { return d.activity(r) == want })
	}
	phone := fakeNtfy(t, 200)
	if err := d.notify.set(api.NotifySettings{URL: phone.URL + "/t"}); err != nil {
		t.Fatal(err)
	}
	go d.watchActivity(t.Context())
	go d.notify.run(t.Context())
	screen := func() string {
		out, _ := docker(context.Background(), "exec", c, "tmux", "capture-pane", "-p", "-t", "main")
		return out
	}
	defer func() {
		if t.Failed() {
			t.Logf("screen:\n%s", screen())
		}
	}()
	// As a scheduler would: work at the very moment the agent is ready, then its
	// state must be about that work.
	work := func(s string) error {
		_, err := d.Input(t.Context(), "a", api.InputRequest{Text: s, Unattended: true})
		return err
	}
	if err := work("too early"); err == nil {
		t.Error("gave work to an agent that is not ready")
	}
	is("started", "ready", 20*time.Second)
	if err := work("hello from a scheduler"); err != nil {
		t.Fatalf("work right after the start: %v", err)
	}
	is("the first work", "done", 15*time.Second)
	if err := work("please wait"); err != nil {
		t.Fatal(err)
	}
	if w := d.activity(r); w != "working" {
		t.Errorf("right after giving it more work: %q", w)
	}
	if err := work("and this"); err == nil || !strings.Contains(err.Error(), "still working") {
		t.Errorf("work for a busy agent: %v", err)
	}
	if _, err := d.Input(t.Context(), "a", api.InputRequest{Key: "escape"}); err != nil {
		t.Fatal(err)
	}
	is("interrupted", "ready", 5*time.Second)
	sh(t, "docker", "exec", c, "tmux", "send-keys", "-t", "main", "C-u")
	eventually(t, "the input box is there", 20*time.Second, func() bool { return strings.Contains(screen(), "? for shortcuts") })
	if a, err := d.Get(t.Context(), "a"); err != nil || a.Activity != api.ActivityReady {
		t.Errorf("%+v %v", a, err)
	}
	say := func(s string) {
		t.Helper()
		if got, err := d.Input(t.Context(), "a", api.InputRequest{Text: s}); err != nil || !got.Entered {
			t.Fatalf("%q: %+v %v", s, got, err)
		}
	}
	key := func(k string) {
		t.Helper()
		if _, err := d.Input(t.Context(), "a", api.InputRequest{Key: k}); err != nil {
			t.Fatal(err)
		}
	}

	say("please wait")
	is("thinking", "working", 5*time.Second)
	key("escape")
	is("interrupted", "ready", 5*time.Second)
	sh(t, "docker", "exec", c, "tmux", "send-keys", "-t", "main", "C-u") // it puts the text back

	say("please run it")
	is("a prompt", "waiting", 5*time.Second)
	if err := work("go on"); err == nil || !strings.Contains(err.Error(), "waiting for an answer") || strings.Contains(screen(), "go on") {
		t.Errorf("work at a prompt: %v", err)
	}
	if got, err := d.Input(t.Context(), "a", api.InputRequest{Text: "no, stop"}); err != nil || got.Entered {
		t.Errorf("text at a prompt: %+v %v", got, err)
	}
	key("enter") // queues that message, and must not approve anything
	time.Sleep(time.Second)
	if w := d.activity(r); w != "waiting" && w != "unanswered" || !strings.Contains(screen(), "Do you want to proceed?") {
		t.Errorf("a message sent at a prompt: %s\n%s", w, screen())
	}
	is("a prompt left alone", "unanswered", 12*time.Second)
	time.Sleep(1500 * time.Millisecond) // the daemon looks once a second
	key("enter")
	is("approved, while the command still runs", "working", 4*time.Second)
	if sh(t, "docker", "exec", c, "sh", "-c", "ls made.txt 2>/dev/null || echo no") != "no" {
		t.Error("the command had already ended, so this showed nothing")
	}
	is("finished", "done", 12*time.Second)

	say("please ask")
	is("a question", "waiting", 5*time.Second)
	is("a question left alone", "unanswered", 12*time.Second)
	time.Sleep(1500 * time.Millisecond) // the daemon looks once a second
	key("enter")
	is("answered", "done", 5*time.Second)
	for i := range 2 { // the prompt and the question; the turns were too short for "done"
		select {
		case m := <-phone.got:
			if m["title"] != d.node+"/a is waiting for you" {
				t.Errorf("notified: %v", m)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%d notifications arrived", i)
		}
	}
	if n := len(phone.got); n > 0 {
		t.Errorf("%d notifications too many: %v", n, <-phone.got)
	}
	if err := d.SetState(t.Context(), "a", "off"); err != nil {
		t.Fatal(err)
	}
	if a, err := d.Get(t.Context(), "a"); err != nil || a.Activity != "" {
		t.Errorf("off, but %q", a.Activity)
	}
}

// TestActivityHook covers what the scripted API cannot cause.
func TestActivityHook(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAPIKey)
	on(t, d)
	r, _ := d.store.get("a")
	for _, x := range []struct{ in, want string }{
		{`{"hook_event_name":"UserPromptSubmit"}`, "working"},
		{`{"hook_event_name":"SessionStart","source":"compact"}`, "working"}, // happens in mid-work
		{`{"hook_event_name":"Stop","background_tasks":[{"id":"1","type":"subagent","status":"running"}]}`, "working"},
		{`{"hook_event_name":"Stop","background_tasks":[{"id":"1","type":"shell","status":"running"}]}`, "done"},
		{`{"hook_event_name":"Notification","notification_type":"idle_prompt"}`, "done"},
		{`{"hook_event_name":"StopFailure","error":"rate_limit"}`, "error"},
		{`{"hook_event_name":"Notification","notification_type":"elicitation_dialog"}`, "unanswered"},
		{`not json`, "unanswered"},
		{`{"hook_event_name":"UserPromptSubmit"}`, "unanswered"}, // queued behind the prompt
		{`{"hook_event_name":"SessionStart","source":"clear"}`, "ready"},
	} {
		if out, err := dockerIn(t.Context(), x.in, "exec", "-i", c, "agent-activity-hook"); err != nil || out != "" {
			t.Errorf("%s: printed %q, %v", x.in, out, err)
		}
		if got := d.activity(r); got != x.want {
			t.Errorf("%s: %q, not %q", x.in, got, x.want)
		}
	}
	if err := d.Restart(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	ready(t, d)
	if got := d.activity(r); got != "" {
		t.Errorf("a restart kept %q", got)
	}
}

func TestInput(t *testing.T) {
	t.Parallel()
	d, c := live(t, "codex", api.AuthAPIKey)
	if _, err := d.Input(t.Context(), "a", api.InputRequest{Text: "x"}); err == nil {
		t.Error("typed into an agent that is off")
	}
	on(t, d)
	screen := func() string { return sh(t, "docker", "exec", c, "tmux", "capture-pane", "-p", "-t", "main") }
	for _, bad := range []api.InputRequest{{}, {Key: "C-c"}, {Key: "enter", Text: "x"}, {Text: "\x1b"}, {Text: strings.Repeat("x", maxInput+1)}} {
		if _, err := d.Input(t.Context(), "a", bad); err == nil {
			t.Errorf("accepted %.40v", bad)
		}
	}
	text := `it's $(id) "quoted"; é`
	sh(t, "docker", "exec", c, "tmux", "copy-mode", "-t", "main") // as if someone had scrolled up
	if got, err := d.Input(t.Context(), "a", api.InputRequest{Text: text}); err != nil || got.Entered {
		t.Errorf("%+v %v; Codex may be asking something", got, err)
	}
	eventually(t, "the text is there as given", 3*time.Second, func() bool { return strings.Contains(screen(), text) })
	if _, err := d.Input(t.Context(), "a", api.InputRequest{Key: "enter"}); err != nil {
		t.Error(err)
	}
	if _, err := d.Input(t.Context(), "a", api.InputRequest{Text: "/exit"}); err != nil {
		t.Error(err)
	}
	d.Input(t.Context(), "a", api.InputRequest{Key: "enter"})
	eventually(t, "Enter ran the command", 10*time.Second, func() bool {
		return sh(t, "docker", "inspect", "-f", "{{.RestartCount}}", c) == "1"
	})
}

// created is an agent made the way the website does it.
func created(t *testing.T, typ, image string) (*Daemon, string) {
	t.Helper()
	d := newDaemon(t)
	id := strings.ToLower(rand.Text()[:12])
	d.cfg.Prefix, d.cfg.Owner, d.cfg.Repos = "agentctl-test-"+id+"-", "test-"+id, t.TempDir()
	src := filepath.Join(d.cfg.Repos, "src")
	sh(t, "git", "init", "-q", src)
	sh(t, "git", "-C", src, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "first")
	t.Cleanup(func() {
		exec.Command("docker", "rm", "-f", d.cname("a"), dockerEngine{d}.setupName("a")).Run()
		exec.Command("docker", "volume", "rm", d.volume("a")).Run()
	})
	a, err := d.Create(t.Context(), "a", api.CreateRequest{Type: typ, Repo: d.Repos()[0]})
	if err != nil || a.State != "needs setup" || a.Image != "base" {
		t.Fatalf("%+v %v", a, err)
	}
	r, _ := d.store.get("a")
	r.Image, r.MemoryMB, r.CPUs = image, 1024, 1
	if err := d.store.put(r); err != nil {
		t.Fatal(err)
	}
	return d, d.cname("a")
}

func signInState(t *testing.T, d *Daemon) api.SignInStatus {
	t.Helper()
	s, err := d.SignInStatus(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSignInFromTheWebsite(t *testing.T) {
	t.Parallel()
	for _, x := range [][2]string{{"claude", api.AuthAccount}, {"claude", api.AuthAPIKey}, {"codex", api.AuthAPIKey}, {"agy", api.AuthAPIKey}} {
		t.Run(x[0]+" "+x[1], func(t *testing.T) {
			t.Parallel()
			d, c := created(t, x[0], testImage)
			q := api.SignInRequest{Auth: x[1], Key: "sk-test-key"}
			if err := d.SignIn(t.Context(), "a", q); err == nil {
				t.Error("signed in without trust")
			}
			q.Trust = true
			if err := d.SignIn(t.Context(), "a", q); err != nil {
				t.Fatal(err)
			}
			eventually(t, "it is signed in", 20*time.Second, func() bool { return signInState(t, d).State != "working" })
			if s := signInState(t, d); s.State != "done" {
				t.Fatalf("%+v", s)
			}
			ready(t, d)
			if got := stateOf(t, d); got != "running" {
				t.Errorf("it is %s", got)
			}
			if a, _ := d.Get(t.Context(), "a"); a.Auth != x[1] {
				t.Errorf("signed in with %q", a.Auth)
			}
			if !gone(t, "container", "inspect", dockerEngine{d}.setupName("a")) {
				t.Error("the sign-in container is still there")
			}
			if out := sh(t, "docker", "inspect", c); strings.Contains(out, "sk-test-key") {
				t.Error("the key is in the container's settings")
			}
			if err := d.SignIn(t.Context(), "a", q); err == nil {
				t.Error("signed in again while running")
			}
		})
	}
}

// TestRealClaudeSignIn checks what the real CLI prints, up to a wrong code.
func TestRealClaudeSignIn(t *testing.T) {
	t.Parallel()
	d, _ := created(t, "claude", DefaultImage)
	q := api.SignInRequest{Auth: api.AuthAccount, Trust: true}
	if err := d.SignIn(t.Context(), "a", q); err != nil {
		t.Fatal(err)
	}
	eventually(t, "there is a link", 30*time.Second, func() bool { return signInState(t, d).URL != "" })
	if s := signInState(t, d); s.Message != "" {
		t.Errorf("%+v", s)
	}
	if err := d.SignIn(t.Context(), "a", q); err == nil {
		t.Error("started twice")
	}
	if err := d.SignInCode(t.Context(), "a", "x; rm y"); err == nil {
		t.Error("typed something that is not a code")
	}
	if err := d.SignInCode(t.Context(), "a", "wrong-code"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it says that the code is wrong", 15*time.Second, func() bool { return signInState(t, d).Message != "" })
	if s := signInState(t, d); s.State != "working" || strings.Contains(s.Message, "wrong-code") {
		t.Errorf("%+v", s)
	}
	d.SignInCancel("a")
	eventually(t, "it is cancelled", 10*time.Second, func() bool { return signInState(t, d).State == "failed" })
	eventually(t, "its container is gone", 10*time.Second, func() bool { return gone(t, "container", "inspect", dockerEngine{d}.setupName("a")) })
	if got := stateOf(t, d); got != "needs setup" {
		t.Errorf("it is %s", got)
	}
}

// TestUsageOfARealContainer compares with what docker stats says.
func TestUsageOfARealContainer(t *testing.T) {
	t.Parallel()
	d, c := live(t, "claude", api.AuthAPIKey)
	on(t, d)
	sh(t, "docker", "exec", "-d", c, "sh", "-c", "while :; do :; done") // one core, its limit
	d.containers(t.Context())
	time.Sleep(time.Second)
	d.sampler.sample(time.Now())
	time.Sleep(3 * time.Second)
	d.sampler.sample(time.Now())
	a, err := d.Get(t.Context(), "a")
	if err != nil || a.UsedCPUs < 0.6 || a.UsedCPUs > 1.3 || a.UsedMemoryMB < 1 || a.UsedMemoryMB > 512 {
		t.Errorf("%+v %v; docker says %s", a, err, sh(t, "docker", "stats", "--no-stream", "--format", "{{.CPUPerc}} {{.MemUsage}}", c))
	}
}

// TestAgentsGetTheirImageBuilt uses the real standard image for the builds.
func TestAgentsGetTheirImageBuilt(t *testing.T) {
	t.Parallel()
	if exec.Command("docker", "image", "inspect", DefaultImage).Run() != nil {
		t.Skip("the standard image is not built")
	}
	d, c := live(t, "claude", api.AuthAPIKey)
	d.cfg.Images = d.cfg.Prefix + "i/"
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", d.tag("x")).Run() })
	recipe := func(line string) {
		t.Helper()
		x, _ := d.recipes.get("x")
		if err := d.recipes.edit("x", "FROM "+DefaultImage+"\n"+line+"\n", x.Hash); err != nil {
			t.Fatal(err)
		}
	}
	image := func() api.Image {
		t.Helper()
		is, err := d.Images(t.Context())
		if err != nil || len(is) != 2 {
			t.Fatalf("%+v %v", is, err)
		}
		return is[1]
	}
	// The stand-in for the CLI is in the test image only, so look at the container.
	has := func(want string) func() bool {
		return func() bool {
			out, _ := exec.Command("docker", "inspect", "-f", "{{.Config.Env}}", c).Output()
			return strings.Contains(string(out), want)
		}
	}
	recipe("ENV STEP=one")
	if err := d.SetImage("a", "x"); err != nil {
		t.Fatal(err)
	}
	if i := image(); i.State != api.ImageMissing || len(i.Agents) != 1 {
		t.Errorf("%+v", i)
	}
	if err := d.SetState(t.Context(), "a", "on"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it starts on its image", 60*time.Second, has("STEP=one"))
	if i := image(); i.State != api.ImageReady || i.Built == nil || i.SizeMB == 0 {
		t.Errorf("%+v", i)
	}
	if r, err := d.BuildImage(t.Context(), "x", false); err != nil || r.Started {
		t.Errorf("built one that is up to date: %+v %v", r, err)
	}

	recipe("RUN exit 3")
	if i := image(); i.State != api.ImageStale {
		t.Errorf("%+v", i)
	}
	if err := d.Restart(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the build fails", 60*time.Second, func() bool { return image().Failed })
	eventually(t, "it runs on the older image", 20*time.Second, func() bool {
		a, err := d.Get(t.Context(), "a")
		return err == nil && a.State == "running" && has("STEP=one")()
	})
	if s, err := d.BuildLog("x"); err != nil || !strings.Contains(s, "exit 3") {
		t.Errorf("%q %v", s, err)
	}

	for _, bad := range []string{"USER root", `ENTRYPOINT ["sh"]`} {
		recipe(bad)
		b := d.builds.start("x", true)
		<-b.done
		if b.err == nil || !strings.Contains(b.err.Error(), "USER agent") {
			t.Errorf("%s: %v", bad, b.err)
		}
	}
	recipe("ENV STEP=two")
	if err := d.Restart(t.Context(), "a"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it moves to the new image", 60*time.Second, has("STEP=two"))

	if err := d.RemoveImage("x"); err == nil {
		t.Error("deleted an image in use")
	}
	if err := d.SetState(t.Context(), "a", "off"); err != nil {
		t.Fatal(err)
	}
	r, _ := d.agent("a")
	r.Image = testImage
	d.store.put(r)
	tag := d.tag("x")
	if err := d.RemoveImage("x"); err != nil {
		t.Error(err)
	}
	if exec.Command("docker", "image", "inspect", tag).Run() == nil {
		t.Error("the image is still there")
	}
}
