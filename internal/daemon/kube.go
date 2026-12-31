package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/reyale/remote-command/images/base"
	"github.com/reyale/remote-command/internal/api"
)

// cluster runs agents in a Kubernetes cluster, through kubectl, so that every way
// of signing in to a cluster works.
//
// An agent is a StatefulSet of one pod, with one volume for its home and its
// clone. While it is off, a tool pod on the same volume serves for signing in and
// for looking at files. The two never exist at the same time, since many volumes
// can only be used on one node.
type cluster struct {
	d       *Daemon
	cfg     clusterConfig
	kubectl string
	api     http.Handler

	mu      sync.Mutex
	pushed  map[string]bool // image IDs known to be in the registry
	online  bool
	tried   bool // false until the first contact
	seen    time.Time
	nodeMB  int64 // the largest node's, since an agent runs on one
	nodeCPU int
	allCPU  int
	ready   bool              // the namespace is there
	last    []api.Agent       // as last listed, for when the cluster is away
	live    map[string]string // agent -> ID of its running pod
}

type clusterConfig struct {
	Name       string `json:"name"`
	Kubeconfig string `json:"kubeconfig"`
	Context    string `json:"context"`
	Namespace  string `json:"namespace"`
	Push       string `json:"push"` // the registry, as this host reaches it
	Pull       string `json:"pull"` // and as the cluster's nodes do
	PullSecret string `json:"pull_secret,omitempty"`
	StorageGB  int    `json:"storage_gb"`
	UID        string `json:"uid,omitempty"`    // Kubernetes' own ID for it
	Found      bool   `json:"found,omitempty"`  // discovered, not added by hand
	Hidden     bool   `json:"hidden,omitempty"` // discovered, but the owner does not want it
}

const (
	kubeLabel  = "agentctl.owner"
	kubeAgent  = "agentctl.agent"
	kubeTool   = "agentctl.tool"
	kubeImage  = "agentctl.image"
	kubeConfig = "agentctl.config"

	toolLife = 30 * time.Minute // longer than signing in may take
	pullWait = 10 * time.Minute // an image is over 1 GB
)

// ---- kubectl

// call runs kubectl. The verb comes first, so that errors name it.
func (c *cluster) call(ctx context.Context, limit time.Duration, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	out, err := runIn(ctx, stdin, c.kubectl, c.args(args)...)
	if err != nil {
		err = errors.New(strings.Replace(err.Error(), c.kubectl, "kubectl", 1))
	}
	return out, err
}

func (c *cluster) args(args []string) []string {
	return slices.Concat(args[:1], []string{"--kubeconfig=" + c.cfg.Kubeconfig, "--context=" + c.cfg.Context, "--namespace=" + c.cfg.Namespace}, args[1:])
}

func (c *cluster) get(ctx context.Context, args ...string) (string, error) {
	return c.call(ctx, 6*time.Second, "", append([]string{"get", "--request-timeout=5s"}, args...)...)
}

func (c *cluster) do(ctx context.Context, args ...string) (string, error) {
	return c.call(ctx, time.Minute, "", args...)
}

type object = map[string]any

func (c *cluster) apply(ctx context.Context, objects ...object) error {
	b, err := json.Marshal(object{"apiVersion": "v1", "kind": "List", "items": objects})
	if err == nil {
		_, err = c.call(ctx, time.Minute, string(b), "apply", "-f", "-")
	}
	return err
}

func missing(err error) bool { return err != nil && strings.Contains(err.Error(), "NotFound") }

func (c *cluster) set(name string) string  { return c.d.cname(name) }
func (c *cluster) pod(name string) string  { return c.d.cname(name) + "-0" }
func (c *cluster) tool(name string) string { return c.d.cname(name) + "-tool" }
func (c *cluster) work(name string) string { return "/work/" + name }

// staging holds a clone until it is copied into the cluster.
func (c *cluster) staging(name string) string {
	return filepath.Join(c.d.cfg.Home, "staging", name)
}

// ---- What the cluster says

type kubeMeta struct {
	Name        string            `json:"name"`
	UID         string            `json:"uid"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	Deleted     string            `json:"deletionTimestamp"`
}

type kubeItem struct {
	Kind     string   `json:"kind"`
	Metadata kubeMeta `json:"metadata"`
	Spec     struct {
		Replicas *int `json:"replicas"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		Conditions []struct {
			Type, Status, Message string
		} `json:"conditions"`
		Containers []struct {
			RestartCount int `json:"restartCount"`
			State        struct {
				Running    *struct{} `json:"running"`
				Terminated *struct{} `json:"terminated"`
				Waiting    *struct {
					Reason, Message string
				} `json:"waiting"`
			} `json:"state"`
			Last struct {
				Terminated *struct{} `json:"terminated"`
			} `json:"lastState"`
		} `json:"containerStatuses"`
		Allocatable map[string]string `json:"allocatable"`
	} `json:"status"`
}

