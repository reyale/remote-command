//go:build kube

package daemon

// Runs an agent's whole life in a real cluster, with stand-ins for the vendor
// CLIs. It needs the standard image and a cluster that says where its registry
// is, as k3d's do:
//
//	KUBECONFIG=... go test -tags kube -run InACluster ./internal/daemon

import (
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

func until(t *testing.T, what string, limit time.Duration, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(limit); !ok(); time.Sleep(500 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not after %v: %s", limit, what)
		}
	}
}

// realCluster makes a daemon with a cluster called k, with the source of a
// repository to clone. Its image "fake" has stand-ins for the vendor CLIs.
func realCluster(t *testing.T) (d, x *Daemon, src string) {
	t.Helper()
	kubeconfig := os.Getenv("KUBECONFIG")
	if kubeconfig == "" {
		t.Skip("KUBECONFIG is not set")
	}
	if out, err := exec.Command("docker", "build", "-q", "-t", "agentctl/test:latest", "testdata").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	ctx := t.Context()
	d = newDaemon(t)
	d.cfg.Repos = t.TempDir()
	d.clusters.ctx = ctx
	id := strings.ToLower(rand.Text()[:8])
	d.cfg.Prefix, d.cfg.Owner = "agentctl-ktest-"+id+"-", "ktest-"+id
	d.cfg.Images = "agentctl-ktest-" + id + "/"
	src = source(t, d.cfg.Repos)
	if err := d.recipes.edit("fake", "FROM agentctl/test:latest\n", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exec.Command("docker", "rmi", "-f", d.tag("fake")).Run() })
	ns := "agentctl-test-" + id
	if _, err := d.clusters.add(ctx, api.ClusterRequest{Name: "k", Kubeconfig: kubeconfig, Namespace: ns, StorageGB: 1}); err != nil {
		t.Fatal(err)
	}
	x = d.clusters.find("k")
	c := x.cluster
	t.Cleanup(func() {
		for _, stop := range d.clusters.stop {
			stop()
		}
		exec.Command(c.kubectl, "--kubeconfig="+kubeconfig, "delete", "namespace", ns).Run()
	})
	return d, x, src
}

