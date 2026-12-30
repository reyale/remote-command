// Package daemon is the only thing that changes agents on this host.
package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

const DefaultImage = "agentctl/base:latest"

// An agent that restarts this often within the window is stopped as failed.
const (
	maxRestarts   = 5
	restartWindow = 10 * time.Minute
)

type Config struct {
	Home      string // state folder
	CloneDir  string // where agents' clones go
	Prefix    string // container name prefix
	Owner     string // label that marks this daemon's containers
	WebAddr   string // where the website listens once it is on
	Images    string // what the names of recipes' images start with
	Repos     string // where the website looks for repositories to clone
	Discovery string // multicast address for finding other hosts, or "off"
}

func DefaultConfig(home string) (Config, error) {
	user, err := os.UserHomeDir()
	if err != nil {
		return Config{}, err
	}
	c := Config{Home: home, CloneDir: filepath.Join(user, "agents"), Prefix: "agent-", Repos: user, Images: "agentctl/", WebAddr: DefaultWebAddr, Discovery: DefaultDiscovery}
	if v := os.Getenv("AGENTCTL_CLONES"); v != "" {
		c.CloneDir = v
	}
	if v := os.Getenv("AGENTCTL_IMAGES"); v != "" {
		c.Images = v
	}
	if v := os.Getenv("AGENTCTL_REPOS"); v != "" {
		c.Repos = v
	}
	if v := os.Getenv("AGENTCTL_PREFIX"); v != "" {
		c.Prefix = v
	}
	if v := os.Getenv("AGENTCTL_WEB_ADDR"); v != "" {
		c.WebAddr = v
	}
	if v := os.Getenv("AGENTCTL_DISCOVERY"); v != "" {
		c.Discovery = v
	}
	sum := sha256.Sum256([]byte(home))
	c.Owner = hex.EncodeToString(sum[:6])
	return c, nil
}

type Daemon struct {
	cfg      Config
	store    *store
	host     string
	hostMB   int64
	hostCPUs int
	web      *website
	found    *discovery
	links    *links
	notify   *notifier
	sampler  *sampler
	recipes  *recipes
	builds   *builder

	mu    sync.Mutex
	locks map[string]*sync.Mutex

	signIns map[string]*signInJob // guarded by mu
}

// userError is a mistake by the caller, not a fault in the daemon.
type userError struct{ msg string }

func (e userError) Error() string { return e.msg }

func badf(format string, a ...any) error { return userError{fmt.Sprintf(format, a...)} }

func New(cfg Config) (*Daemon, error) {
	st, err := openStore(filepath.Join(cfg.Home, "agents.json"))
	if err != nil {
		return nil, fmt.Errorf("reading the agent list: %w", err)
	}
	var si syscall.Sysinfo_t
	if err := syscall.Sysinfo(&si); err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	d := &Daemon{
		cfg: cfg, store: st, host: host,
		hostMB:   int64(uint64(si.Totalram) * uint64(si.Unit) / (1 << 20)),
		hostCPUs: runtime.NumCPU(),
		locks:    map[string]*sync.Mutex{},
		signIns:  map[string]*signInJob{},
		sampler:  newSampler(cfg.Home),
	}
	d.builds = &builder{d: d, last: map[string]*build{}}
	if d.recipes, err = openRecipes(cfg.Home, host); err != nil {
		return nil, fmt.Errorf("reading the image recipes: %w", err)
	}
	d.recipes.gone = d.dropImage
	if d.notify, err = openNotifier(d); err != nil {
		return nil, fmt.Errorf("reading the notification settings: %w", err)
	}
	if d.web, err = openWebsite(d); err != nil {
		return nil, fmt.Errorf("reading the website settings: %w", err)
	}
	if d.found, err = openDiscovery(d); err != nil {
		return nil, fmt.Errorf("setting up discovery: %w", err)
	}
	if d.links, err = openLinks(d); err != nil {
		return nil, fmt.Errorf("reading the linked hosts: %w", err)
	}
	return d, nil
}

