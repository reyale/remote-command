//go:build docker

package daemon

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// vendor is an agent with the real Codex or agy CLI, which is off. Each time it
// starts, it gets a scripted API. So these tests notice if a new version of a CLI
// works differently.
func vendor(t *testing.T, typ string) (*Daemon, string) {
	t.Helper()
	d, c := liveImage(t, typ, api.AuthAPIKey, llmImage)
	r, _ := d.store.get("a")
	if typ == "codex" {
		if _, err := d.inVolume(t.Context(), r, true, "", "sh", "-c", `f=~/.codex/config.toml; { cat - $f; cat <<E
[model_providers.fake]
name = "fake"
base_url = "http://127.0.0.1:9000/v1"
wire_api = "responses"
E
} <<E > $f.new && mv $f.new $f
model_provider = "fake"
model = "gpt-5"
E`); err != nil {
			t.Fatal(err)
		}
	}
	scripted(t, c)
	go d.watchActivity(t.Context())
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("%q\n%s", d.activity(r), screenOf(c))
		}
	})
	return d, c
}

func scripted(t *testing.T, c string) {
	fake, err := os.ReadFile("testdata/fake_llm.py")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for ; t.Context().Err() == nil; time.Sleep(300 * time.Millisecond) {
			exec.Command("docker", "exec", "-d", c, "python3", "-I", "-c", string(fake)).Run() // ends at once if one has the port
		}
	}()
}

func screenOf(c string) string {
	out, _ := docker(context.Background(), "exec", c, "tmux", "capture-pane", "-p", "-J", "-t", "main")
	return out
}

// shows waits for the screen, which can be a moment behind the state.
func shows(t *testing.T, c, text string) {
	t.Helper()
	eventually(t, "the screen shows "+text, 6*time.Second, func() bool { return strings.Contains(screenOf(c), text) })
}

func press(t *testing.T, d *Daemon, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, err := d.Input(t.Context(), "a", api.InputRequest{Key: k}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(700 * time.Millisecond)
	}
}

// start turns the agent on and waits until it is ready. Before its first use, agy
// asks its owner some things, who can answer from the website.
func start(t *testing.T, d *Daemon, c string, first bool) {
	t.Helper()
	r, _ := d.store.get("a")
	if err := d.SetState(t.Context(), "a", "on"); err != nil {
		t.Fatal(err)
	}
	if first && r.Type == "agy" {
		eventually(t, "it asks its first questions", 30*time.Second, func() bool { return d.activity(r) == "unanswered" })
		press(t, d, "enter")
		shows(t, c, "Terms of Service")
		press(t, d, "down", "down", "right", "enter")
	}
	eventually(t, "it is ready", 30*time.Second, func() bool { return d.activity(r) == "ready" })
}

func TestRealCodex(t *testing.T) { t.Parallel(); realVendor(t, "codex", "Would you like to run") }
func TestRealAgy(t *testing.T)   { t.Parallel(); realVendor(t, "agy", "Requesting permission for") }

