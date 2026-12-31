package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/reyale/remote-command/internal/api"
)

func TestOnlyLocalContextsAreFound(t *testing.T) {
	js := `{"clusters":[{"name":"near","cluster":{"server":"https://127.0.0.1:6443"}},{"name":"far","cluster":{"server":"https://k8s.example.com"}},{"name":"own","cluster":{"server":"https://10.9.9.9:6443"}}],
	"users":[{"name":"cert","user":{}},{"name":"cloud","user":{"exec":{"command":"x"}}}],
	"contexts":[{"name":"a","context":{"cluster":"near","user":"cert"}},{"name":"b","context":{"cluster":"far","user":"cert"}},{"name":"c","context":{"cluster":"near","user":"cloud"}},{"name":"d","context":{"cluster":"own","user":"cert"}},{"name":"e","context":{"cluster":"none","user":"cert"}}]}`
	var got []string
	for _, p := range localContexts(js, "f", func(h string) bool { return h == "10.9.9.9" || isOwnAddress(h) }) {
		got = append(got, p.context)
	}
	if strings.Join(got, " ") != "a d" {
		t.Errorf("found %v", got)
	}
	if len(localContexts("junk", "f", isOwnAddress)) != 0 {
		t.Error("made something of junk")
	}
}

func TestClusterNames(t *testing.T) {
	for s, want := range map[string]string{"k3d-dev": "dev", "kind-kind": "kind", "default": "k8s", "": "k8s", "Me@My_Lab": "me-my-lab", "k3d-": "k8s",
		strings.Repeat("a", 30) + "-b": strings.Repeat("a", 30)} {
		if got := clusterName(s); got != want || !nameRE.MatchString(got) {
			t.Errorf("%q: %q", s, got)
		}
	}
}