// lock makes operations on one agent run one at a time.
func (d *Daemon) lock(name string) func() {
	d.mu.Lock()
	l := d.locks[name]
	if l == nil {
		l = &sync.Mutex{}
		d.locks[name] = l
	}
	d.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (d *Daemon) agent(name string) (record, error) {
	r, ok := d.store.get(name)
	if !ok || r.Removed {
		return record{}, badf("no agent called %q", name)
	}
	return r, nil
}

func state(r record, c container, exists bool) string {
	up := exists && c.up()
	switch {
	case r.Auth == "":
		return "needs setup"
	case r.Failed && !up:
		return "failed"
	case up && c.State.Status == "restarting":
		return "restarting"
	case up && r.On:
		return "running"
	case up:
		return "started outside agentctl"
	case r.On:
		return "stopped outside agentctl"
	}
	return "off"
}

func (d *Daemon) view(r record, cs map[string]container) api.Agent {
	c, ok := cs[r.Name]
	a := api.Agent{
		Host: d.host, Name: r.Name, Type: r.Type, Auth: r.Auth, Dir: r.Dir, Image: d.imageName(r.Image),
		MemoryMB: r.MemoryMB, CPUs: r.CPUs, On: r.On, State: state(r, c, ok),
		RemoteControl: r.Auth == api.AuthAccount,
	}
	building, failed := d.builds.progress(r.Image)
	a.Building = building && r.On
	if a.State == "stopped outside agentctl" && building {
		a.State = "building image"
	} else if a.State == "stopped outside agentctl" && failed {
		a.State = "image build failed"
	}
	if a.State == "running" {
		a.Activity = activities[d.activity(r)]
		u := d.sampler.agent(r.Name)
		a.UsedCPUs, a.UsedMemoryMB = u.cpus, u.memoryMB
	}
	return a
}

func (d *Daemon) List(ctx context.Context) ([]api.Agent, error) {
	cs, err := d.containers(ctx)
	if err != nil {
		return nil, err
	}
	out := []api.Agent{}
	for _, r := range d.store.all() {
		out = append(out, d.view(r, cs))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (d *Daemon) Get(ctx context.Context, name string) (api.Agent, error) {
	r, err := d.agent(name)
	if err != nil {
		return api.Agent{}, err
	}
	cs, err := d.containers(ctx)
	if err != nil {
		return api.Agent{}, err
	}
	return d.view(r, cs), nil
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)

func (d *Daemon) checkLimits(memMB int64, cpus float64) error {
	if memMB < 256 || memMB > d.hostMB {
		return badf("memory must be between 256m and this host's %dm", d.hostMB)
	}
	if cpus < 0.1 || cpus > float64(d.hostCPUs) {
		return badf("cpus must be between 0.1 and this host's %d", d.hostCPUs)
	}
	return nil
}

func (d *Daemon) Add(ctx context.Context, q api.AddRequest) error {
	if !nameRE.MatchString(q.Name) {
		return badf("names use a-z, 0-9 and dashes, up to 31 characters")
	}
	if q.Type != "claude" && q.Type != "codex" && q.Type != "agy" {
		return badf("type must be claude, codex or agy")
	}
	defer d.lock(q.Name)()
	old, known := d.store.get(q.Name)
	if known && !old.Removed {
		return badf("there is already an agent called %q", q.Name)
	}
	r := record{Name: q.Name, Type: q.Type, Image: d.resolveImage(q.Image), MemoryMB: q.MemoryMB, CPUs: q.CPUs}
	if known {
		if old.Type != q.Type {
			return badf("%q was a %s agent and its data is still kept; use another name", q.Name, old.Type)
		}
		r.Auth = old.Auth
	}
	if r.MemoryMB == 0 {
		r.MemoryMB = d.hostMB / 2
	}
	if r.CPUs == 0 {
		r.CPUs = max(1, float64(d.hostCPUs)/2)
	}
	if err := d.checkLimits(r.MemoryMB, r.CPUs); err != nil {
		return err
	}
	switch {
	case q.Repo != "" && q.Dir != "":
		return badf("give either a repo to clone or a folder to share, not both")
	case q.Dir != "":
		if err := d.checkShared(q.Dir); err != nil {
			return err
		}
		r.Dir, r.Shared = filepath.Clean(q.Dir), true
	case known && isDir(old.Dir):
		r.Dir, r.Shared, r.Source = old.Dir, old.Shared, old.Source // added back: keep working where it left off
	case q.Repo != "":
		r.Dir, r.Source = filepath.Join(d.cfg.CloneDir, q.Name), q.Repo
		if err := clone(ctx, q.Repo, r.Dir); err != nil {
			return err
		}
	default:
		return badf("give a repo to clone (--repo) or a folder to share (--dir)")
	}
	if known && old.Dir != r.Dir {
		r.Auth = "" // trust was given for the old folder
	}
	return d.store.put(r)
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// checkShared refuses folders that would hand the agent far more than a project.
func (d *Daemon) checkShared(dir string) error {
	if !filepath.IsAbs(dir) {
		return badf("the folder must be an absolute path")
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil || !isDir(real) {
		return badf("%s is not a folder", dir)
	}
	if strings.ContainsAny(dir, ",:\"\n") {
		return badf("the folder name cannot contain commas, colons, quotes or line breaks")
	}
	user, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	for _, p := range []string{user, d.cfg.Home, filepath.Join(user, ".ssh")} {
		if within(p, real) || (p != user && within(real, p)) {
			return badf("%s would give the agent access to your home, keys or agentctl's own data", dir)
		}
	}
	return nil
}

// within reports whether path is parent or lies inside it.
func within(path, parent string) bool {
	rel, err := filepath.Rel(parent, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func clone(ctx context.Context, repo, dir string) error {
	if strings.HasPrefix(repo, "-") {
		return badf("%q is not a repository", repo)
	}
	if _, err := os.Lstat(dir); err == nil {
		return badf("%s already exists; move it away or choose another name", dir)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	// Without --no-hardlinks a local clone shares object files with the source,
	// and the agent could then damage the owner's repository through them.
	if _, err := run(ctx, "git", "clone", "--no-hardlinks", "--", repo, dir); err != nil {
		return badf("%v", err)
	}
	// Point the clone at the source's own upstream: the source's path on this
	// host does not exist inside the container.
	if isDir(repo) {
		if up, err := run(ctx, "git", "-C", repo, "remote", "get-url", "origin"); err == nil {
			_, err = run(ctx, "git", "-C", dir, "remote", "set-url", "origin", strings.TrimSpace(up))
			return err
		}
	}
	return nil
}

// configHash changes when a container must be recreated. Limits are left out
// because Docker can change those on a live container.
func configHash(r record, imageID string) string {
	return digest([]byte(strings.Join([]string{"v3", r.Name, r.Type, r.Auth, r.Dir, imageID, scriptsKey}, "\x00")))
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func (d *Daemon) cname(name string) string  { return d.cfg.Prefix + name }
func (d *Daemon) volume(name string) string { return d.cfg.Prefix + name + "-home" }

func cpuArg(c float64) string { return strconv.FormatFloat(c, 'f', -1, 64) }
func memArg(mb int64) string  { return strconv.FormatInt(mb, 10) + "m" }

// boxArgs are the settings that contain an agent. Setup and normal runs share
// them, so signing in happens under the same restrictions as working.
func (d *Daemon) boxArgs(r record) []string {
	return []string{
		"--hostname", d.cname(r.Name),
		"--memory", memArg(r.MemoryMB), "--memory-swap", memArg(r.MemoryMB),
		"--cpus", cpuArg(r.CPUs), "--pids-limit", "4096", "--oom-score-adj", "500",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--mount", "type=volume,source=" + d.volume(r.Name) + ",target=/home/agent",
		"--mount", "type=bind,source=" + r.Dir + ",target=" + r.Dir,
		"--workdir", r.Dir,
		"--env", "AGENT_NAME=" + r.Name, "--env", "AGENT_TYPE=" + r.Type, "--env", "AGENT_DIR=" + r.Dir,
	}
}

func (d *Daemon) imageID(ctx context.Context, image string) (string, error) {
	id, err := docker(ctx, "image", "inspect", "-f", "{{.Id}}", image)
	if err != nil {
		if image == DefaultImage {
			return "", badf("the standard image is not built yet; run: agentctl image update")
		}
		if n := d.recipeOf(image); n != "" {
			return "", badf("the image %s is not built yet; run: agentctl image build %s", n, n)
		}
		return "", badf("image %s was not found", image)
	}
	return strings.TrimSpace(id), nil
}

// start brings an agent up, first recreating its container if the image or
// settings changed. The caller holds the agent's lock.
func (d *Daemon) start(ctx context.Context, r record) error {
	id, err := d.imageID(ctx, r.Image)
	if err != nil {
		return err
	}
	cs, err := d.containers(ctx)
	if err != nil {
		return err
	}
	c, ok := cs[r.Name]
	if ok && c.up() {
		return nil
	}
	if !isDir(r.Dir) {
		return badf("the agent's folder %s is missing", r.Dir)
	}
	hash := configHash(r, id)
	if ok && c.Config.Labels[labelConfig] != hash {
		if _, err := docker(ctx, "rm", d.cname(r.Name)); err != nil {
			return err
		}
		ok = false
	}
	if ok {
		if err := d.applyLimits(ctx, r); err != nil {
			return err
		}
	} else {
		args := append([]string{"create", "--name", d.cname(r.Name), "--restart", "unless-stopped",
			"--log-opt", "max-size=10m", "--log-opt", "max-file=3",
			"--label", labelOwner + "=" + d.cfg.Owner, "--label", labelAgent + "=" + r.Name,
			"--label", labelConfig + "=" + hash}, d.boxArgs(r)...)
		// Kept outside the clone and the home volume, where the daemon can read it.
		if err := os.MkdirAll(d.activityDir(r.Name), 0o700); err != nil {
			return err
		}
		args = append(args, "--mount", "type=bind,source="+d.activityDir(r.Name)+",target=/run/agentctl")
		args = append(args, "--env", "AGENT_AUTH="+r.Auth, id)
		if _, err := docker(ctx, args...); err != nil {
			return err
		}
		if _, err := dockerIn(ctx, string(scripts), "cp", "-", d.cname(r.Name)+":/"); err != nil {
			docker(ctx, "rm", d.cname(r.Name)) // or the next start would use it as it is
			return err
		}
	}
	_, err = docker(ctx, "start", d.cname(r.Name))
	return err
}

func (d *Daemon) applyLimits(ctx context.Context, r record) error {
	_, err := docker(ctx, "update", "--memory", memArg(r.MemoryMB), "--memory-swap", memArg(r.MemoryMB),
		"--cpus", cpuArg(r.CPUs), d.cname(r.Name))
	return err
}

func (d *Daemon) stop(ctx context.Context, name string) error {
	_, err := docker(ctx, "stop", "-t", "10", d.cname(name))
	if err != nil && strings.Contains(err.Error(), "No such container") {
		return nil
	}
	return err
}

func (d *Daemon) SetState(ctx context.Context, name, want string) error {
	if want != "on" && want != "off" {
		return badf(`state must be "on" or "off"`)
	}
	defer d.lock(name)()
	r, err := d.agent(name)
	if err != nil {
		return err
	}
	if want == "off" {
		r.On, r.Failed = false, false
		if err := d.store.put(r); err != nil {
			return err
		}
		return d.stop(ctx, name)
	}
	if r.Auth == "" {
		return badf("%s needs setup first; run: agentctl setup %s", name, name)
	}
	cs, err := d.containers(ctx)
	if err != nil {
		return err
	}
	if c, ok := cs[name]; !ok || !c.up() {
		recipe, err := d.needsBuild(ctx, r.Image)
		if err != nil {
			return err
		}
		if recipe != "" {
			r.On, r.Failed = true, false
			if err := d.store.put(r); err != nil {
				return err
			}
			if ok { // it would be replaced anyway, and a restart of the daemon meanwhile starts agents that have none
				if _, err := docker(ctx, "rm", d.cname(name)); err != nil {
					return err
				}
			}
			d.buildFor(name, recipe, false)
			return nil
		}
	}
	if _, err := d.imageID(ctx, r.Image); err != nil {
		return err
	}
	r.On, r.Failed = true, false
	if err := d.store.put(r); err != nil {
		return err
	}
	return d.start(ctx, r)
}

func (d *Daemon) Restart(ctx context.Context, name string) error {
	defer d.lock(name)()
	r, err := d.agent(name)
	if err != nil {
		return err
	}
	if !r.On {
		return badf("%s is off; run: agentctl on %s", name, name)
	}
	if recipe, err := d.needsBuild(ctx, r.Image); err != nil {
		return err
	} else if recipe != "" {
		d.buildFor(name, recipe, true) // it keeps running until the image is there
		return nil
	}
	if _, err := d.imageID(ctx, r.Image); err != nil {
		return err
	}
	r.Failed = false
	if err := d.store.put(r); err != nil {
		return err
	}
	if err := d.stop(ctx, name); err != nil {
		return err
	}
	return d.start(ctx, r)
}

func (d *Daemon) SetLimits(ctx context.Context, name string, q api.LimitsRequest) error {
	defer d.lock(name)()
	r, err := d.agent(name)
	if err != nil {
		return err
	}
	if q.MemoryMB != 0 {
		r.MemoryMB = q.MemoryMB
	}
	if q.CPUs != 0 {
		r.CPUs = q.CPUs
	}
	if err := d.checkLimits(r.MemoryMB, r.CPUs); err != nil {
		return err
	}
	cs, err := d.containers(ctx)
	if err != nil {
		return err
	}
	if _, ok := cs[name]; ok {
		if err := d.applyLimits(ctx, r); err != nil {
			return err
		}
	}
	return d.store.put(r)
}

// Remove deletes the container and keeps the login, conversations and files.
func (d *Daemon) Remove(ctx context.Context, name string) error {
	defer d.lock(name)()
	r, err := d.agent(name)
	if err != nil {
		return err
	}
	if err := d.stop(ctx, name); err != nil {
		return err
	}
	if _, err := docker(ctx, "rm", d.cname(name)); err != nil && !strings.Contains(err.Error(), "No such container") {
		return err
	}
	r.On, r.Failed, r.Removed = false, false, true
	return d.store.put(r)
}

func (d *Daemon) Attach(ctx context.Context, name string) (api.Command, error) {
	a, err := d.Get(ctx, name)
	if err != nil {
		return api.Command{}, err
	}
	c := api.Command{State: a.State}
	if a.State == "running" || a.State == "started outside agentctl" {
		c.Argv = []string{"docker", "exec", "-it", d.cname(name), "tmux", "attach-session", "-t", "main"}
	}
	return c, nil
}

// SetupCommand is the sign-in container for the client to run, since signing in
// needs the owner's terminal. The client adds -t when it has one.
func (d *Daemon) SetupCommand(ctx context.Context, name, auth string) (api.Command, error) {
	box, err := d.setupBox(ctx, name, auth)
	if err != nil {
		return api.Command{}, err
	}
	argv := append([]string{"docker", "run", "--rm", "-i", "--name", d.setupName(name)}, box...)
	return api.Command{Argv: append(argv, "agent-setup")}, nil
}

func (d *Daemon) setupName(name string) string { return d.cname(name) + "-setup" }

// setupBox returns the docker arguments of the container that signs an agent in,
// up to and including the image.
func (d *Daemon) setupBox(ctx context.Context, name, auth string) ([]string, error) {
	r, err := d.setupCheck(ctx, name, auth)
	if err != nil {
		return nil, err
	}
	id, err := d.imageID(ctx, r.Image)
	if err != nil {
		return nil, err
	}
	return append(d.boxArgs(r), "--env", "AGENT_AUTH="+auth, id), nil
}

// setupCheck says whether an agent can be signed in now.
func (d *Daemon) setupCheck(ctx context.Context, name, auth string) (record, error) {
	if auth != api.AuthAccount && auth != api.AuthAPIKey {
		return record{}, badf("sign-in method must be account or apikey")
	}
	a, err := d.Get(ctx, name)
	if err != nil {
		return record{}, err
	}
	switch a.State {
	case "running", "restarting", "started outside agentctl":
		return record{}, badf("%s is running; run agentctl off %s before changing its sign-in", name, name)
	}
	r, err := d.agent(name)
	if err != nil {
		return record{}, err
	}
	if r.Type == "codex" && auth == api.AuthAccount {
		return record{}, badf("Codex with a ChatGPT account is not built yet; use --api-key")
	}
	return r, nil
}

func (d *Daemon) SetAuth(name, auth string) error {
	if auth != api.AuthAccount && auth != api.AuthAPIKey {
		return badf("sign-in method must be account or apikey")
	}
	defer d.lock(name)()
	r, err := d.agent(name)
	if err != nil {
		return err
	}
	r.Auth = auth
	return d.store.put(r)
}

func (d *Daemon) Logs(ctx context.Context, name string) (string, error) {
	a, err := d.Get(ctx, name)
	if err != nil {
		return "", err
	}
	if a.State == "running" {
		return docker(ctx, "exec", d.cname(name), "tmux", "capture-pane", "-p", "-S", "-500", "-t", "main")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := run(ctx, "docker", "logs", "--tail", "200", d.cname(name))
	if err != nil && strings.Contains(err.Error(), "No such container") {
		return "", badf("%s has not run yet", name)
	}
	return out, err
}

// reconcile finishes changes that a daemon crash left half done. A container
// that ran and was then stopped by someone else is left alone.
func (d *Daemon) reconcile(ctx context.Context) error {
	cs, err := d.containers(ctx)
	if err != nil {
		return err
	}
	for _, r := range d.store.all() {
		c, ok := cs[r.Name]
		up := ok && c.up()
		var err error
		switch {
		case r.On && !r.Failed && (!ok || c.State.Status == "created"):
			err = d.SetState(ctx, r.Name, "on")
		case !r.On && up:
			err = d.SetState(ctx, r.Name, "off")
		}
		if err != nil {
			log.Printf("%s: %v", r.Name, err)
		}
	}
	return nil
}

type sample struct {
	at    time.Time
	count int
}

// tracker spots crash loops from Docker's restart counts, which only return to
// zero when a container is started by hand.
type tracker struct {
	seen   map[string][]sample
	primed bool // false until the first full look
}

// observe records a count and reports whether the agent is crash looping.
func (t *tracker) observe(name string, count int, now time.Time) bool {
	s := t.seen[name]
	if len(s) > 0 && count < s[len(s)-1].count {
		s = nil // started again by hand
	}
	if len(s) == 0 && t.primed {
		s = []sample{{now, 0}} // new since the last look, so every restart is recent
	}
	s = append(s, sample{now, count})
	for now.Sub(s[0].at) > restartWindow {
		s = s[1:]
	}
	t.seen[name] = s
	return count-s[0].count >= maxRestarts
}

// watch stops agents that keep crashing.
func (d *Daemon) watch(ctx context.Context) {
	t := tracker{seen: map[string][]sample{}}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		cs, err := d.containers(ctx)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("checking agents: %v", err)
			}
			continue
		}
		for name := range t.seen {
			if c, ok := cs[name]; !ok || !c.up() {
				delete(t.seen, name)
			}
		}
		for name, c := range cs {
			if c.up() && t.observe(name, c.RestartCount, time.Now()) {
				if err := d.fail(ctx, name); err != nil {
					log.Printf("%s: %v", name, err)
				}
			}
		}
		t.primed = true
	}
}

func (d *Daemon) fail(ctx context.Context, name string) error {
	defer d.lock(name)()
	r, err := d.agent(name)
	if err != nil {
		return err
	}
	// Look again under the lock: it may have been turned off or fixed meanwhile.
	cs, err := d.containers(ctx)
	if err != nil {
		return err
	}
	if c, ok := cs[name]; !ok || !c.up() || !r.On || r.Failed || c.RestartCount < maxRestarts {
		return nil
	}
	log.Printf("%s keeps crashing; stopping it", name)
	d.notify.send(name, "crash")
	r.Failed = true
	if err := d.store.put(r); err != nil {
		return err
	}
	return d.stop(ctx, name)
}

var errRunning = errors.New("another agentctl daemon is already running")