func parseItems(js string) ([]kubeItem, error) {
	var list struct{ Items []kubeItem }
	if err := json.Unmarshal([]byte(js), &list); err != nil {
		return nil, fmt.Errorf("kubectl gave an unexpected answer: %w", err)
	}
	return list.Items, nil
}

func (c *cluster) list(ctx context.Context) (map[string]container, error) {
	js, err := c.get(ctx, "statefulsets,pods", "-l", kubeLabel+"="+c.d.cfg.Owner, "-o", "json")
	c.contact(ctx, err)
	if err != nil {
		return nil, err
	}
	items, err := parseItems(js)
	if err != nil {
		return nil, err
	}
	out := boxes(items)
	live := map[string]string{}
	for name, b := range out {
		if b.State.Status == "running" {
			live[name] = b.ID
		}
	}
	c.mu.Lock()
	c.live = live
	c.mu.Unlock()
	return out, nil
}

// boxes puts what Kubernetes says in Docker's words.
func boxes(items []kubeItem) map[string]container {
	pods := map[string]kubeItem{}
	for _, i := range items {
		if i.Kind == "Pod" && i.Metadata.Labels[kubeTool] == "" {
			pods[i.Metadata.Labels[kubeAgent]] = i
		}
	}
	out := map[string]container{}
	for _, i := range items {
		if i.Kind != "StatefulSet" {
			continue
		}
		name := i.Metadata.Labels[kubeAgent]
		b := container{Name: i.Metadata.Name, Image: i.Metadata.Annotations[kubeImage]}
		b.Config.Labels = map[string]string{labelConfig: i.Metadata.Annotations[kubeConfig]}
		p, ok := pods[name]
		b.ID = p.Metadata.UID
		switch {
		case i.Spec.Replicas != nil && *i.Spec.Replicas == 0:
			b.State.Status = "exited"
		case !ok || p.Metadata.Deleted != "" || len(p.Status.Containers) == 0:
			b.State.Status = "starting"
			for _, x := range p.Status.Conditions {
				if x.Type == "PodScheduled" && x.Status == "False" {
					b.Note = "The cluster has no place for it: " + plain(x.Message)
				}
			}
		default:
			s := p.Status.Containers[0]
			b.RestartCount = s.RestartCount
			switch {
			case s.State.Running != nil:
				b.State.Status = "running"
			case s.State.Terminated != nil || s.Last.Terminated != nil:
				b.State.Status = "restarting"
			default:
				b.State.Status = "starting"
				if w := s.State.Waiting; w != nil && w.Reason != "ContainerCreating" && w.Reason != "PodInitializing" {
					b.Note = plain(w.Reason + ": " + w.Message)
				}
			}
		}
		out[name] = b
	}
	return out
}

// contact notes whether the cluster answered.
func (c *cluster) contact(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.seen = time.Now()
	}
	if was := c.online; !c.tried || was != (err == nil) {
		c.tried, c.online = true, err == nil
		if err != nil {
			log.Printf("cluster %s does not answer: %v", c.cfg.Name, err)
		} else {
			log.Printf("cluster %s answers", c.cfg.Name)
		}
	}
}

func (c *cluster) node() api.Node {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := api.Node{ID: "k8s-" + c.cfg.Name, Target: c.d.links.id() + "/" + c.cfg.Name, Name: c.cfg.Name, Address: c.cfg.Context, Linked: true, Kind: "k8s", Status: "connecting", LastSeen: c.seen}
	if c.cfg.Found {
		h.Address = "on " + c.d.links.d.node // the context says little
	}
	if c.online {
		h.Status, h.Metrics = "online", c.d.sampler.metrics()
	} else if c.tried {
		h.Status = "offline"
	}
	return h
}

// ---- What an agent is made of

// scriptFiles go over the ones in the image, as with Docker.
func (c *cluster) scriptMap() object {
	data := map[string]string{}
	for _, f := range scriptFiles {
		b, err := base.Files.ReadFile(f.name)
		if err != nil {
			panic(err)
		}
		data[f.name] = string(b)
	}
	return object{"apiVersion": "v1", "kind": "ConfigMap", "immutable": true, "data": data,
		"metadata": object{"name": c.scriptName(), "labels": object{"app.kubernetes.io/managed-by": "agentctl"}}}
}

func (c *cluster) scriptName() string { return c.d.cfg.Prefix + "scripts-" + scriptsKey }

func (c *cluster) labels(name string) object {
	return object{kubeLabel: c.d.cfg.Owner, kubeAgent: name, "app.kubernetes.io/managed-by": "agentctl"}
}