func TestAgentsLifeInACluster(t *testing.T) {
	t.Parallel()
	d, x, src := realCluster(t)
	ctx, c := t.Context(), x.cluster
	get := func() api.Agent {
		t.Helper()
		a, err := x.Get(ctx, "a")
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	sh := func(script string) string {
		t.Helper()
		out, err := c.exec(ctx, "a", "", "sh", "-c", script)
		if err != nil {
			t.Fatalf("%s: %v; it said %q", script, err, out)
		}
		return strings.TrimSpace(out)
	}
	running := func(what string) {
		t.Helper()
		until(t, what, time.Minute, func() bool {
			s, err := x.Logs(ctx, "a")
			return get().State == "running" && err == nil && strings.Contains(s, "ready")
		})
	}

	if _, err := x.Create(ctx, "a", api.CreateRequest{Type: "claude", Repo: src, Image: "fake"}); err != nil {
		t.Fatal(err)
	}
	if err := x.SetLimits(ctx, "a", api.LimitsRequest{MemoryMB: 512, CPUs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := x.SignIn(ctx, "a", api.SignInRequest{Auth: api.AuthAPIKey, Key: "sk-test-key", Trust: true}); err != nil {
		t.Fatal(err)
	}
	until(t, "it is signed in", 2*time.Minute, func() bool {
		s, err := x.SignInStatus(ctx, "a")
		if err != nil || s.State == "failed" {
			t.Fatalf("%+v %v", s, err)
		}
		return s.State == "done"
	})
	running("it runs after signing in")
	f, err := commandLine(t, d).Terminal("k/a")
	if err != nil {
		t.Fatal(err)
	}
	f.Send(api.FrameSize, api.Size(90, 30))
	waitFor(t, f, "ready")
	f.Close()
	until(t, "the terminal that was cut is gone", 20*time.Second, func() bool { return sh("tmux list-clients; true") == "" })
	if got := sh(`git -C "$AGENT_DIR" log --format=%s; id -u; ls /var/run/secrets 2>&1 | grep -c 'No such'`); !strings.HasPrefix(got, "first\n") || !strings.HasSuffix(got, "\n1") {
		t.Errorf("inside: %q", got)
	}
	if all, _ := c.get(ctx, "all,configmaps,secrets", "-o", "json"); strings.Contains(all, "sk-test-key") {
		t.Error("the API key is visible in the cluster's objects")
	}

	// Messages reach the daemon, and the agent.
	if got := sh(`agent-msg list; agent-msg send k/nobody hi 2>&1 || true`); !strings.Contains(got, "k/a\tclaude agent") || !strings.Contains(got, "Not sent: there is no agent") {
		t.Errorf("%q", got)
	}
	if err := x.Deliver(ctx, "a", api.Message{ID: idA, From: "magus/blog", Text: "hello there"}); err != nil {
		t.Error(err)
	}
	if got := sh(`agent-msg read ` + idA); !strings.Contains(got, "hello there") {
		t.Errorf("%q", got)
	}

	// What it does reaches the daemon.
	sh(`echo waiting > /run/agentctl/activity`)
	until(t, "its activity shows", 15*time.Second, func() bool { return get().Activity == api.ActivityWaiting })
	if out, err := x.Input(ctx, "a", api.InputRequest{Text: "hello"}); err != nil || out.Entered {
		t.Errorf("pressed Enter on a prompt: %+v %v", out, err)
	}
	sh(`echo done > /run/agentctl/activity`)
	if out, err := x.Input(ctx, "a", api.InputRequest{Text: "hello"}); err != nil || !out.Entered {
		t.Errorf("%+v %v", out, err)
	}
	// Work from a program that is done before the daemon sees that it began.
	until(t, "it shows as done", 15*time.Second, func() bool { return get().Activity == api.ActivityDone })
	go x.box.exec(ctx, "a", "", "sh", "-c", "sleep 3; echo working > /run/agentctl/activity; echo done > /run/agentctl/activity")
	if _, err := x.Input(ctx, "a", api.InputRequest{Text: "hello", Unattended: true}); err != nil {
		t.Errorf("quick work: %v", err)
	}

	// Limits change without a restart where the cluster can do that.
	pid := sh("cat /proc/1/stat | cut -d' ' -f22")
	if err := x.SetLimits(ctx, "a", api.LimitsRequest{MemoryMB: 700}); err != nil && !errors.As(err, new(userError)) {
		t.Error(err)
	} else if err == nil {
		until(t, "the new limit counts", 20*time.Second, func() bool {
			return strings.Contains(sh("cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/memory/memory.limit_in_bytes 2>/dev/null; true"), "734003200")
		})
	}
	if now := sh("cat /proc/1/stat | cut -d' ' -f22"); now != pid {
		t.Error("changing limits restarted it")
	}

	session := sh("cat ~/.agentctl/session")
	first, err := x.Sessions(ctx, "a")
	if err != nil {
		t.Error(err)
	}
	if err := x.SetState(ctx, "a", "off"); err != nil || get().State != "off" {
		t.Fatalf("%+v %v", get(), err)
	}
	if off, err := x.Sessions(ctx, "a"); err != nil || len(off) != len(first) {
		t.Errorf("while off: %v %v", off, err)
	}
	if s, err := x.Logs(ctx, "a"); err != nil || !strings.Contains(s, "started claude") {
		t.Errorf("output of a pod that is gone: %q %v", s, err)
	}
	if err := x.SetState(ctx, "a", "on"); err != nil {
		t.Fatal(err)
	}
	running("it runs again")
	if got := sh("cat ~/.agentctl/session"); got != session {
		t.Errorf("another conversation: %s, was %s", got, session)
	}
	// Codex's prompts depend on this file, so the agent must not be able to change it.
	if got := sh("head -c 9 /etc/codex/requirements.toml; stat -c ' %U' /etc/codex /etc/codex/requirements.toml; rm -f /etc/codex/requirements.toml 2>/dev/null || echo kept"); !strings.HasPrefix(got, "# Codex's root\n root\nkept") {
		t.Errorf("Codex's managed settings: %q", got)
	}
	if to, err := x.Switch(ctx, "a", ""); err != nil {
		t.Error(err)
	} else {
		running("it runs with a new conversation")
		if got := sh("cat ~/.agentctl/session"); got != to.ID {
			t.Errorf("got %s, want %s", got, to.ID)
		}
	}

	// Kubernetes brings back what dies.
	was := sh("hostname; cat /proc/1/stat | cut -d' ' -f22")
	if _, err := c.do(ctx, "delete", "pod", c.pod("a"), "--wait=false"); err != nil {
		t.Fatal(err)
	}
	until(t, "a new pod comes", time.Minute, func() bool {
		out, err := c.exec(ctx, "a", "", "sh", "-c", "hostname; cat /proc/1/stat | cut -d' ' -f22")
		return err == nil && strings.TrimSpace(out) != was
	})
	running("it runs after its pod was deleted")

	// Work that is only in the cluster is noticed before it is deleted.
	sh(`cd "$AGENT_DIR" && git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m precious && touch new`)
	cmd, err := x.GitCommand(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	git(t, src, "-c", "protocol.ext.allow=always", "fetch", "-q", "ext::"+strings.Join(cmd.Argv, " "), "+refs/heads/*:refs/remotes/a/*")
	sh(`cd "$AGENT_DIR" && git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m unfetched`)
	p, err := x.Doomed(ctx, "a")
	if err != nil || p.Changes != 1 || p.CommitCount != 1 || !strings.Contains(p.Commits[0], "unfetched") {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := d.clusters.drop("k"); err == nil {
		t.Error("forgot a cluster in use")
	}
	if err := x.Purge(ctx, "a", p.Check); err != nil {
		t.Fatal(err)
	}
	if left, err := c.get(ctx, "statefulsets,pods,persistentvolumeclaims", "-o", "name"); err != nil || strings.TrimSpace(left) != "" {
		t.Errorf("left behind: %s %v", left, err)
	}
	if _, err := d.clusters.drop("k"); err != nil {
		t.Error(err)
	}
}

func TestMoveInACluster(t *testing.T) { // from the host into it, and back
	t.Parallel()
	d, x, src := realCluster(t)
	ctx := t.Context()
	t.Cleanup(func() {
		exec.Command("docker", "rm", "-f", d.cname("a")).Run()
		exec.Command("docker", "volume", "rm", d.volume("a")).Run()
	})
	if err := d.Add(ctx, api.AddRequest{Name: "a", Type: "claude", Repo: src, Image: "fake", MemoryMB: 512, CPUs: 1}); err != nil {
		t.Fatal(err)
	}
	if err := d.SignIn(ctx, "a", api.SignInRequest{Auth: api.AuthAPIKey, Key: "sk-test-key", Trust: true}); err != nil {
		t.Fatal(err)
	}
	up := func(where *Daemon) bool {
		a, err := where.Get(ctx, "a")
		s, _ := where.box.exec(ctx, "a", "", "sh", "-c", "tmux capture-pane -p -t main")
		return err == nil && a.State == "running" && strings.Contains(s, "ready")
	}
	until(t, "the host's agent runs", time.Minute, func() bool { return up(d) })
	in := func(where *Daemon, script string) string {
		t.Helper()
		out, err := where.box.exec(ctx, "a", "", "sh", "-c", script)
		if err != nil {
			t.Fatal(err, out)
		}
		return strings.TrimSpace(out)
	}
	talk := in(d, `echo draft > "$AGENT_DIR/draft"; cat ~/.agentctl/session`)
	move := func(from, to *Daemon, target string, keep bool) {
		t.Helper()
		q, err := from.Move(ctx, "a", api.MoveRequest{Target: target, Keep: keep})
		if err == nil && q.Old != nil { // from the time before
			if q.Old.CommitCount != 0 {
				t.Errorf("%+v", q.Old)
			}
			q, err = from.Move(ctx, "a", api.MoveRequest{Target: target, Replace: q.Old.Check, Keep: keep})
		}
		if err != nil || q.Old != nil {
			t.Fatal(q, err)
		}
		until(t, "the move ends", 2*time.Minute, func() bool { s, _ := from.moveStatus("a"); return s.State != "working" })
		if s, _ := from.moveStatus("a"); s.State != "done" {
			t.Fatalf("%+v", s)
		}
		until(t, "it runs there", time.Minute, func() bool { return up(to) })
		if got := in(to, `cat "$AGENT_DIR/draft" ~/.agentctl/session`); got != "draft\n"+talk {
			t.Errorf("arrived with %q", got)
		}
	}
	move(d, x, d.links.id()+"/k", false)
	if _, ok := d.store.get("a"); ok {
		t.Error("the original was left behind")
	}
	move(x, d, d.links.id(), true)
	move(d, x, d.links.id()+"/k", false) // over the old copy in the cluster
	move(x, d, d.links.id(), false)
	if left, err := x.cluster.get(ctx, "statefulsets,pods,persistentvolumeclaims", "-o", "name"); err != nil || strings.TrimSpace(left) != "" {
		t.Errorf("left behind: %s %v", left, err)
	}
}
