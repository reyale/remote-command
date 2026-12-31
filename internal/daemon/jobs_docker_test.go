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

// jobber is an agent with the real Claude CLI, which is off. Each time it starts,
// it gets the scripted API.
func jobber(t *testing.T) (*Daemon, string) {
	t.Helper()
	d, c := liveImage(t, "claude", api.AuthAPIKey, DefaultImage)
	r, _ := d.store.get("a")
	if _, err := d.inVolume(t.Context(), r, true, "", "sh", "-c",
		`f=~/.claude/settings.json; jq '.env = {ANTHROPIC_BASE_URL: "http://127.0.0.1:9000", CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: "1"}' $f > $f.new && mv $f.new $f`); err != nil {
		t.Fatal(err)
	}
	fake, err := os.ReadFile("testdata/fake_api.py")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for ; t.Context().Err() == nil; time.Sleep(300 * time.Millisecond) {
			exec.Command("docker", "exec", "-d", c, "python3", "-I", "-c", string(fake)).Run() // ends at once if one has the port
		}
	}()
	go d.watchActivity(t.Context())
	t.Cleanup(func() {
		if t.Failed() {
			j, _ := d.Job("a")
			out, _ := docker(context.Background(), "exec", c, "tmux", "capture-pane", "-p", "-t", "main")
			t.Logf("%+v\n%s", j, out)
		}
	})
	return d, c
}

func startJob(t *testing.T, d *Daemon, q api.JobRequest) {
	t.Helper()
	if _, err := d.StartJob("a", q); err != nil {
		t.Fatal(err)
	}
}

func jobIs(t *testing.T, d *Daemon, state string) api.Job {
	t.Helper()
	var j api.Job
	eventually(t, "the job is "+state, 40*time.Second, func() bool {
		j, _ = d.Job("a")
		if !j.Ended.IsZero() && j.State != state {
			t.Fatalf("%+v", j)
		}
		return j.State == state
	})
	return j
}

func TestJobs(t *testing.T) {
	t.Parallel()
	d, _ := jobber(t)
	go d.runJobs(t.Context())

	startJob(t, d, api.JobRequest{Text: "hello"})
	if _, err := d.StartJob("a", api.JobRequest{Text: "another"}); err == nil {
		t.Error("took two jobs at once")
	}
	if j := jobIs(t, d, api.JobDone); j.Result != "Hello." || j.Note != "" {
		t.Errorf("%+v", j)
	}
	if s := stateOf(t, d); s != "off" {
		t.Errorf("after its job the agent is %s", s)
	}
	before, _ := d.Sessions(t.Context(), "a")

	// One that needs an answer waits for it.
	startJob(t, d, api.JobRequest{Text: "please run it", Fresh: true})
	jobIs(t, d, api.JobWaiting)
	time.Sleep((settled + 1) * time.Second)
	if a, _ := d.Get(t.Context(), "a"); a.State != "running" || a.Job != api.JobWaiting {
		t.Errorf("while its job waits: %+v", a)
	}
	if _, err := d.Input(t.Context(), "a", api.InputRequest{Key: "enter"}); err != nil {
		t.Fatal(err)
	}
	if j := jobIs(t, d, api.JobDone); j.Result != "All finished." {
		t.Errorf("%+v", j)
	}
	if after, _ := d.Sessions(t.Context(), "a"); len(after) != len(before)+1 {
		t.Errorf("%d conversations, then %d", len(before), len(after))
	}

	// Someone takes over, so it is left on.
	startJob(t, d, api.JobRequest{Text: "please wait"})
	jobIs(t, d, api.JobWorking)
	if _, err := d.Input(t.Context(), "a", api.InputRequest{Key: "escape"}); err != nil {
		t.Fatal(err)
	}
	if j := jobIs(t, d, api.JobFailed); !strings.Contains(j.Note, "interrupted") || stateOf(t, d) != "running" {
		t.Errorf("%+v", j)
	}
	// It was on before this one, so it stays on.
	startJob(t, d, api.JobRequest{Text: "hello", Fresh: true})
	jobIs(t, d, api.JobDone)
	if s := stateOf(t, d); s != "running" {
		t.Errorf("an agent that was on is now %s", s)
	}
}

func TestJobsThatAreCutShort(t *testing.T) {
	t.Parallel()
	d, c := jobber(t)
	ctx, stop := context.WithCancel(t.Context())
	go d.runJobs(ctx)

	// The daemon is replaced while a job runs.
	startJob(t, d, api.JobRequest{Text: "please wait"})
	jobIs(t, d, api.JobWorking)
	stop()
	time.Sleep(time.Second)
	d, err := New(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	go d.runJobs(t.Context())
	jobIs(t, d, api.JobDone)
	if s := stateOf(t, d); s != "off" {
		t.Errorf("after its job the agent is %s", s)
	}

	// The container starts again half way, as after a power cut.
	startJob(t, d, api.JobRequest{Text: "please wait"})
	jobIs(t, d, api.JobWorking)
	sh(t, "docker", "restart", "-t", "1", c)
	if j := jobIs(t, d, api.JobFailed); !strings.Contains(j.Note, "started again") || stateOf(t, d) != "off" {
		t.Errorf("%+v", j)
	}

	startJob(t, d, api.JobRequest{Text: "please wait"})
	jobIs(t, d, api.JobWorking)
	if err := d.SetState(t.Context(), "a", "off"); err != nil {
		t.Fatal(err)
	}
	if j := jobIs(t, d, api.JobFailed); !strings.Contains(j.Note, "turned off") {
		t.Errorf("%+v", j)
	}

	startJob(t, d, api.JobRequest{Text: "please run it", Hours: 15.0 / 3600})
	if j := jobIs(t, d, api.JobFailed); !strings.Contains(j.Note, "not done after") || stateOf(t, d) != "off" {
		t.Errorf("%+v", j)
	}
	for _, q := range []api.JobRequest{{}, {Text: " \x1b "}, {Text: "x", Hours: -1}, {Text: "x", Hours: 1000}} {
		if _, err := d.StartJob("a", q); err == nil {
			t.Errorf("took %+v", q)
		}
	}
}