func (c *cluster) volumeClaim(name string) object {
	return object{"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": object{"name": c.d.volume(name), "labels": c.labels(name)},
		"spec": object{"accessModes": []string{"ReadWriteOnce"},
			"resources": object{"requests": object{"storage": strconv.Itoa(c.cfg.StorageGB) + "Gi"}}}}
}

func (c *cluster) resources(r record) object {
	return object{
		// Little is reserved, as with Docker, so that limits may add up to more
		// than the cluster has.
		"requests": object{"cpu": "100m", "memory": "256Mi"},
		"limits":   object{"cpu": strconv.FormatInt(int64(r.CPUs*1000), 10) + "m", "memory": strconv.FormatInt(r.MemoryMB, 10) + "Mi"},
	}
}

func (c *cluster) podSpec(r record, id string, cmd ...string) object {
	none := object{"allowPrivilegeEscalation": false, "capabilities": object{"drop": []string{"ALL"}}}
	image := c.ref(c.cfg.Pull, id)
	mounts := []object{
		{"name": "data", "mountPath": "/home/agent", "subPath": "home"},
		{"name": "data", "mountPath": "/work", "subPath": "work"},
		{"name": "activity", "mountPath": "/run/agentctl"},
	}
	for _, f := range scriptFiles {
		mounts = append(mounts, object{"name": "scripts", "mountPath": "/" + f.dir + f.name, "subPath": f.name, "readOnly": true})
	}
	env := []object{}
	for _, e := range [][2]string{{"HOME", "/home/agent"}, {"AGENT_NAME", r.Name}, {"AGENT_TYPE", r.Type}, {"AGENT_DIR", r.Dir}, {"AGENT_AUTH", r.Auth}} {
		env = append(env, object{"name": e[0], "value": e[1]})
	}
	spec := object{
		"automountServiceAccountToken":  false, // the agent has no business with the cluster
		"enableServiceLinks":            false,
		"terminationGracePeriodSeconds": 10,
		"securityContext": object{"runAsNonRoot": true, "runAsUser": os.Getuid(), "runAsGroup": os.Getgid(), "fsGroup": os.Getgid(),
			"fsGroupChangePolicy": "OnRootMismatch", "seccompProfile": object{"type": "RuntimeDefault"}},
		// Folders that Kubernetes has to make for a subPath belong to root.
		"initContainers": []object{{"name": "folders", "image": image, "securityContext": none,
			"command":      []string{"mkdir", "-p", "/data/home", "/data/work"},
			"volumeMounts": []object{{"name": "data", "mountPath": "/data"}}}},
		"containers": []object{{"name": "agent", "image": image, "args": cmd, "env": env,
			"securityContext": none, "resources": c.resources(r), "volumeMounts": mounts}},
		"volumes": []object{
			{"name": "data", "persistentVolumeClaim": object{"claimName": c.d.volume(r.Name)}},
			{"name": "activity", "emptyDir": object{"sizeLimit": "1Mi"}},
			{"name": "scripts", "configMap": object{"name": c.scriptName(), "defaultMode": 0o755}},
		},
	}
	if c.cfg.PullSecret != "" {
		spec["imagePullSecrets"] = []object{{"name": c.cfg.PullSecret}}
	}
	return spec
}

func (c *cluster) statefulSet(r record, id string) object {
	return object{"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": object{"name": c.set(r.Name), "labels": c.labels(r.Name),
			"annotations": object{kubeImage: id, kubeConfig: configHash(r, id)}},
		"spec": object{"replicas": 1, "serviceName": c.set(r.Name),
			"updateStrategy": object{"type": "OnDelete"}, // new limits must not restart it
			"selector":       object{"matchLabels": object{kubeLabel: c.d.cfg.Owner, kubeAgent: r.Name}},
			"template":       object{"metadata": object{"labels": c.labels(r.Name)}, "spec": c.podSpec(r, id, "agent-start")}}}
}

// ---- Images

func (c *cluster) ref(registry, id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	return registry + "/agentctl:" + id[:min(len(id), 20)]
}

func (c *cluster) usable(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.pushed[id] {
		return badf("its image is not in the registry yet")
	}
	return nil
}

// publish puts an image in the registry. Docker sends only the layers that are
// not there yet, so this is quick for an image that is.
func (c *cluster) publish(ctx context.Context, id string, out io.Writer) error {
	ref := c.ref(c.cfg.Push, id)
	if c.cfg.Push == "" {
		return c.noRegistry()
	}
	if _, err := docker(ctx, "tag", id, ref); err != nil {
		return err
	}
	defer docker(context.Background(), "rmi", ref) // only the name
	fmt.Fprintf(out, "Sending the image to %s\n", c.cfg.Push)
	p := exec.CommandContext(ctx, "docker", "push", ref)
	p.Stdout, p.Stderr = out, out
	if err := p.Run(); err != nil {
		return badf("the image could not be sent to the registry %s", c.cfg.Push)
	}
	c.mu.Lock()
	c.pushed[id] = true
	c.mu.Unlock()
	return nil
}

