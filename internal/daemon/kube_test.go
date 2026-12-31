package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reyale/remote-command/internal/api"
)

func TestWhatPodsSay(t *testing.T) {
	set := func(replicas, name string) string {
		return `{"kind":"StatefulSet","metadata":{"name":"agent-` + name + `","labels":{"agentctl.agent":"` + name + `"},"annotations":{"agentctl.image":"i"}},"spec":{"replicas":` + replicas + `}}`
	}
	pod := func(name, status string) string {
		return `{"kind":"Pod","metadata":{"uid":"u","labels":{"agentctl.agent":"` + name + `"}},"status":` + status + `}`
	}
	for _, x := range []struct{ set, pod, status, note string }{
		{"1", `{"containerStatuses":[{"restartCount":2,"state":{"running":{}}}]}`, "running", ""},
		{"0", `{"containerStatuses":[{"state":{"running":{}}}]}`, "exited", ""},
		{"1", ``, "starting", ""},
		{"1", `{"containerStatuses":[{"state":{"waiting":{"reason":"ContainerCreating"}}}]}`, "starting", ""},
		{"1", `{"containerStatuses":[{"state":{"waiting":{"reason":"ImagePullBackOff","message":"no such\u001b[2J image"}}}]}`, "starting", "ImagePullBackOff: no such[2J image"},
		{"1", `{"containerStatuses":[{"state":{"waiting":{"reason":"CrashLoopBackOff"}},"lastState":{"terminated":{}}}]}`, "restarting", ""},
		{"1", `{"containerStatuses":[{"state":{"terminated":{}}}]}`, "restarting", ""},
		{"1", `{"conditions":[{"type":"PodScheduled","status":"False","message":"0/1 nodes: Insufficient memory"}]}`, "starting", "The cluster has no place for it: 0/1 nodes: Insufficient memory"},
	} {
		items := set(x.set, "a")
		if x.pod != "" {
			items += "," + pod("a", x.pod)
		}
		list, err := parseItems(`{"items":[` + items + `]}`)
		got := boxes(list)["a"]
		if err != nil || got.State.Status != x.status || got.Note != x.note {
			t.Errorf("%s %s: %+v %v", x.set, x.pod, got, err)
		}
	}
	// A tool pod is not the agent.
	list, _ := parseItems(`{"items":[` + set("0", "a") + `,{"kind":"Pod","metadata":{"labels":{"agentctl.agent":"a","agentctl.tool":"yes"}},"status":{"containerStatuses":[{"state":{"running":{}}}]}}]}`)
	if got := boxes(list)["a"]; got.up() {
		t.Errorf("%+v", got)
	}
}

func TestKubernetesNumbers(t *testing.T) {
	for s, want := range map[string]float64{"4": 4, "250m": 0.25, "1500000000n": 1.5, "2Ki": 2048, "1.5Gi": 1.5 * (1 << 30), "3G": 3e9, "": 0} {
		if got := quantity(s); got < want*0.9999 || got > want*1.0001 {
			t.Errorf("%q: %v", s, got)
		}
	}
}

func TestRegistryThatAClusterAdvertises(t *testing.T) {
	js := func(s string) string {
		b, _ := json.Marshal(map[string]any{"data": map[string]string{"localRegistryHosting.v1": s}})
		return string(b)
	}
	for _, x := range [][3]string{
		{js("help: https://x.io/a\nhost: 127.0.0.1:15000\nhostFromClusterNetwork: r:5000\nhostFromContainerRuntime: r:5001\n"), "127.0.0.1:15000", "r:5001"},
		{js("host: \"localhost:5000\"\n"), "localhost:5000", "localhost:5000"},
		{js(""), "", ""}, {"{}", "", ""}, {"no", "", ""},
	} {
		if push, pull := hosting(x[0]); push != x[1] || pull != x[2] {
			t.Errorf("%s: %q %q", x[0], push, pull)
		}
	}
	for s, ok := range map[string]bool{"ghcr.io/me": true, "127.0.0.1:5000": true, "r.lan:80/a/b": true, "-x": false, "a b": false, "a/../b": false, "http://x": false} {
		if registryRE.MatchString(s) != ok {
			t.Errorf("%q", s)
		}
	}
}

