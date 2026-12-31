//go:build docker

package daemon

import (
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// Agent a has the real Claude CLI, and b a stand-in.
func TestMessages(t *testing.T) {
	t.Parallel()
	d, a := jobber(t)
	b := d.cname("b")
	t.Cleanup(func() {
		exec.Command("docker", "rm", "-f", b).Run()
		exec.Command("docker", "volume", "rm", d.volume("b")).Run()
	})
	ra, _ := d.store.get("a")
	if err := d.Add(t.Context(), api.AddRequest{Name: "b", Type: "claude", Repo: ra.Source, Image: testImage, MemoryMB: 512, CPUs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetAuth("b", api.AuthAPIKey); err != nil {
		t.Fatal(err)
	}
	if err := d.SetState(t.Context(), "b", "on"); err != nil {
		t.Fatal(err)
	}
	go d.runMessages(t.Context())
	inB := func(args ...string) (string, error) {
		out, err := exec.Command("docker", append([]string{"exec", b, "agent-msg"}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	host := d.host
	refused := func(why string, args ...string) {
		t.Helper()
		if out, err := inB(args...); err == nil || !strings.Contains(out, why) {
			t.Errorf("%v: %v %s", args, err, out)
		}
	}
	eventually(t, "b is up", 20*time.Second, func() bool { _, err := inB("guide"); return err == nil })
	refused("is off", "send", host+"/a", "ping")
	refused("no agent", "send", host+"/nobody", "ping")
	refused("is you", "send", "b", "ping")

	if err := d.SetState(t.Context(), "a", "on"); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a is running", 40*time.Second, func() bool { return d.activity(ra) == "ready" })
	if out, err := inB("list"); err != nil || !strings.Contains(out, host+"/a\tclaude agent") || !strings.Contains(out, "this is you") {
		t.Errorf("%v %s", err, out)
	}
	out, err := inB("send", host+"/a", "ping `$(false)`\nsecond line")
	m := regexp.MustCompile(`ID: ([0-9a-f-]{36})$`).FindStringSubmatch(out)
	if err != nil || m == nil {
		t.Fatalf("%v %s", err, out)
	}
	// Claude is told, reads it and answers, without asking its owner.
	eventually(t, "b has the answer", 60*time.Second, func() bool {
		out, err = inB("read")
		return err == nil
	})
	if !strings.Contains(out, "From:    "+host+"/a ") || !strings.Contains(out, "Answers: "+m[1]) || !strings.Contains(out, "pong, it's here") {
		t.Errorf("%s", out)
	}
	if kept := sh(t, "docker", "exec", a, "agent-msg", "read", m[1]); !strings.Contains(kept, "ping `$(false)`\nsecond line") {
		t.Errorf("%s", kept)
	}
	refused("no unread", "read")

	// The notice waits for the end of what b does, and comes only once.
	sh(t, "docker", "exec", b, "sh", "-c", "echo waiting > /run/agentctl/activity")
	if err := d.Deliver(t.Context(), "b", api.Message{ID: idA, From: "robo/c", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	screen := func() string { return sh(t, "docker", "exec", b, "tmux", "capture-pane", "-p", "-J", "-t", "main") }
	time.Sleep(3 * time.Second)
	if strings.Contains(screen(), "[agentctl]") {
		t.Error("typed at a prompt")
	}
	sh(t, "docker", "exec", b, "sh", "-c", "echo done > /run/agentctl/activity")
	eventually(t, "b is told", 10*time.Second, func() bool { return strings.Contains(screen(), "agent robo/c. Read it with: agent-msg read "+idA) })
	sh(t, "docker", "exec", b, "sh", "-c", "echo working > /run/agentctl/activity; sleep 2; echo done > /run/agentctl/activity")
	time.Sleep(4 * time.Second)
	if n := strings.Count(screen(), "[agentctl]"); n != 1 {
		t.Errorf("told %d times", n)
	}
}