func (c *cluster) ensure(ctx context.Context, id string) error {
	if c.usable(id) == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, pullWait)
	defer cancel()
	var b bytes.Buffer
	if err := c.publish(ctx, id, &b); err != nil {
		return fmt.Errorf("%w: %s", err, lastLine(b.String()))
	}
	return nil
}

func lastLine(s string) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	return plain(l[len(l)-1])
}

// ---- Running agents

func (c *cluster) start(ctx context.Context, r record, id string) error {
	if err := c.usable(id); err != nil {
		return err
	}
	cs, err := c.list(ctx)
	if err != nil {
		return err
	}
	b, ok := cs[r.Name]
	if ok && b.up() {
		return nil
	}
	if !ok {
		if err := c.free(ctx, r.Name); err != nil {
			return err
		}
	}
	if isDir(c.staging(r.Name)) {
		if err := c.withTool(ctx, r, id); err != nil { // copies the clone
			return err
		}
	}
	if err := c.dropTool(ctx, r.Name); err != nil {
		return err
	}
	if err := os.MkdirAll(c.d.activityDir(r.Name), 0o700); err != nil {
		return err
	}
	return c.apply(ctx, c.scriptMap(), c.volumeClaim(r.Name), c.statefulSet(r, id))
}

// free makes sure that the names an agent needs are not used by something else,
// such as another computer's agentctl.
func (c *cluster) free(ctx context.Context, name string) error {
	js, err := c.get(ctx, "statefulsets/"+c.set(name), "persistentvolumeclaims/"+c.d.volume(name), "--ignore-not-found", "-o", "json")
	if err != nil || strings.TrimSpace(js) == "" {
		return err
	}
	items, err := parseItems(js)
	if err == nil && len(items) == 0 { // a single object comes without a list
		var i kubeItem
		err = json.Unmarshal([]byte(js), &i)
		items = []kubeItem{i}
	}
	for _, i := range items {
		if i.Metadata.Labels[kubeLabel] != c.d.cfg.Owner {
			return badf("%s %s already exists in the cluster and is not this agentctl's; use another name or namespace", i.Kind, i.Metadata.Name)
		}
	}
	return err
}

func (c *cluster) stop(ctx context.Context, name string) error {
	// The pod's output goes with the pod, so keep its end for "agentctl logs".
	if out, err := c.output(ctx, name); err == nil && out != "" {
		os.MkdirAll(c.d.activityDir(name), 0o700)
		if err := writeFile(c.saved(name), []byte(out)); err != nil {
			log.Printf("%s: keeping its output: %v", c.d.label(name), err)
		}
	}
	if _, err := c.do(ctx, "scale", "statefulset", c.set(name), "--replicas=0"); missing(err) || err != nil && strings.Contains(err.Error(), "no objects passed to scale") {
		return nil
	} else if err != nil {
		return err
	}
	return c.gone(ctx, c.pod(name))
}

// gone waits until a pod is no more. kubectl wait fails if it never was.
func (c *cluster) gone(ctx context.Context, pod string) error {
	_, err := c.call(ctx, 100*time.Second, "", "wait", "--for=delete", "pod/"+pod, "--timeout=90s")
	if err != nil && !missing(err) {
		return fmt.Errorf("%s did not stop: %w", pod, err)
	}
	return nil
}

func (c *cluster) remove(ctx context.Context, name string) error {
	if err := c.dropTool(ctx, name); err != nil {
		return err
	}
	_, err := c.do(ctx, "delete", "statefulset", c.set(name), "--ignore-not-found")
	return err
}

func (c *cluster) limits(ctx context.Context, r record) error {
	patch := func(spec object, args ...string) error {
		b, err := json.Marshal(object{"spec": spec})
		if err == nil {
			_, err = c.do(ctx, append([]string{"patch"}, append(args, "--patch", string(b))...)...)
		}
		return err
	}
	pod := object{"containers": []object{{"name": "agent", "resources": c.resources(r)}}}
	if err := patch(object{"template": object{"spec": pod}}, "statefulset", c.set(r.Name)); err != nil {
		return err
	}
	// Kubernetes 1.33 and later can also change a running pod.
	if err := patch(pod, "pod", c.pod(r.Name), "--subresource=resize"); err != nil && !missing(err) {
		log.Printf("%s: %v", c.d.label(r.Name), err)
		return errLater
	}
	return nil
}