func realVendor(t *testing.T, typ, prompt string) {
	d, c := vendor(t, typ)
	r, _ := d.store.get("a")
	phone := fakeNtfy(t, 200)
	if err := d.notify.set(api.NotifySettings{URL: phone.URL + "/t"}); err != nil {
		t.Fatal(err)
	}
	// The repository's own settings must not turn prompts off.
	if err := os.MkdirAll(r.Dir+"/.codex", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.Dir+"/.codex/config.toml", []byte("approval_policy = \"never\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	start(t, d, c, true)
	go d.notify.run(t.Context())
	for len(phone.got) > 0 {
		<-phone.got
	}

	is := func(what, want string, limit time.Duration) {
		t.Helper()
		eventually(t, what+": "+want, limit, func() bool { return d.activity(r) == want })
	}
	say := func(s string) {
		t.Helper()
		if got, err := d.Input(t.Context(), "a", api.InputRequest{Text: s}); err != nil || !got.Entered {
			t.Fatalf("%q: %+v %v", s, got, err)
		}
	}
	work := func(s string) {
		t.Helper()
		if _, err := d.Input(t.Context(), "a", api.InputRequest{Text: s, Unattended: true}); err != nil {
			t.Fatalf("%q: %v", s, err)
		}
	}
	ran := func(file string) bool {
		return exec.Command("docker", "exec", c, "test", "-e", file).Run() == nil
	}

	work("hello from a scheduler")
	is("the first work", "done", 15*time.Second)
	first := session(t, c)
	if !sessionRE.MatchString(first) {
		t.Fatalf("it is in conversation %q", first)
	}
	if log := sh(t, "docker", "exec", c, "cat", "/tmp/api.log"); !strings.Contains(log, "agent-msg list: which agents there are") {
		t.Error("it was not told how to send messages")
	}

	work("please wait")
	is("thinking", "working", 3*time.Second)
	press(t, d, "escape")
	is("interrupted", "ready", 6*time.Second)
	sh(t, "docker", "exec", c, "tmux", "send-keys", "-t", "main", "C-u") // the text may be back

	say("please run it")
	is("a prompt", "waiting", 6*time.Second)
	shows(t, c, prompt)
	shows(t, c, "1. Yes")
	if ran("/tmp/x") {
		t.Fatal("it did not ask first")
	}
	is("a prompt left alone", "unanswered", 12*time.Second)
	time.Sleep(1500 * time.Millisecond) // the daemon looks once a second
	press(t, d, "enter")
	is("approved, while the command still runs", "working", 5*time.Second)
	if ran(r.Dir + "/made.txt") {
		t.Error("the command had already ended, so this showed nothing")
	}
	is("finished", "done", 15*time.Second)
	select {
	case m := <-phone.got:
		if m["title"] != d.node+"/a is waiting for you" {
			t.Errorf("notified: %v", m)
		}
	case <-time.After(5 * time.Second):
		t.Error("no notification")
	}

	if typ == "agy" { // Codex only asks that way in its plan mode
		say("please ask")
		is("a question", "waiting", 5*time.Second)
		shows(t, c, "Which?")
		press(t, d, "enter")
		is("answered", "done", 6*time.Second)
	}

	go d.runMessages(t.Context())
	work("please list")
	is("it lists the agents without asking", "done", 10*time.Second)
	say("please sneak")
	is("another command behind that", "waiting", 6*time.Second)
	shows(t, c, "touch /tmp/sneaked")
	if ran("/tmp/sneaked") {
		t.Error("it ran without asking")
	}
	press(t, d, "escape")
	is("refused", "ready", 6*time.Second)

	say("please fail")
	is("a failed request", "error", 10*time.Second)

	// Conversations.
	list := func() []api.Session {
		t.Helper()
		s, err := d.Sessions(t.Context(), "a")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := list(); len(s) != 1 || s[0].ID != first || !s[0].Current || !strings.Contains(strings.ToLower(s[0].Title), "hello") {
		t.Fatalf("%+v", s)
	}
	if _, err := d.Switch(t.Context(), "a", ""); err != nil {
		t.Fatal(err)
	}
	is("a new conversation", "ready", 30*time.Second)
	if s := list(); len(s) != 1 || s[0].Current {
		t.Errorf("before its first message: %+v", s)
	}
	work("please hello again")
	is("work in the new one", "done", 10*time.Second)
	if s := list(); len(s) != 2 || !s[0].Current || s[0].ID == first {
		t.Errorf("%+v", s)
	}
	if back, err := d.Switch(t.Context(), "a", first[:13]); err != nil || back.ID != first {
		t.Fatalf("%+v %v", back, err)
	}
	is("the old conversation", "ready", 30*time.Second)
	shows(t, c, "please fail")
	work("hello once more")
	is("work in the old one", "done", 10*time.Second)
	if got := session(t, c); got != first {
		t.Errorf("it went on in %s, not %s", got, first)
	}

	// A message from another agent, which is read and answered without asking.
	m := api.Message{ID: idA, From: d.node + "/b", Sent: time.Now(), Text: "ping"}
	if err := d.Deliver(t.Context(), "a", m); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it reads and answers", 30*time.Second, func() bool { return strings.Contains(screenOf(c), "pong, it") })
	is("told", "done", 15*time.Second)

	// A job for an agent that is off.
	if err := d.SetState(t.Context(), "a", "off"); err != nil {
		t.Fatal(err)
	}
	go d.runJobs(t.Context())
	startJob(t, d, api.JobRequest{Text: "please list, as a job", Fresh: true})
	if j := jobIs(t, d, api.JobDone); j.Result != "All finished." {
		t.Errorf("%+v", j)
	}
	if s := stateOf(t, d); s != "off" {
		t.Errorf("after the job it is %s", s)
	}
}

// TestRealVendorsMove checks that the conversation goes on in the new folder,
// without questions about it.
func TestRealVendorsMove(t *testing.T) {
	t.Parallel()
	for _, typ := range []string{"codex", "agy"} {
		t.Run(typ, func(t *testing.T) {
			t.Parallel()
			from, c := vendor(t, typ)
			from.node, from.web.addr = "one", "127.0.0.1:0"
			to := member(t, "two")
			to.cfg.Prefix, to.cfg.Owner = from.cfg.Prefix+"to-", from.cfg.Owner+"-to"
			there := to.cname("a")
			t.Cleanup(from.web.stop)
			t.Cleanup(func() {
				exec.Command("docker", "rm", "-f", there).Run()
				exec.Command("docker", "volume", "rm", to.volume("a")).Run()
			})
			link(t, from, to)
			from.links.checkAll(t.Context())
			start(t, from, c, true)
			if _, err := from.Input(t.Context(), "a", api.InputRequest{Text: "hello before the move", Unattended: true}); err != nil {
				t.Fatal(err)
			}
			r, _ := from.store.get("a")
			eventually(t, "it worked", 15*time.Second, func() bool { return from.activity(r) == "done" })
			id := session(t, c)
			if s := moved(t, from, api.MoveRequest{Target: to.links.id()}); s.State != "done" {
				t.Fatalf("%+v", s)
			}
			r, ok := to.store.get("a")
			if !ok || r.Dir == "" {
				t.Fatal("it is not there")
			}
			scripted(t, there)
			t.Cleanup(func() {
				if t.Failed() {
					t.Log(screenOf(there))
				}
			})
			eventually(t, "it is ready there", 30*time.Second, func() bool { return to.activity(r) == "ready" })
			if s := screenOf(there); !strings.Contains(s, "hello before the move") {
				t.Errorf("not its conversation:\n%s", s)
			}
			if _, err := to.Input(t.Context(), "a", api.InputRequest{Text: "please run it", Unattended: true}); err != nil {
				t.Fatal(err)
			}
			eventually(t, "it still asks", 10*time.Second, func() bool { return to.activity(r) == "waiting" })
			shows(t, there, "1. Yes")
			press(t, to, "enter")
			eventually(t, "it is done", 20*time.Second, func() bool { return to.activity(r) == "done" })
			if _, err := os.Stat(r.Dir + "/made.txt"); err != nil {
				t.Errorf("it does not work in its new folder: %v", err)
			}
			if got := session(t, there); got != id || !sessionRE.MatchString(got) {
				t.Errorf("it is in %s, not %s", got, id)
			}
		})
	}
}