// standIns puts a kubectl in the PATH that knows one cluster, and no Docker. The
// cluster's ID is in the returned file; without it the cluster does not answer.
func standIns(t *testing.T) (id string) {
	t.Helper()
	dir, home := t.TempDir(), t.TempDir()
	id = filepath.Join(dir, "id")
	js := `{"clusters":[{"name":"c","cluster":{"server":"https://127.0.0.1:1"}}],"contexts":[{"name":"k3d-dev","context":{"cluster":"c","user":"u"}}]}`
	kubectl := `#!/bin/sh
echo "$*" >> ` + dir + `/calls
case "$*" in
*"config view"*) echo '` + js + `'; exit ;;
*current-context*) echo k3d-dev; exit ;;
esac
[ -e ` + id + ` ] || { echo "no answer" >&2; exit 1; }
case "$*" in
*kube-system*) cat ` + id + ` ;;
*local-registry-hosting*) echo '{"data":{"localRegistryHosting.v1":"host: r:5000"}}' ;;
*can-i*) echo yes ;;
*) echo '{"items":[]}' ;;
esac
`
	for name, text := range map[string]string{"kubectl": kubectl, "docker": "#!/bin/sh\nexit 1\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.Mkdir(filepath.Join(home, ".kube"), 0o700)
	os.WriteFile(filepath.Join(home, ".kube", "config"), []byte("x"), 0o600)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	return id
}

func TestDiscoveredClusters(t *testing.T) {
	id := standIns(t)
	is := func(uid string) {
		if err := os.WriteFile(id, []byte(uid), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d := newDaemon(t)
	s := d.clusters
	ctx, cancel := context.WithCancel(t.Context())
	s.ctx = ctx
	t.Cleanup(func() {
		cancel()
		for _, stop := range s.stop {
			stop()
		}
	})
	missed := map[string]int{}
	look := func() { t.Helper(); s.look(ctx, map[string]string{}, missed) }
	names := func() string {
		var out []string
		for _, x := range s.list() {
			out = append(out, x.node+":"+x.cluster.cfg.UID)
		}
		return strings.Join(out, " ")
	}
	want := func(what, w string) {
		t.Helper()
		if got := names(); got != w {
			t.Fatalf("%s: %q, want %q", what, got, w)
		}
	}
	look()
	want("one that does not answer", "")
	is("one")
	look()
	look()
	want("found once", "dev:one")
	if b, _ := os.ReadFile(filepath.Join(filepath.Dir(id), "calls")); strings.Contains(string(b), "apply") || strings.Contains(string(b), "create") {
		t.Errorf("looking changed the cluster: %s", b)
	}
	if k := s.find("dev").cluster.cfg; !k.Found || k.Push != "r:5000" {
		t.Errorf("%+v", k)
	}

	os.Remove(id)
	look()
	want("missed once", "dev:one")
	look()
	want("gone", "")

	is("one")
	look()
	s.find("dev").store.put(record{Name: "a", Type: "claude", Dir: "/work/a"})
	os.Remove(id)
	look()
	look()
	want("gone but with an agent", "dev:one")
	is("two")
	look()
	want("made anew", "dev:two")
	if len(s.find("dev").store.all()) != 1 {
		t.Error("lost the agent")
	}
	if _, err := s.drop("dev"); err == nil {
		t.Error("dropped one with an agent")
	}
	// The owner's own settings win, and the agent stays.
	if _, err := s.add(ctx, api.ClusterRequest{Name: "lab"}); err == nil {
		t.Error("added a cluster in use under a second name")
	}
	if _, err := s.add(ctx, api.ClusterRequest{Name: "dev", Registry: "ghcr.io/me"}); err != nil {
		t.Fatal(err)
	}
	look()
	if k := s.find("dev"); k.cluster.cfg.Found || k.cluster.cfg.Push != "ghcr.io/me" || len(k.store.all()) != 1 {
		t.Errorf("%+v", k.cluster.cfg)
	}
	s.find("dev").store.drop("a")
	if _, err := s.drop("dev"); err != nil {
		t.Fatal(err)
	}
	look()
	want("dropped by hand, still here", "dev:two")
	if v, err := s.drop("dev"); err != nil || !v.Found {
		t.Fatal(v, err)
	}
	look()
	want("hidden", "")
	again, err := New(d.cfg)
	if err != nil || len(again.clusters.hidden) != 1 || len(again.clusters.list()) != 0 {
		t.Errorf("not remembered as hidden: %v", err)
	}
	if _, err := s.add(ctx, api.ClusterRequest{Name: "dev"}); err != nil {
		t.Fatal(err)
	}
	want("back", "dev:two")
	if len(s.hidden) != 0 {
		t.Error("still hidden")
	}
}

func TestLinkedHostsShareClusters(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	link(t, a, b)
	addTo := func(d *Daemon) *Daemon {
		x, err := d.newCluster(clusterConfig{Name: "k", Kubeconfig: "/nonexistent", Context: "c", Namespace: "n", Push: "r", Pull: "r", StorageGB: 1})
		if err != nil {
			t.Fatal(err)
		}
		x.cluster.kubectl = filepath.Join(t.TempDir(), "kubectl")
		if err := os.WriteFile(x.cluster.kubectl, []byte("#!/bin/sh\necho '{\"items\":[]}'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		x.store.put(record{Name: "x", Type: "claude", Auth: "apikey", Dir: "/work/x", MemoryMB: 512, CPUs: 1})
		d.clusters.all["k"] = x
		return x
	}
	x := addTo(a)
	b.links.checkAll(t.Context())
	find := func(name string) *api.NodeAgents {
		t.Helper()
		_, body := local(b, "GET", "/v1/all", "")
		var hs []api.NodeAgents
		if err := json.Unmarshal([]byte(body), &hs); err != nil {
			t.Fatal(err)
		}
		for _, h := range hs {
			if h.Name == name {
				return &h
			}
		}
		return nil
	}
	k := find("k")
	if k == nil || k.Kind != "k8s" || k.Via != "one" || len(k.Agents) != 1 || k.Agents[0].Name != "x" {
		t.Fatalf("%+v", k)
	}
	memory := func() int64 { r, _ := x.store.get("x"); return r.MemoryMB }
	for i, host := range []string{"k", k.ID} {
		mb := int64(300 + i)
		if code, body := local(b, "PUT", "/v1/nodes/"+host+"/agents/x/limits", fmt.Sprintf(`{"memory_mb":%d}`, mb)); code != 200 || memory() != mb {
			t.Errorf("%s: %d %s %d", host, code, body, memory())
		}
	}
	for path, want := range map[string]int{
		"/v1/nodes/k/repos": 200, "/v1/nodes/k/agents/nope": 400, "/v1/nodes/k/agents/a%2F..%2Fx": 400,
		"/v1/nodes/k/agents/x/attach": 404, "/v1/nodes/k/agents/x/git": 404, "/v1/nodes/k/clusters": 404, // commands do not travel
	} {
		if code, body := local(b, "GET", path, ""); code != want {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	// A host does not pass calls on, so they cannot go round in circles.
	if code, _, err := a.links.send(t.Context(), a.links.known()[0], "GET", "/v1/nodes/k/repos", nil); err != nil || code != 400 {
		t.Errorf("passed on: %d %v", code, err)
	}
	addTo(b)
	if own, theirs := find("k"), find("one.k"); own == nil || own.Via != "" || theirs == nil || theirs.Via != "one" {
		t.Errorf("same name: %+v %+v", own, theirs)
	}
}