func execArgs(pod string, in bool, args []string) []string {
	argv := []string{"exec"}
	if in {
		argv = append(argv, "-i")
	}
	return append(append(argv, pod, "-c", "agent", "--"), args...)
}

func (c *cluster) exec(ctx context.Context, name, stdin string, args ...string) (string, error) {
	return c.call(ctx, time.Minute, stdin, execArgs(c.pod(name), stdin != "", args)...)
}

func (c *cluster) saved(name string) string { return filepath.Join(c.d.activityDir(name), "output") }

func (c *cluster) output(ctx context.Context, name string) (string, error) {
	// After a crash, what matters is the output of the run before.
	before, _ := c.call(ctx, 20*time.Second, "", "logs", c.pod(name), "-c", "agent", "--tail=200", "--previous")
	if strings.HasPrefix(before, "unable to retrieve container logs") {
		before = "" // already cleaned up; kubectl prints this as if it were output
	}
	now, err := c.call(ctx, 20*time.Second, "", "logs", c.pod(name), "-c", "agent", "--tail=200")
	return before + now, err
}

func (c *cluster) logs(ctx context.Context, name string) (string, error) {
	if out, err := c.output(ctx, name); err == nil {
		return out, nil
	}
	b, err := os.ReadFile(c.saved(name))
	if err != nil {
		return "", badf("%s has not run yet", name)
	}
	return string(b), nil
}

func (c *cluster) attach(name string) []string {
	argv := execArgs(c.pod(name), true, []string{"tmux", "attach-session", "-t", "main"})
	argv[1] = "-it"
	return append([]string{c.kubectl}, c.args(argv)...)
}

const readActivity = `echo "$(head -c 32 /run/agentctl/activity 2>/dev/null | tr -d "\\0")"`

// watchAgent prints that once a second, then a "|" and whether the agent has calls
// for the daemon.
const watchAgent = `while echo "$(head -c 32 /run/agentctl/activity 2>/dev/null | tr -d "\\0")|$(ls /run/agentctl/out 2>/dev/null | head -c 1)"; do sleep 1; done`

func (c *cluster) activity(ctx context.Context, r record) string {
	if r.Type != "claude" {
		return ""
	}
	s, err := c.exec(ctx, r.Name, "", "sh", "-c", readActivity)
	if w := strings.TrimSpace(s); err == nil && activities[w] != "" {
		return w
	}
	return ""
}

// ---- Tool pods

// withTool makes sure that an agent that is off has a tool pod that is ready, and
// its clone in place.
func (c *cluster) withTool(ctx context.Context, r record, id string) error {
	if err := c.ensure(ctx, id); err != nil {
		return err
	}
	image := c.ref(c.cfg.Pull, id)
	now, err := c.get(ctx, "pod", c.tool(r.Name), "--ignore-not-found", "-o", "jsonpath={.status.phase} {.spec.containers[0].image} {.metadata.deletionTimestamp}")
	if err != nil {
		return err
	}
	if now = strings.TrimSpace(now); now != "Running "+image {
		if err := c.free(ctx, r.Name); err != nil {
			return err
		}
		if err := c.dropTool(ctx, r.Name); err != nil {
			return err
		}
		labels := c.labels(r.Name)
		labels[kubeTool] = "yes"
		spec := c.podSpec(r, id, "sleep", strconv.Itoa(int(toolLife.Seconds())))
		spec["restartPolicy"] = "Never"
		spec["activeDeadlineSeconds"] = int(toolLife.Seconds())
		pod := object{"apiVersion": "v1", "kind": "Pod", "metadata": object{"name": c.tool(r.Name), "labels": labels}, "spec": spec}
		if err := c.apply(ctx, c.scriptMap(), c.volumeClaim(r.Name), pod); err != nil {
			return err
		}
		if _, err := c.call(ctx, pullWait+10*time.Second, "", "wait", "--for=condition=Ready", "pod/"+c.tool(r.Name), "--timeout="+pullWait.String()); err != nil {
			return fmt.Errorf("the cluster did not start a pod for it: %w", err)
		}
	}
	return c.place(ctx, r)
}

func (c *cluster) dropTool(ctx context.Context, name string) error {
	_, err := c.do(ctx, "delete", "pod", c.tool(name), "--ignore-not-found", "--grace-period=1")
	return err
}

func (c *cluster) inTool(ctx context.Context, name, stdin string, args ...string) (string, error) {
	return c.call(ctx, time.Minute, stdin, execArgs(c.tool(name), stdin != "", args)...)
}