func TestPasswordsInAddressesStayHere(t *testing.T) {
	for a, want := range map[string]string{
		"https://me:secret@example.com/x.git": "https://example.com/x.git", "https://token@example.com/x": "https://example.com/x",
		"git@github.com:me/x.git": "git@github.com:me/x.git", "ssh://git@example.com/x": "ssh://git@example.com/x", "/srv/x": "/srv/x",
	} {
		if got := noPassword(a); got != want {
			t.Errorf("%q: %q", a, got)
		}
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	args = append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)
	if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// source makes a repository with one commit that its origin has, and one more.
func source(t *testing.T, dir string) string {
	t.Helper()
	up, src := filepath.Join(dir, "up.git"), filepath.Join(dir, "src")
	git(t, dir, "init", "-q", "--bare", up)
	git(t, dir, "clone", "-q", up, src)
	git(t, src, "commit", "-q", "--allow-empty", "-m", "first")
	git(t, src, "push", "-q", "origin", "HEAD")
	git(t, src, "commit", "-q", "--allow-empty", "-m", "not pushed")
	return src
}

// away is a daemon with a cluster that does not answer.
func away(t *testing.T) (*Daemon, *Daemon) {
	t.Helper()
	d := newDaemon(t)
	d.cfg.Repos = t.TempDir()
	x, err := d.newCluster(clusterConfig{Name: "k", Kubeconfig: "/nonexistent", Context: "c", Namespace: "n", Push: "r", Pull: "r", StorageGB: 1})
	if err != nil {
		t.Fatal(err)
	}
	x.cluster.ready = true
	d.clusters.all["k"] = x
	return d, x
}

func TestClusterTakesCodeFromTheOrigin(t *testing.T) {
	d, x := away(t)
	src := source(t, d.cfg.Repos)
	git(t, d.cfg.Repos, "init", "-q", filepath.Join(d.cfg.Repos, "no-origin"))
	if got := x.Repos(); len(got) != 1 || got[0] != src {
		t.Errorf("listed %v", got)
	}
	if o, err := x.Origin(t.Context(), src); err != nil || o.Unpushed != 1 || !strings.HasSuffix(o.Address, "/up.git") {
		t.Errorf("%+v %v", o, err)
	}
	if err := x.Add(t.Context(), api.AddRequest{Name: "a", Type: "claude", Repo: src}); err != nil {
		t.Fatal(err)
	}
	r, _ := x.agent("a")
	if r.Dir != "/work/a" || r.MemoryMB != 4096 {
		t.Errorf("%+v", r)
	}
	out, err := run(t.Context(), "git", "-C", x.cluster.staging("a"), "log", "--format=%s")
	if err != nil || out != "first\n" {
		t.Errorf("the clone has %q %v", out, err)
	}
	for _, q := range []api.AddRequest{
		{Name: "b", Type: "claude", Dir: src}, {Name: "b", Type: "claude", Repo: src, Image: "ubuntu"},
		{Name: "b", Type: "claude", Repo: filepath.Join(d.cfg.Repos, "no-origin")},
	} {
		if err := x.Add(t.Context(), q); err == nil {
			t.Errorf("accepted %+v", q)
		}
	}
	if len(d.store.everything()) != 0 {
		t.Error("the agent was put on the host")
	}
}

func TestClusterLooksLikeAHost(t *testing.T) {
	d, x := away(t)
	x.store.put(record{Name: "a", Type: "claude", Auth: "apikey", Dir: "/work/a", Image: DefaultImage, MemoryMB: 512, CPUs: 1})
	x.cluster.list(t.Context()) // fails
	code, body := local(d, "GET", "/v1/all", "")
	var hs []api.HostAgents
	if err := json.Unmarshal([]byte(body), &hs); err != nil || code != 200 || len(hs) != 2 {
		t.Fatalf("%d %s", code, body)
	}
	if k := hs[1]; k.Name != "k" || k.Kind != "k8s" || k.Status != "offline" || len(k.Agents) != 1 || k.Agents[0].Name != "a" {
		t.Errorf("%+v", k)
	}
	for path, want := range map[string]int{
		"/v1/hosts/k/agents/a%2Fgit": 400, "/v1/hosts/k/agents/a%2F..%2F..%2Fweb/logs": 400, "/v1/hosts/k/repos": 200, "/v1/hosts/k8s-k/repos": 200, "/v1/hosts/other/repos": 400,
		"/v1/hosts/k/clusters": 400, "/v1/hosts/k/web": 400, // a cluster has none of this host's settings
	} {
		if code, body := local(d, "GET", path, ""); code != want {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	if _, err := d.clusters.drop("k"); err == nil {
		t.Error("forgot a cluster that still has an agent")
	}
	// Linked hosts and clusters: only the host that manages a cluster can use it.
	w := httptest.NewRecorder()
	d.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/v1/hosts/k/repos", nil))
	if w.Code != http.StatusBadRequest {
		t.Errorf("this host's own API answers for a cluster: %d", w.Code)
	}
}

func TestClustersAreRemembered(t *testing.T) {
	d, x := away(t)
	x.store.put(record{Name: "a", Type: "claude", Dir: "/work/a"})
	if err := d.clusters.save(); err != nil {
		t.Fatal(err)
	}
	again, err := New(d.cfg)
	if err != nil {
		t.Fatal(err)
	}
	k := again.clusters.find("k")
	if k == nil || k.cluster.cfg != x.cluster.cfg || len(k.store.all()) != 1 {
		t.Errorf("%+v", k)
	}
	if st, err := os.Stat(d.clusters.path()); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", st, err)
	}
}

func TestPodsAreShutIn(t *testing.T) {
	_, x := away(t)
	b, err := json.Marshal(x.cluster.statefulSet(record{Name: "a", Type: "claude", Auth: "apikey", Dir: "/work/a", MemoryMB: 512, CPUs: 1.5}, "sha256:0123456789abcdef0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"automountServiceAccountToken":false`, `"runAsNonRoot":true`, `"allowPrivilegeEscalation":false`, `"drop":["ALL"]`,
		`"limits":{"cpu":"1500m","memory":"512Mi"}`, `"image":"r/agentctl:0123456789abcdef0123"`, `"seccompProfile":{"type":"RuntimeDefault"}`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("no %s in %s", want, b)
		}
	}
}
