package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// The scout finds Kubernetes clusters that run on this host. It only reads: a
// cluster is not changed until someone puts an agent in it.

const (
	scoutEvery = 30 * time.Second
	k3sConfig  = "/etc/rancher/k3s/k3s.yaml"
)

// place is a way to reach a cluster.
type place struct{ name, kubeconfig, context string }

func (s *clusters) scout(ctx context.Context) {
	written := map[string]string{} // k3d cluster -> container that its kubeconfig came from
	missed := map[string]int{}
	for ctx.Err() == nil {
		s.look(ctx, written, missed)
		select {
		case <-ctx.Done():
		case <-time.After(scoutEvery):
		}
	}
}

// look brings the list of discovered clusters up to date.
func (s *clusters) look(ctx context.Context, written map[string]string, missed map[string]int) {
	kubectl := findProgram("kubectl")
	_, err := exec.LookPath(kubectl)
	places := s.k3d(ctx, written)
	home, _ := os.UserHomeDir()
	for _, f := range []string{filepath.Join(home, ".kube", "config"), k3sConfig} {
		if b, e := os.ReadFile(f); e != nil || len(b) == 0 {
			continue
		}
		if err != nil {
			if f == k3sConfig {
				places = append(places, place{})
			}
			continue
		}
		js, e := runIn(ctx, "", kubectl, "config", "view", "--kubeconfig="+f, "-o", "json") // leaves out keys
		if e == nil {
			places = append(places, localContexts(js, f, isOwnAddress)...)
		}
	}
	s.mu.Lock()
	s.lacksKubectl = err != nil && len(places) > 0
	s.mu.Unlock()
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, p := range places {
		c := &cluster{cfg: clusterConfig{Name: p.name, Kubeconfig: p.kubeconfig, Context: p.context, Namespace: "agentctl", StorageGB: 20, Found: true}, kubectl: kubectl}
		uid, err := c.identity(ctx)
		if err != nil || seen[uid] {
			continue // stopped, or one that a shorter way leads to as well
		}
		seen[uid] = true
		c.cfg.UID = uid
		c.registry(ctx)
		if err := s.found(c.cfg); err != nil {
			log.Printf("cluster %s: %v", p.name, err)
		}
	}
	if ctx.Err() == nil {
		s.tidy(seen, missed)
	}
}

// identity is the ID that Kubernetes gave to a namespace that every cluster has.
func (c *cluster) identity(ctx context.Context) (string, error) {
	out, err := c.get(ctx, "namespace", "kube-system", "-o", "jsonpath={.metadata.uid}")
	out = strings.TrimSpace(out)
	if err == nil && out == "" {
		err = errors.New("the cluster gave no ID")
	}
	return out, err
}

// registry fills in the registry that the cluster advertises, if any.
func (c *cluster) registry(ctx context.Context) {
	js, err := c.get(ctx, "configmap", "local-registry-hosting", "--namespace=kube-public", "-o", "json")
	if err != nil {
		return
	}
	if push, pull := hosting(js); registryRE.MatchString(push) && registryRE.MatchString(pull) {
		c.cfg.Push, c.cfg.Pull = push, pull
	}
}