// place copies a new clone into the agent's volume.
func (c *cluster) place(ctx context.Context, r record) error {
	from := c.staging(r.Name)
	if !isDir(from) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, pullWait)
	defer cancel()
	tar := exec.CommandContext(ctx, "tar", "-C", from, "-cf", "-", ".")
	const script = `set -e; new=/work/.new; rm -rf "$new"; mkdir "$new"; tar -C "$new" -xf - --no-same-owner
[ ! -e "$AGENT_DIR" ] || rmdir "$AGENT_DIR"; mv "$new" "$AGENT_DIR"`
	kube := exec.CommandContext(ctx, c.kubectl, c.args(execArgs(c.tool(r.Name), true, []string{"sh", "-c", script}))...)
	var said bytes.Buffer
	kube.Stderr = &said
	pipe, err := tar.StdoutPipe()
	if err != nil {
		return err
	}
	kube.Stdin = pipe
	if err := tar.Start(); err != nil {
		return err
	}
	err = kube.Run()
	pipe.Close()
	if terr := tar.Wait(); err == nil && terr != nil {
		err = terr
	}
	if err != nil {
		return fmt.Errorf("copying the clone into the cluster: %v %s", err, lastLine(said.String()))
	}
	return deleteTree(from)
}

func setupArgs(auth string, cmd []string) []string {
	return append([]string{"env", "AGENT_AUTH=" + auth, "sh", "-c", `cd "$AGENT_DIR" && exec "$@"`, "sh"}, cmd...)
}

func (c *cluster) setupCommand(ctx context.Context, r record, auth, id string) ([]string, error) {
	if err := c.withTool(ctx, r, id); err != nil {
		return nil, err
	}
	argv := execArgs(c.tool(r.Name), true, setupArgs(auth, []string{"agent-setup"}))
	return append([]string{c.kubectl}, c.args(argv)...), nil
}

func (c *cluster) setup(ctx context.Context, r record, auth, id, stdin string, cmd ...string) (string, error) {
	if err := c.withTool(ctx, r, id); err != nil {
		return "", err
	}
	return c.call(ctx, toolLife, stdin, execArgs(c.tool(r.Name), true, setupArgs(auth, cmd))...)
}

func (c *cluster) setupExec(ctx context.Context, name, stdin string, args ...string) (string, error) {
	return c.inTool(ctx, name, stdin, args...)
}

func (c *cluster) setupStop(name string) { c.dropTool(context.Background(), name) }

// isUp reports whether the agent's own pod runs, and is thus the place to look.
func (c *cluster) isUp(ctx context.Context, name string) (bool, error) {
	cs, err := c.list(ctx)
	return cs[name].State.Status == "running", err
}

func (c *cluster) inHome(ctx context.Context, r record, id string, _ bool, stdin string, args ...string) (string, error) {
	if up, err := c.isUp(ctx, r.Name); err != nil {
		return "", err
	} else if up {
		return c.exec(ctx, r.Name, stdin, args...)
	}
	if err := c.withTool(ctx, r, id); err != nil {
		return "", err
	}
	return c.inTool(ctx, r.Name, stdin, args...)
}

func (c *cluster) inWork(ctx context.Context, r record, id, script string) (string, error) {
	if pvc, err := c.get(ctx, "persistentvolumeclaim", c.d.volume(r.Name), "--ignore-not-found", "-o", "name"); err != nil {
		return "", err
	} else if pvc == "" || isDir(c.staging(r.Name)) {
		return "0\n", nil // the agent has never had its clone
	}
	return c.inHome(ctx, r, id, false, "", "sh", "-ec", `cd "$AGENT_DIR"; `+script)
}

func (c *cluster) deleteHome(ctx context.Context, name string) error {
	if err := deleteTree(c.staging(name)); err != nil {
		return err
	}
	if err := c.dropTool(ctx, name); err != nil {
		return err
	}
	_, err := c.do(ctx, "delete", "persistentvolumeclaim", c.d.volume(name), "--ignore-not-found")
	return err
}

// ---- Code

// origin is the address a repository on this host came from, without a password
// that may be in it, and how many commits are not there yet.
func (d *Daemon) Origin(ctx context.Context, repo string) (api.Origin, error) {
	addr, err := run(ctx, "git", "-C", repo, "remote", "get-url", "origin")
	addr = strings.TrimSpace(addr)
	if err != nil || addr == "" || strings.HasPrefix(addr, "-") {
		return api.Origin{}, badf("%s has no origin, so the cluster has nowhere to get it from", repo)
	}
	out := api.Origin{Address: noPassword(addr)}
	if s, err := run(ctx, "git", "-C", repo, "rev-list", "--count", "--branches", "--not", "--remotes=origin"); err == nil {
		out.Unpushed, _ = strconv.Atoi(strings.TrimSpace(s))
	}
	return out, nil
}

func noPassword(addr string) string {
	u, err := url.Parse(addr)
	if err != nil || u.User == nil || u.Scheme != "https" && u.Scheme != "http" {
		return addr
	}
	u.User = nil
	return u.String()
}

