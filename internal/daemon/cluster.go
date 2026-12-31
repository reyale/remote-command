package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// clusters are the Kubernetes clusters that this host manages. Each is a Daemon
// of its own, with its own agents, that shares this host's recipes and settings.
// To users it is one more node, on the same level as the hosts.
type clusters struct {
	d *Daemon

	mu   sync.Mutex
	ctx  context.Context // set once the daemon runs
	all  map[string]*Daemon
	stop map[string]func()

	hidden       []clusterConfig // discovered ones that the owner took off the list
	lacksKubectl bool            // there is a cluster here, but no kubectl
}

func openClusters(d *Daemon) (*clusters, error) {
	s := &clusters{d: d, all: map[string]*Daemon{}, stop: map[string]func(){}}
	b, err := os.ReadFile(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	var list []clusterConfig
	if err == nil {
		err = json.Unmarshal(b, &list)
	}
	for _, c := range list {
		if c.Hidden {
			s.hidden = append(s.hidden, c)
		} else if err == nil {
			s.all[c.Name], err = d.newCluster(c)
		}
	}
	return s, err
}

func (s *clusters) path() string { return filepath.Join(s.d.cfg.Home, "clusters.json") }

func (s *clusters) save() error { // the caller holds mu
	list := slices.Clone(s.hidden)
	for _, x := range s.all {
		list = append(list, x.cluster.cfg)
	}
	slices.SortFunc(list, func(a, b clusterConfig) int { return strings.Compare(a.Name, b.Name) })
	if list == nil {
		list = []clusterConfig{}
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(s.path(), b)
}

func (d *Daemon) newCluster(cc clusterConfig) (*Daemon, error) {
	cfg := d.cfg
	cfg.Home = filepath.Join(d.cfg.Home, "clusters", cc.Name)
	cfg.Owner = digest([]byte(cfg.Home))
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		return nil, err
	}
	st, err := openStore(filepath.Join(cfg.Home, "agents.json"))
	if err != nil {
		return nil, fmt.Errorf("reading the agents of cluster %s: %w", cc.Name, err)
	}
	js, err := openJobs(cfg.Home)
	if err != nil {
		return nil, fmt.Errorf("reading the jobs of cluster %s: %w", cc.Name, err)
	}
	x := &Daemon{cfg: cfg, jobs: js, store: st, node: cc.Name, locks: map[string]*sync.Mutex{}, signIns: map[string]*signInJob{},
		sampler: newSampler(cfg.Home), recipes: d.recipes, notify: d.notify, web: d.web, found: d.found, links: d.links}
	x.builds = &builder{d: x, one: d.builds.one, last: map[string]*build{}}
	x.cluster = &cluster{d: x, cfg: cc, kubectl: findProgram("kubectl"), pushed: map[string]bool{}}
	x.box = x.cluster
	x.cluster.api = x.Handler()
	return x, nil
}

// morePath has folders that a service's PATH often lacks. kubectl may need
// programs from them to sign in to a cluster.
func morePath() {
	home, _ := os.UserHomeDir()
	path := os.Getenv("PATH")
	for _, p := range []string{filepath.Join(home, ".local/bin"), "/usr/local/bin", "/snap/bin", filepath.Join(home, "google-cloud-sdk/bin")} {
		if !slices.Contains(filepath.SplitList(path), p) {
			path += string(filepath.ListSeparator) + p
		}
	}
	os.Setenv("PATH", path)
}

func findProgram(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return name
}

func (s *clusters) list() []*Daemon {
	if s == nil { // a cluster's own Daemon has no clusters
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*Daemon
	for _, x := range s.all {
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b *Daemon) int { return strings.Compare(a.node, b.node) })
	return out
}

func (s *clusters) find(node string) *Daemon {
	for _, x := range s.list() {
		if node == x.node || node == "k8s-"+x.node {
			return x
		}
	}
	return nil
}

func (s *clusters) run(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx = ctx
	for _, x := range s.all {
		s.begin(x)
	}
	if s.d.cfg.FindClusters {
		go s.scout(ctx)
	}
}

func (s *clusters) begin(x *Daemon) { // the caller holds mu
	if s.ctx == nil {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	var all sync.WaitGroup
	all.Go(func() {
		for x.reconcile(ctx) != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
		}
		x.watch(ctx)
	})
	all.Go(func() { x.watchActivity(ctx) })
	all.Go(func() { x.runJobs(ctx) })
	all.Go(func() { x.runMessages(ctx) })
	all.Go(func() { x.cluster.run(ctx) })
	s.stop[x.node] = func() { cancel(); all.Wait() }
}

var kubeName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// hosting reads where a cluster says its registry is, by the convention that
// local clusters follow: a ConfigMap called local-registry-hosting.
func hosting(js string) (push, pull string) {
	var m struct{ Data map[string]string }
	if json.Unmarshal([]byte(js), &m) != nil {
		return "", ""
	}
	at := map[string]string{}
	for l := range strings.Lines(m.Data["localRegistryHosting.v1"]) {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok {
			at[k] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	push = at["host"]
	if pull = at["hostFromContainerRuntime"]; pull == "" {
		pull = push
	}
	return push, pull
}

var registryRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*(:[0-9]+)?(/[a-z0-9][a-z0-9._-]*)*$`)

func (s *clusters) add(ctx context.Context, q api.ClusterRequest) (api.Cluster, error) {
	var out api.Cluster
	cc := clusterConfig{Name: q.Name, Kubeconfig: q.Kubeconfig, Context: q.Context, Namespace: q.Namespace,
		Push: strings.TrimSuffix(q.Registry, "/"), Pull: strings.TrimSuffix(q.PullRegistry, "/"), PullSecret: q.PullSecret, StorageGB: q.StorageGB}
	if cc.Namespace == "" {
		cc.Namespace = "agentctl"
	}
	if cc.StorageGB == 0 {
		cc.StorageGB = 20
	}
	switch {
	case !nameRE.MatchString(cc.Name):
		return out, badf("names use a-z, 0-9 and dashes, up to 31 characters")
	case !kubeName.MatchString(cc.Namespace) || cc.PullSecret != "" && !kubeName.MatchString(cc.PullSecret):
		return out, badf("that is not a name Kubernetes accepts")
	case cc.StorageGB < 1 || cc.StorageGB > 10000:
		return out, badf("storage is in GB for each agent, from 1 to 10000")
	}
	if cc.Kubeconfig == "" { // one that was discovered, or else what kubectl uses
		s.mu.Lock()
		known := slices.Clone(s.hidden)
		if x := s.all[cc.Name]; x != nil {
			known = append(known, x.cluster.cfg)
		}
		s.mu.Unlock()
		for _, k := range known {
			if k.Name == cc.Name && cc.Context == "" {
				cc.Kubeconfig, cc.Context = k.Kubeconfig, k.Context
			}
		}
		if cc.Kubeconfig == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return out, err
			}
			cc.Kubeconfig = filepath.Join(home, ".kube", "config")
		}
	}
	if !filepath.IsAbs(cc.Kubeconfig) {
		return out, badf("the kubeconfig must be a full path")
	}
	if _, err := os.Stat(cc.Kubeconfig); err != nil {
		return out, badf("cannot read the kubeconfig: %v", err)
	}
	for _, h := range s.d.found.Nodes(time.Now()) {
		if h.Name == cc.Name && h.Kind == "" && (h.Self || h.Linked) {
			return out, badf("there is already a node called %q", cc.Name)
		}
	}
	x, err := s.d.newCluster(cc)
	if err != nil {
		return out, err
	}
	c := x.cluster
	if _, err := exec.LookPath(c.kubectl); err != nil {
		return out, badf("kubectl is not installed on this host")
	}
	if cc.Context == "" {
		v, err := runIn(ctx, "", c.kubectl, "config", "--kubeconfig="+cc.Kubeconfig, "current-context")
		if err != nil {
			return out, badf("%s names no current context; give one with --context", cc.Kubeconfig)
		}
		c.cfg.Context = strings.TrimSpace(v)
	}
	if _, err := c.get(ctx, "--raw", "/version"); err != nil {
		return out, badf("the cluster does not answer: %v", err)
	}
	c.cfg.UID, _ = c.identity(ctx) // not everyone may read it
	if c.cfg.Push == "" {
		c.registry(ctx)
	}
	if c.cfg.Push == "" {
		return out, c.noRegistry()
	}
	if c.cfg.Pull == "" {
		c.cfg.Pull = c.cfg.Push
	}
	if !registryRE.MatchString(c.cfg.Push) || !registryRE.MatchString(c.cfg.Pull) {
		return out, badf("%q is not a registry address", c.cfg.Push)
	}
	if err := c.prepare(ctx); err != nil {
		return out, err
	}
	c.measure(ctx)
	if _, err := c.list(ctx); err != nil {
		return out, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.all[cc.Name]; old != nil {
		switch k := old.cluster.cfg; {
		case !k.Found:
			return out, badf("there is already a cluster called %q", cc.Name)
		case k.UID != c.cfg.UID:
			return out, badf("%q is another cluster, found on this host; choose a different name", cc.Name)
		case k.Namespace != c.cfg.Namespace && len(old.store.everything()) > 0:
			return out, badf("%s has agents in the namespace %s, so that cannot change", cc.Name, k.Namespace)
		}
	}
	for name, other := range s.all {
		if k := other.cluster.cfg; name != cc.Name && k.Found && k.UID == c.cfg.UID {
			if len(other.store.everything()) > 0 {
				return out, badf("this cluster is on the list as %s and has agents there; use that name", name)
			}
			if err := s.forget(name); err != nil {
				return out, err
			}
		}
	}
	hidden := s.hidden
	s.hidden = slices.DeleteFunc(slices.Clone(hidden), func(h clusterConfig) bool { return h.UID == c.cfg.UID })
	if err := s.swap(cc.Name, c.cfg); err != nil {
		s.hidden = hidden
		return out, err
	}
	x = s.all[cc.Name]
	x.cluster.contact(ctx, nil) // it just answered
	if _, err := x.imageID(ctx, DefaultImage); err == nil {
		x.builds.start("base", false) // so that the first agent does not wait for it
	}
	return x.cluster.about(), nil
}

func (c *cluster) noRegistry() error {
	return badf("the cluster does not say which registry it uses; give one with: agentctl cluster add %s --registry ADDRESS, as in ghcr.io/NAME", c.cfg.Name)
}

// prepare gets a cluster ready for its first agent.
func (c *cluster) prepare(ctx context.Context) error {
	c.mu.Lock()
	ready := c.ready
	c.mu.Unlock()
	if ready {
		return nil
	}
	if c.cfg.Push == "" {
		return c.noRegistry()
	}
	_, err := c.get(ctx, "namespace", c.cfg.Namespace, "-o", "name")
	if missing(err) {
		// The strictest of Kubernetes' standard policies, which agents' pods meet.
		err = c.apply(ctx, object{"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": c.cfg.Namespace,
			"labels": object{"app.kubernetes.io/managed-by": "agentctl", "pod-security.kubernetes.io/enforce": "restricted"}}})
		if err != nil {
			return err
		}
	}
	// An account that may use the namespace may still not be allowed to look it up.
	if may, e := c.do(ctx, "auth", "can-i", "create", "statefulsets"); strings.TrimSpace(may) != "yes" {
		if err == nil {
			err = e
		}
		if err != nil && !strings.Contains(err.Error(), "Forbidden") && strings.TrimSpace(may) != "no" {
			return badf("the cluster %s does not answer: %v", c.cfg.Name, err)
		}
		return badf("this kubeconfig may not run things in the namespace %s", c.cfg.Namespace)
	}
	c.mu.Lock()
	c.ready = true
	c.mu.Unlock()
	return nil
}

func (c *cluster) about() api.Cluster {
	return api.Cluster{Name: c.cfg.Name, Status: c.node().Status, Context: c.cfg.Context, Namespace: c.cfg.Namespace, Registry: c.cfg.Push, PullRegistry: c.cfg.Pull, Found: c.cfg.Found}
}

// drop takes a cluster off the list. It does not touch the cluster. A discovered
// one stays off until it is added by hand.
func (s *clusters) drop(name string) (api.Cluster, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.all[name]
	if x == nil {
		return api.Cluster{}, badf("this host has no cluster called %q", name)
	}
	var left []string
	for _, r := range x.store.everything() {
		left = append(left, r.Name)
	}
	if len(left) > 0 {
		return api.Cluster{}, badf("%s still has agents or their data: %s. Delete them first with: agentctl remove %s/NAME --purge", name, strings.Join(left, ", "), name)
	}
	hidden := s.hidden
	if cc := x.cluster.cfg; cc.Found {
		cc.Hidden = true
		s.hidden = append(slices.Clone(hidden), cc)
	}
	if err := s.forget(name); err != nil {
		s.hidden = hidden
		return api.Cluster{}, err
	}
	return x.cluster.about(), nil
}

func (s *clusters) forget(name string) error { // the caller holds mu
	x := s.all[name]
	delete(s.all, name)
	if err := s.save(); err != nil {
		s.all[name] = x
		return err
	}
	s.halt(name)
	if err := os.RemoveAll(x.cfg.Home); err != nil {
		log.Printf("cluster %s: %v", name, err)
	}
	return nil
}

// agents lists a cluster's agents, as last known if it does not answer.
func (c *cluster) agents(ctx context.Context) ([]api.Agent, error) {
	if c.node().Status != "offline" {
		as, err := c.d.List(ctx)
		if err == nil {
			c.mu.Lock()
			c.last = as
			c.mu.Unlock()
			return as, nil
		}
	}
	c.mu.Lock()
	last := c.last
	c.mu.Unlock()
	if last == nil {
		for _, r := range c.d.store.all() {
			last = append(last, c.d.view(r, nil))
		}
	}
	return last, nil
}

// capacity is the most that one agent can have, 0 if that is not known.
func (d *Daemon) capacity() (mb int64, cpus int) {
	if d.cluster == nil {
		return d.hostMB, d.hostCPUs
	}
	d.cluster.mu.Lock()
	defer d.cluster.mu.Unlock()
	return d.cluster.nodeMB, d.cluster.nodeCPU
}

// route passes calls for /v1/nodes/CLUSTER/... to that cluster, or to the linked
// host that manages it. Calls from linked hosts are not passed on again.
func (s *clusters) route(next http.Handler, peer bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The path stays escaped, so that a name cannot pass for more path.
		if rest, ok := strings.CutPrefix(r.URL.EscapedPath(), "/v1/nodes/"); ok {
			node, sub, _ := strings.Cut(rest, "/")
			node, _ = url.PathUnescape(node)
			if x := s.find(node); x != nil && sub != "" {
				path, err := url.PathUnescape("/v1/" + sub)
				if err != nil {
					reply(w, nil, badf("bad path"))
					return
				}
				r = r.Clone(r.Context())
				r.URL = &url.URL{Path: path, RawPath: "/v1/" + sub, RawQuery: r.URL.RawQuery}
				x.cluster.api.ServeHTTP(w, r)
				return
			}
			if k, ok := s.d.links.findCluster(node); ok && sub != "" && !peer {
				path := "/v1/nodes/" + url.PathEscape(k.name) + "/" + sub
				if r.URL.RawQuery != "" {
					path += "?" + r.URL.RawQuery
				}
				s.d.links.forward(w, r, k.via, path)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