// found adds or refreshes a discovered cluster.
func (s *clusters) found(cc clusterConfig) error {
	var taken []string
	for _, h := range s.d.links.hosts() {
		taken = append(taken, h.Name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx == nil || s.ctx.Err() != nil {
		return nil
	}
	if slices.ContainsFunc(s.hidden, func(h clusterConfig) bool { return h.UID == cc.UID }) {
		return nil
	}
	for name, x := range s.all {
		old := x.cluster.cfg
		same := old.Kubeconfig == cc.Kubeconfig && old.Context == cc.Context
		if old.UID != cc.UID && !same {
			continue
		}
		if !old.Found {
			return nil // the owner's own settings stand
		}
		moved := old.UID == cc.UID && !same && x.cluster.host().Status == "offline"
		if old.UID == cc.UID && !moved && (old.Push != "" || cc.Push == "") {
			return nil
		}
		// It moved, was made anew, or has a registry now.
		cc.Name = name
		return s.swap(name, cc)
	}
	base := clusterName(cc.Name)
	cc.Name = base
	for n := 2; cc.Name == s.d.host || slices.Contains(taken, cc.Name) || s.all[cc.Name] != nil; n++ {
		cc.Name = fmt.Sprintf("%s-%d", base[:min(len(base), 27)], n)
	}
	log.Printf("found the Kubernetes cluster %s on this host", cc.Name)
	return s.swap(cc.Name, cc)
}

// swap puts a cluster on the list, in place of what had that name. The agents
// stay. The caller holds mu.
func (s *clusters) swap(name string, cc clusterConfig) error {
	x, err := s.d.newCluster(cc)
	if err != nil {
		return err
	}
	old := s.all[name]
	if old != nil {
		x.store = old.store
	}
	s.all[name] = x
	if err := s.save(); err != nil {
		delete(s.all, name)
		if old != nil {
			s.all[name] = old
		}
		return err
	}
	s.halt(name)
	s.begin(x)
	return nil
}

func (s *clusters) halt(name string) { // the caller holds mu
	if stop := s.stop[name]; stop != nil {
		stop()
		delete(s.stop, name)
	}
}

// tidy forgets discovered clusters that are gone and hold nothing.
func (s *clusters) tidy(seen map[string]bool, missed map[string]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, x := range s.all {
		cc := x.cluster.cfg
		if !cc.Found || seen[cc.UID] || len(x.store.everything()) > 0 {
			delete(missed, name)
			continue
		}
		if missed[name]++; missed[name] < 2 {
			continue // it may only be busy
		}
		delete(missed, name)
		log.Printf("the Kubernetes cluster %s is gone from this host", name)
		if err := s.forget(name); err != nil {
			log.Printf("cluster %s: %v", name, err)
		}
	}
}

var notName = regexp.MustCompile(`[^a-z0-9]+`)

// clusterName makes a name for a cluster from that of its context.
func clusterName(s string) string {
	s = strings.ToLower(s)
	for _, p := range []string{"k3d-", "kind-"} {
		s = strings.TrimPrefix(s, p)
	}
	s = strings.Trim(notName.ReplaceAllString(s, "-"), "-")
	s = strings.TrimRight(s[:min(len(s), 31)], "-")
	if s == "" || s == "default" {
		return "k8s"
	}
	return s
}

// localContexts picks the contexts of a kubeconfig that lead to this machine.
func localContexts(js, file string, own func(string) bool) []place {
	var v struct {
		Clusters []struct {
			Name    string
			Cluster struct{ Server string }
		}
		Users []struct {
			Name string
			User map[string]any
		}
		Contexts []struct {
			Name    string
			Context struct{ Cluster, User string }
		}
	}
	if json.Unmarshal([]byte(js), &v) != nil {
		return nil
	}
	local, asks := map[string]bool{}, map[string]bool{}
	for _, c := range v.Clusters {
		u, err := url.Parse(c.Cluster.Server)
		local[c.Name] = err == nil && own(u.Hostname())
	}
	for _, u := range v.Users {
		// Signing in through another program means a cloud cluster behind a tunnel,
		// and that program might ask the owner things.
		asks[u.Name] = u.User["exec"] != nil || u.User["auth-provider"] != nil
	}
	var out []place
	for _, c := range v.Contexts {
		if local[c.Context.Cluster] && !asks[c.Context.User] {
			out = append(out, place{c.Name, file, c.Name})
		}
	}
	return out
}

func isOwnAddress(host string) bool {
	ip := net.ParseIP(host)
	if host == "localhost" || ip != nil && (ip.IsLoopback() || ip.IsUnspecified()) {
		return true
	}
	as, _ := net.InterfaceAddrs()
	return ip != nil && slices.ContainsFunc(as, func(a net.Addr) bool {
		n, ok := a.(*net.IPNet)
		return ok && n.IP.Equal(ip)
	})
}

var serverLine = regexp.MustCompile(`(?m)^(\s*server:\s*)\S+$`)

// k3d finds clusters that k3d runs in this host's Docker. They need not be in
// the owner's kubeconfig, so their own is copied to a file only the owner can read.
func (s *clusters) k3d(ctx context.Context, written map[string]string) []place {
	out, err := docker(ctx, "ps", "--no-trunc", "--filter", "label=app=k3d", "--filter", "label=k3d.role=server",
		"--format", `{{.ID}} {{.Label "k3d.cluster"}} {{.Label "k3d.server.api.port"}}`)
	if err != nil {
		return nil
	}
	var ps []place
	have := map[string]bool{}
	for l := range strings.Lines(out) {
		f := strings.Fields(l)
		if len(f) != 3 || !kubeName.MatchString(f[1]) || have[f[1]] {
			continue // a cluster can have several servers; one will do
		}
		file := filepath.Join(s.d.cfg.Home, "clusters", "k3d-"+f[1]+".kubeconfig")
		if written[f[1]] != f[0] {
			y, err := docker(ctx, "exec", f[0], "cat", k3sConfig)
			if err != nil || !serverLine.MatchString(y) {
				continue // still starting
			}
			y = serverLine.ReplaceAllString(y, "${1}https://127.0.0.1:"+f[2])
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err == nil {
				err = writeFile(file, []byte(y))
			}
			if err != nil {
				log.Printf("cluster %s: %v", f[1], err)
				continue
			}
			written[f[1]] = f[0]
		}
		have[f[1]] = true
		ps = append(ps, place{f[1], file, "default"})
	}
	return ps
}

// ---- Clusters of linked hosts

// shared lists this host's clusters for the hosts it is linked with.
func (s *clusters) shared(ctx context.Context) []api.HostAgents {
	list := s.list()
	out := make([]api.HostAgents, len(list))
	done := make(chan struct{})
	for i, x := range list {
		go func() {
			out[i] = x.cluster.report(ctx)
			done <- struct{}{}
		}()
	}
	for range list {
		<-done
	}
	return out
}

func (c *cluster) report(ctx context.Context) api.HostAgents {
	as, _ := c.agents(ctx)
	x := api.HostAgents{Host: c.host(), Agents: append([]api.Agent{}, as...)} // asked after: it may just have stopped answering
	x.MemoryMB, _ = c.d.capacity()
	c.mu.Lock()
	x.CPUs, x.Updated = c.allCPU, c.seen
	c.mu.Unlock()
	return x
}

// remote is a cluster that a linked host manages.
type remote struct {
	api.HostAgents
	via  linkedHost
	name string // what that host calls it
}

// clusters lists those of linked hosts. One whose name is in use here already is
// shown as HOST.NAME.
func (l *links) clusters() []remote {
	taken := map[string]bool{l.d.host: true}
	hosts := l.known()
	for _, h := range hosts {
		taken[h.Name] = true
	}
	for _, x := range l.d.clusters.list() {
		taken[x.host] = true
	}
	var out []remote
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, h := range hosts {
		c := l.contacts[h.ID]
		if c == nil {
			continue
		}
		for _, k := range c.clusters {
			if !nameRE.MatchString(k.Name) {
				continue
			}
			r := remote{HostAgents: k, via: h, name: k.Name}
			r.ID, r.Target, r.Kind, r.Via, r.Self, r.Linked = h.ID+".k8s-"+k.Name, h.ID+"/"+k.Name, "k8s", h.Name, false, true
			if taken[k.Name] {
				r.Name = h.Name + "." + k.Name
			}
			taken[r.Name] = true
			if c.status != "online" { // its agents may well be running, but nobody can tell
				r.Status, r.Metrics = c.status, nil
			}
			out = append(out, r)
		}
	}
	return out
}

func (l *links) findCluster(host string) (remote, bool) {
	for _, r := range l.clusters() {
		if host == r.Name || host == r.ID {
			return r, true
		}
	}
	return remote{}, false
}