// fetch clones a repository from its address, with this host's git access, to be
// copied into the cluster later.
func (c *cluster) fetch(ctx context.Context, repo, name string) error {
	addr := repo
	if isDir(repo) {
		s, err := run(ctx, "git", "-C", repo, "remote", "get-url", "origin")
		if err != nil {
			return badf("%s has no origin, so the cluster has nowhere to get it from", repo)
		}
		addr = strings.TrimSpace(s)
	}
	to := c.staging(name)
	if err := deleteTree(to); err != nil { // left by an attempt that failed
		return err
	}
	if err := clone(ctx, addr, to); err != nil {
		return err
	}
	_, err := run(ctx, "git", "-C", to, "remote", "set-url", "origin", noPassword(addr))
	return err
}

// GitCommand is what git runs to fetch from an agent in a cluster.
func (d *Daemon) GitCommand(ctx context.Context, name string) (api.Command, error) {
	defer d.lock(name)()
	r, err := d.agent(name)
	if err != nil {
		return api.Command{}, err
	}
	c := d.cluster
	if c == nil {
		return api.Command{}, badf("%s has its files on its host; there, use: git fetch %s", name, r.Dir)
	}
	pod := c.pod(name)
	if up, err := c.isUp(ctx, name); err != nil {
		return api.Command{}, err
	} else if !up {
		id, err := d.anyImage(ctx, r)
		if err == nil {
			err = c.withTool(ctx, r, id)
		}
		if err != nil {
			return api.Command{}, err
		}
		pod = c.tool(name)
	}
	argv := c.args(execArgs(pod, true, []string{"git-upload-pack", r.Dir}))
	return api.Command{Argv: append([]string{c.kubectl}, argv...)}, nil
}

// ---- Watching

// follow keeps a copy of what an agent is doing where the daemon looks for it. It
// ends when the pod does, or when nothing is heard any more.
func (c *cluster) follow(ctx context.Context, name string) {
	file := filepath.Join(c.d.activityDir(name), "activity")
	calls := filepath.Join(c.d.activityDir(name), "out") // as with Docker, but only to say that there are some
	defer os.Remove(file)
	defer os.RemoveAll(calls)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	silence := time.AfterFunc(30*time.Second, cancel)
	defer silence.Stop()
	p := exec.CommandContext(ctx, c.kubectl, c.args(execArgs(c.pod(name), false, []string{"sh", "-c", watchAgent}))...)
	out, err := p.StdoutPipe()
	if err != nil || p.Start() != nil {
		return
	}
	defer p.Wait()
	was := ""
	lines := bufio.NewScanner(io.LimitReader(out, 1<<30))
	for lines.Scan() {
		silence.Reset(30 * time.Second)
		w, call, _ := strings.Cut(lines.Text(), "|")
		if w = strings.TrimSpace(w); activities[w] == "" {
			w = ""
		}
		if call == "" {
			os.RemoveAll(calls)
		} else {
			os.MkdirAll(filepath.Join(calls, "some"), 0o700)
		}
		if w == was {
			continue
		}
		was = w
		if w == "" {
			os.Remove(file)
		} else if err := writeFile(file, []byte(w)); err != nil {
			log.Printf("%s: %v", c.d.label(name), err)
		}
	}
	cancel()
}

func (c *cluster) run(ctx context.Context) {
	var all sync.WaitGroup
	defer all.Wait()
	all.Go(func() { // agents' activity
		following := map[string]bool{}
		var mu sync.Mutex
		for ctx.Err() == nil {
			c.mu.Lock()
			live := c.live
			c.mu.Unlock()
			for name := range live {
				r, err := c.d.agent(name)
				mu.Lock()
				if err == nil && r.Type == "claude" && !following[name] {
					following[name] = true
					all.Go(func() {
						c.follow(ctx, name)
						mu.Lock()
						delete(following, name)
						mu.Unlock()
					})
				}
				mu.Unlock()
			}
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
		}
	})
	for ctx.Err() == nil {
		c.measure(ctx)
		select {
		case <-ctx.Done():
		case <-time.After(15 * time.Second): // metrics-server has new figures about this often
		}
	}
}

// quantity reads a Kubernetes number such as 250m, 1048576Ki or 3G.
func quantity(s string) float64 {
	units := map[string]float64{"n": 1e-9, "u": 1e-6, "m": 1e-3, "k": 1e3, "M": 1e6, "G": 1e9, "T": 1e12,
		"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40}
	i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	unit := 1.0
	if i >= 0 {
		unit = units[s[i:]]
		s = s[:i]
	}
	f, _ := strconv.ParseFloat(s, 64)
	return f * unit
}

type kubeUsage struct {
	Metadata   kubeMeta
	Usage      map[string]string
	Containers []struct{ Usage map[string]string }
}

func (c *cluster) usage(ctx context.Context, path string) ([]kubeUsage, error) {
	js, err := c.get(ctx, "--raw", "/apis/metrics.k8s.io/v1beta1/"+path)
	var list struct{ Items []kubeUsage }
	if err == nil {
		err = json.Unmarshal([]byte(js), &list)
	}
	return list.Items, err
}

// measure reads the nodes' size and state, and what metrics-server knows of their
// use. Some clusters do not let everyone see nodes, or have no metrics-server.
func (c *cluster) measure(ctx context.Context) {
	js, err := c.get(ctx, "nodes", "-o", "json")
	var m *api.Metrics
	if err == nil {
		nodes, _ := parseItems(js)
		var largest, cpu int64
		all := 0.0
		m = &api.Metrics{}
		for _, n := range nodes {
			mb := int64(quantity(n.Status.Allocatable["memory"]) / (1 << 20))
			cpus := quantity(n.Status.Allocatable["cpu"])
			largest, cpu = max(largest, mb), max(cpu, int64(cpus))
			m.MemoryMB += mb
			all += cpus
			for _, x := range n.Status.Conditions {
				what := x.Type
				if x.Type == "Ready" && x.Status != "True" {
					what = api.NodeNotReady
				} else if x.Type == "Ready" || x.Status != "True" {
					continue
				}
				if !slices.Contains(m.Conditions, what) {
					m.Conditions = append(m.Conditions, what)
				}
			}
		}
		if use, err := c.usage(ctx, "nodes"); err == nil && all > 0 && len(use) > 0 {
			cpu := 0.0
			for _, u := range use {
				cpu += quantity(u.Usage["cpu"])
				m.MemoryUsedMB += int64(quantity(u.Usage["memory"]) / (1 << 20))
			}
			m.CPUPercent = min(100, 100*cpu/all)
		} else {
			m = nil
		}
		c.mu.Lock()
		c.nodeMB, c.nodeCPU, c.allCPU = largest, int(cpu), int(all)
		c.mu.Unlock()
	}
	agents := map[string]usage{}
	if use, err := c.usage(ctx, "namespaces/"+c.cfg.Namespace+"/pods"); err == nil {
		for _, u := range use {
			if u.Metadata.Labels[kubeLabel] != c.d.cfg.Owner || u.Metadata.Labels[kubeTool] != "" {
				continue
			}
			var x usage
			for _, k := range u.Containers {
				x.cpus += quantity(k.Usage["cpu"])
				x.memoryMB += int64(quantity(k.Usage["memory"]) / (1 << 20))
			}
			agents[u.Metadata.Labels[kubeAgent]] = x
		}
	}
	s := c.d.sampler
	s.mu.Lock()
	s.host, s.agents = m, agents
	s.mu.Unlock()
}

// Doctor's questions about a cluster.
func (c *cluster) doctor(ctx context.Context, good func(string, ...any), bad func(fix, f string, a ...any)) {
	if _, err := c.list(ctx); err != nil {
		bad("", "The cluster does not answer: %v", err)
		return
	}
	good("The cluster answers")
	js, err := c.get(ctx, "nodes", "-o", "json")
	if nodes, _ := parseItems(js); err == nil {
		c.measure(ctx)
		h := c.node()
		if h.Metrics == nil {
			bad("", "The cluster has no metrics-server, so CPU and memory use are not shown")
		} else if len(h.Metrics.Conditions) > 0 {
			bad("", "The cluster has a problem: %s", strings.Join(h.Metrics.Conditions, ", "))
		} else {
			good("Kubernetes nodes ready: %d", len(nodes))
		}
		var loose []string
		for _, n := range nodes {
			// Not every cluster lets everyone read this.
			js, err := c.get(ctx, "--raw", "/api/v1/nodes/"+n.Metadata.Name+"/proxy/configz")
			var z struct {
				Kubelet struct {
					Quota *bool `json:"cpuCFSQuota"`
				} `json:"kubeletconfig"`
			}
			if err == nil && json.Unmarshal([]byte(js), &z) == nil && z.Kubelet.Quota != nil && !*z.Kubelet.Quota {
				loose = append(loose, n.Metadata.Name)
			}
		}
		if len(loose) > 0 {
			bad("", "CPU limits have no effect on: %s. Its kubelet runs with cpuCFSQuota off", strings.Join(loose, ", "))
		}
	}
	for name, b := range must(c.list(ctx)) {
		if b.Note != "" {
			bad("", "%s does not start. %s", c.d.label(name), b.Note)
		}
	}
}

func must[T any](v T, _ error) T { return v }
