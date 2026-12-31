package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// Moving an agent copies its home and its folder to another host or cluster. The
// agent is off meanwhile. The old copy is only marked as removed, and that before
// the new one starts, so the two never run at the same time and nothing is lost
// if a move fails.

const (
	moveLimit = 3 * time.Hour
	partHome  = "home"
	partWork  = "work"
)

// luggage describes an agent on the move.
type luggage struct {
	Type     string  `json:"type"`
	Auth     string  `json:"auth"`
	Dir      string  `json:"dir"` // where it was
	Source   string  `json:"source"`
	Image    string  `json:"image"` // as users know it
	MemoryMB int64   `json:"memory_mb"`
	CPUs     float64 `json:"cpus"`
	Home     amount  `json:"home"`
	Work     amount  `json:"work"`
}

// amount is how much a folder holds. Both sides count, to see that all arrived.
type amount struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

type welcome struct {
	Building bool `json:"building"` // the image is not there yet, so ask again
}

// moveJob is a move under way, or how the last one ended.
type moveJob struct {
	to      string
	state   string // "working", "done" or "failed"
	message string
	total   int64
	copied  atomic.Int64
	ended   time.Time
}

func (d *Daemon) moveStatus(name string) (api.MoveStatus, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j := d.moves[name]
	if j == nil {
		return api.MoveStatus{}, false
	}
	s := api.MoveStatus{State: j.state, Message: j.message, To: j.to, CopiedMB: j.copied.Load() >> 20, TotalMB: j.total >> 20}
	if j.state == "failed" && time.Since(j.ended) > 10*time.Minute {
		return s, false
	}
	return s, true
}

// moveNote tells people looking at the agent how its move goes.
func (d *Daemon) moveNote(name string) string {
	s, ok := d.moveStatus(name)
	switch {
	case !ok || s.State == "done":
		return ""
	case s.State == "failed":
		return s.Message
	case s.CopiedMB > 0:
		return fmt.Sprintf("%s: %d of %d MB", s.Message, min(s.CopiedMB, s.TotalMB), s.TotalMB)
	}
	return s.Message
}

func (d *Daemon) MoveStatus(name string) (api.MoveStatus, error) {
	s, ok := d.moveStatus(name)
	if !ok {
		return s, badf("%s is not being moved", name)
	}
	return s, nil
}

// destination is where an agent goes: another part of this daemon, or a linked host.
type destination struct {
	name  string // for people
	check func(context.Context, luggage) (welcome, error)
	send  func(ctx context.Context, contentType string, body io.Reader) error
	on    func(context.Context) error
	has   func(context.Context) bool
}

func (d *Daemon) destination(name, target string) (destination, error) {
	var out destination
	self := d.links.d // the host's own Daemon, also for an agent in a cluster
	for _, h := range self.found.Hosts(time.Now()) {
		if h.Target == target && target != "" {
			if !h.Self && h.Status != "online" {
				return out, badf("%s is %s", h.Name, h.Status)
			}
			out.name = h.Name
		}
	}
	if out.name == "" {
		return out, badf("no such linked host or cluster; see agentctl hosts")
	}
	host, k8s, _ := strings.Cut(target, "/")
	if host == self.links.id() {
		to := self
		if k8s != "" {
			to = self.clusters.find(k8s)
		}
		if to == nil || to == d {
			return out, badf("%s is on %s already", name, out.name)
		}
		out.check = func(ctx context.Context, m luggage) (welcome, error) { return to.Expect(ctx, name, m) }
		out.send = func(ctx context.Context, ct string, body io.Reader) error {
			return to.Receive(ctx, name, ct, body)
		}
		out.on = func(ctx context.Context) error { return to.SetState(ctx, name, "on") }
		out.has = func(context.Context) bool { return false } // its answer always gets here
		return out, nil
	}
	h, _, err := self.links.find(host)
	if err != nil {
		return out, err
	}
	path := "/v1/agents/" + name
	if k8s != "" {
		path = "/v1/hosts/" + url.PathEscape(k8s) + path[3:]
	}
	call := func(ctx context.Context, method, sub string, in, v any) error {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, 100*time.Second)
		defer cancel()
		code, reply, err := self.links.send(ctx, h, method, path+sub, b)
		if err != nil {
			return fmt.Errorf("%s cannot be reached", h.Name)
		}
		return answer(h.Name, code, reply, v)
	}
	out.check = func(ctx context.Context, m luggage) (w welcome, err error) {
		return w, call(ctx, "POST", "/expect", m, &w)
	}
	out.on = func(ctx context.Context) error {
		defer self.links.check(ctx, h) // so that the next listing shows it
		return call(ctx, "PUT", "/state", api.StateRequest{State: "on"}, nil)
	}
	out.has = func(ctx context.Context) bool { return call(ctx, "GET", "", nil, nil) == nil }
	out.send = func(ctx context.Context, ct string, body io.Reader) error {
		c, err := self.links.client(h)
		if err != nil {
			return err
		}
		r, err := http.NewRequestWithContext(ctx, "POST", "https://"+net.JoinHostPort(h.Addr, strconv.Itoa(h.Port))+path+"/receive", body)
		if err != nil {
			return err
		}
		r.Header.Set("Content-Type", ct)
		resp, err := c.Do(r)
		if err != nil {
			return fmt.Errorf("lost contact with %s: %w", h.Name, err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
		if err != nil {
			return fmt.Errorf("lost contact with %s: %w", h.Name, err)
		}
		return answer(h.Name, resp.StatusCode, b, nil)
	}
	return out, nil
}

func answer(host string, code int, b []byte, v any) error {
	switch {
	case code == http.StatusNotFound || code == http.StatusMethodNotAllowed:
		return badf("%s has an older agentctl that cannot take agents; update it first", host)
	case code != http.StatusOK:
		return badf("%s", message(b, code))
	case v != nil:
		return json.Unmarshal(b, v)
	}
	return nil
}

// Move starts moving an agent. target comes from api.Host.
func (d *Daemon) Move(ctx context.Context, name, target string) error {
	r, err := d.claudeOnly(name) // others keep their conversations by folder, which is not solved yet
	if err != nil {
		return err
	}
	if r.Shared {
		return badf("%s works in your own folder %s, which cannot be moved with it; add a new agent there instead", name, r.Dir)
	}
	if j, ok := d.job(name); ok && j.state == "working" {
		return badf("%s is being signed in", name)
	}
	to, err := d.destination(name, target)
	if err != nil {
		return err
	}
	m := luggage{Type: r.Type, Auth: r.Auth, Dir: r.Dir, Source: r.Source, Image: d.imageName(r.Image), MemoryMB: r.MemoryMB, CPUs: r.CPUs}
	if _, err := to.check(ctx, m); err != nil {
		return err
	}
	j := &moveJob{to: to.name, state: "working", message: "Getting ready to move to " + to.name}
	d.mu.Lock()
	defer d.mu.Unlock()
	if old := d.moves[name]; old != nil && old.state == "working" {
		return badf("%s is already being moved", name)
	}
	if d.moves == nil {
		d.moves = map[string]*moveJob{}
	}
	d.moves[name] = j
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveLimit)
		defer cancel()
		note, err := d.move(ctx, name, m, to, j)
		d.mu.Lock()
		defer d.mu.Unlock()
		j.ended, j.state, j.message = time.Now(), "done", note
		if err != nil {
			j.state, j.message = "failed", fmt.Sprintf("Not moved to %s: %v", to.name, err)
			log.Printf("%s: %s", d.label(name), j.message)
		} else {
			log.Printf("%s: moved to %s", d.label(name), to.name)
		}
	}()
	return nil
}

func (d *Daemon) says(j *moveJob, format string, a ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j.message = fmt.Sprintf(format, a...)
}

func (d *Daemon) move(ctx context.Context, name string, m luggage, to destination, j *moveJob) (string, error) {
	// All that takes time and can fail comes first, while the agent still works.
	r, err := d.agent(name)
	if err != nil {
		return "", err
	}
	id, err := d.anyImage(ctx, r)
	if err != nil {
		return "", err
	}
	if err := d.weigh(ctx, r, id, &m); err != nil {
		return "", err
	}
	for {
		w, err := to.check(ctx, m)
		if err != nil {
			return "", err
		}
		if !w.Building {
			break
		}
		d.says(j, "Waiting for its image on %s", to.name)
		select {
		case <-ctx.Done():
			return "", errors.New("its image took too long")
		case <-time.After(3 * time.Second):
		}
	}

	free := d.lock(name)
	r, err = d.agent(name)
	if err != nil {
		free()
		return "", err
	}
	if r.Auth != m.Auth || r.Dir != m.Dir || d.imageName(r.Image) != m.Image {
		free()
		return "", badf("its settings changed meanwhile; try again")
	}
	m.MemoryMB, m.CPUs = r.MemoryMB, r.CPUs
	r.Moving = true // commands are refused from here on; On stays, to know what to go back to
	if err := d.store.put(r); err != nil {
		free()
		return "", err
	}
	d.says(j, "Stopping it")
	err = d.stop(ctx, name)
	free()
	if err == nil {
		err = d.carry(ctx, r, id, m, to, j)
	}
	if err != nil {
		if e := d.unmove(name); e != nil {
			err = fmt.Errorf("%w. It could not be turned on again either: %v", err, e)
		}
		return "", err
	}

	defer d.lock(name)()
	wasOn := r.On
	r.Moving, r.On, r.Failed, r.Removed = false, false, false, true
	if err := d.store.put(r); err != nil {
		return "", fmt.Errorf("it is on %s now, turned off, but the old one could not be marked as moved: %w", to.name, err)
	}
	if err := d.box.remove(ctx, name); err != nil {
		log.Printf("%s: %v", d.label(name), err) // it is off, and goes with a purge
	}
	if wasOn {
		d.says(j, "Starting it on %s", to.name)
		if err := to.on(ctx); err != nil {
			return fmt.Sprintf("It is on %s now, but did not start: %v", to.name, err), nil
		}
	}
	return "It is on " + to.name + " now.", nil
}

// unmove puts an agent back as it was before a move that failed.
func (d *Daemon) unmove(name string) error {
	free := d.lock(name)
	r, ok := d.store.get(name)
	if ok && r.Moving {
		r.Moving = false
		if err := d.store.put(r); err != nil {
			free()
			return err
		}
	}
	free()
	if !ok || r.Removed || !r.On || r.Failed {
		return nil
	}
	return d.SetState(context.Background(), name, "on")
}

const weighScript = `find . -mindepth 1 ! -type s -printf '%y %s\n' | awk '{ n++; if ($1 == "f") b += $2 } END { printf "%.0f %.0f\n", n, b }'`

func (d *Daemon) amount(ctx context.Context, r record, id, part string) (amount, error) {
	var b bytes.Buffer
	var a amount
	err := d.box.stream(ctx, r, id, part, false, nil, &b, "sh", "-c", weighScript)
	if err == nil {
		_, err = fmt.Sscan(b.String(), &a.Files, &a.Bytes)
	}
	if err != nil {
		return a, fmt.Errorf("looking at its files: %w", err)
	}
	return a, nil
}

func (d *Daemon) weigh(ctx context.Context, r record, id string, m *luggage) (err error) {
	if m.Home, err = d.amount(ctx, r, id, partHome); err == nil {
		m.Work, err = d.amount(ctx, r, id, partWork)
	}
	return err
}

// carry copies an agent that is off. The body is a luggage in JSON and two tar
// archives, as parts of one request, so that it arrives whole or not at all.
func (d *Daemon) carry(ctx context.Context, r record, id string, m luggage, to destination, j *moveJob) error {
	if c := d.cluster; c != nil { // a new tool pod, which has its whole life before it
		if err := c.dropTool(ctx, r.Name); err != nil {
			return err
		}
		defer c.dropTool(context.Background(), r.Name)
	}
	if err := d.weigh(ctx, r, id, &m); err != nil {
		return err
	}
	d.mu.Lock()
	j.total, j.message = m.Home.Bytes+m.Work.Bytes, "Copying it to "+to.name
	d.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	w := multipart.NewWriter(pw)
	packed := make(chan error, 1)
	go func() {
		err := func() error {
			p, err := w.CreateFormField("agent")
			if err == nil {
				err = json.NewEncoder(p).Encode(m)
			}
			for _, part := range []string{partHome, partWork} {
				if err != nil {
					return err
				}
				if p, err = w.CreateFormField(part); err == nil {
					t := &tarTail{w: p, count: &j.copied}
					if err = d.box.stream(ctx, r, id, part, false, nil, t, "tar", "-cf", "-", "."); err == nil && !t.whole() {
						err = errors.New("the archive is not complete")
					}
				}
			}
			if err != nil {
				return err
			}
			return w.Close()
		}()
		pw.CloseWithError(err)
		packed <- err
	}()
	err := to.send(ctx, w.FormDataContentType(), pr)
	pr.CloseWithError(errors.New("the other side stopped"))
	cancel()
	if perr := <-packed; err != nil && perr != nil && !strings.Contains(perr.Error(), "the other side stopped") && !errors.Is(perr, context.Canceled) {
		return fmt.Errorf("packing it: %w", perr) // the cause, where the other error is its effect
	}
	if err != nil && strings.HasPrefix(err.Error(), "lost contact") {
		// It may have arrived, with only the answer lost.
		if to.has(context.Background()) {
			return nil
		}
	}
	return err
}

// tarTail passes an archive on and notes whether its end mark came by.
type tarTail struct {
	w     io.Writer
	count *atomic.Int64
	size  int64
	zeros int64 // at the end so far
}

func (t *tarTail) Write(p []byte) (int, error) {
	if rest := len(bytes.TrimRight(p, "\x00")); rest > 0 {
		t.zeros = int64(len(p) - rest)
	} else {
		t.zeros += int64(len(p))
	}
	n, err := t.w.Write(p)
	t.size += int64(n)
	t.count.Add(int64(n))
	return n, err
}

func (t *tarTail) whole() bool { return t.size%512 == 0 && t.zeros >= 1024 }

// ---- The receiving side

// arrival turns luggage into an agent of this host or cluster.
func (d *Daemon) arrival(ctx context.Context, name string, m luggage) (record, error) {
	r := record{Name: name, Type: m.Type, Auth: m.Auth, Source: m.Source, MemoryMB: m.MemoryMB, CPUs: m.CPUs}
	if !nameRE.MatchString(name) || m.Type != "claude" || m.Auth != api.AuthAccount && m.Auth != api.AuthAPIKey {
		return r, badf("that is not an agent that can be moved")
	}
	if old, ok := d.store.get(name); ok && old.Removed {
		return r, badf("%s still has the data of an agent called %s that was removed or moved away; delete it first with: agentctl remove %s/%s --purge", d.host, name, d.host, name)
	} else if ok {
		return r, badf("%s already has an agent called %s", d.host, name)
	}
	if m.Image != "base" {
		_, ok := d.recipes.get(m.Image)
		if !ok && d.cluster == nil { // it may still have the image itself
			_, err := d.imageID(ctx, m.Image)
			ok = err == nil
		}
		if !ok {
			return r, badf("%s has no recipe for the image %s", d.host, m.Image)
		}
	}
	r.Image = d.resolveImage(m.Image)
	// Limits that do not fit become the usual ones.
	if mb, cpus := d.capacity(); mb > 0 {
		if r.MemoryMB < 256 || r.MemoryMB > mb {
			r.MemoryMB = mb / 2
		}
		if r.CPUs < 0.1 || r.CPUs > float64(cpus) {
			r.CPUs = max(1, float64(cpus)/2)
		}
	}
	if err := d.checkLimits(r.MemoryMB, r.CPUs); err != nil {
		return r, err
	}
	need := (m.Home.Bytes + m.Work.Bytes) >> 20
	if c := d.cluster; c != nil {
		r.Dir = c.work(name)
		if need > int64(c.cfg.StorageGB)*1024*95/100 {
			return r, badf("it has %d GB of files, and agents in %s get %d GB", need>>10, d.host, c.cfg.StorageGB)
		}
		if err := c.prepare(ctx); err != nil {
			return r, err
		}
		return r, c.free(ctx, name)
	}
	r.Dir = filepath.Join(d.cfg.CloneDir, name)
	var st syscall.Statfs_t
	if syscall.Statfs(d.cfg.Home, &st) == nil {
		if left := int64(st.Bavail) * st.Bsize >> 20; need+need/10+1024 > left {
			return r, badf("it has %d MB of files, and %s has only %d MB of disk space left", need, d.host, left)
		}
	}
	if _, err := os.Lstat(r.Dir); err == nil {
		return r, badf("%s already exists on %s", r.Dir, d.host)
	}
	if _, err := docker(ctx, "volume", "inspect", d.volume(name)); err == nil {
		return r, badf("%s already has a Docker volume called %s", d.host, d.volume(name))
	}
	return r, nil
}

// Expect says whether an agent can come here, and builds its image if needed.
func (d *Daemon) Expect(ctx context.Context, name string, m luggage) (welcome, error) {
	r, err := d.arrival(ctx, name, m)
	if err != nil {
		return welcome{}, err
	}
	recipe, err := d.needsBuild(ctx, r.Image)
	if err != nil {
		return welcome{}, err
	}
	if recipe == "" {
		_, err := d.imageID(ctx, r.Image)
		return welcome{}, err
	}
	if building, failed := d.builds.progress(r.Image); failed && !building {
		return welcome{}, badf("its image %s did not build on %s; see: agentctl image log %s", recipe, d.host, d.label(recipe))
	}
	d.builds.start(recipe, false)
	return welcome{Building: true}, nil
}

// Receive takes in what carry sends. The agent is off afterwards.
func (d *Daemon) Receive(ctx context.Context, name, contentType string, body io.Reader) (err error) {
	_, params, ok := strings.Cut(contentType, "boundary=")
	if !ok {
		return badf("bad request")
	}
	in := multipart.NewReader(body, strings.Trim(params, `"`))
	next := func(want string) (io.Reader, error) {
		p, err := in.NextPart()
		if err != nil {
			return nil, fmt.Errorf("the copy broke off: %w", err)
		}
		if p.FormName() != want {
			return nil, badf("bad request")
		}
		return p, nil
	}
	var m luggage
	p, err := next("agent")
	if err == nil {
		err = json.NewDecoder(io.LimitReader(p, 1<<20)).Decode(&m)
	}
	if err != nil {
		return err
	}
	defer d.lock(name)()
	r, err := d.arrival(ctx, name, m)
	if err != nil {
		return err
	}
	id, err := d.imageID(ctx, r.Image)
	if err != nil {
		return err
	}
	if err := d.box.room(ctx, r, id); err != nil {
		return err
	}
	// If the daemon stops half way, this is what the owner can purge.
	part := r
	part.Auth, part.Removed = "", true
	defer func() {
		if err == nil {
			return
		}
		bg := context.Background()
		derr := d.box.deleteHome(bg, name)
		if d.cluster == nil {
			derr = errors.Join(derr, deleteTree(r.Dir))
		}
		if derr == nil {
			derr = d.store.drop(name)
		}
		if derr != nil {
			log.Printf("%s: cleaning up after a move that failed: %v", d.label(name), derr)
		}
	}()
	if err := d.store.put(part); err != nil {
		return err
	}
	for _, x := range []struct {
		part string
		want amount
	}{{partHome, m.Home}, {partWork, m.Work}} {
		p, err := next(x.part)
		if err != nil {
			return err
		}
		// A new volume starts with some files from the image.
		if err := d.box.stream(ctx, r, id, x.part, true, p, nil, "sh", "-c", "find . -mindepth 1 -delete && exec tar -xpf - --no-same-owner"); err != nil {
			return fmt.Errorf("unpacking it: %w", err)
		}
		got, err := d.amount(ctx, r, id, x.part)
		if err != nil {
			return err
		}
		if got != x.want {
			return fmt.Errorf("only part of it arrived: %d of %d files, %d of %d bytes", got.Files, x.want.Files, got.Bytes, x.want.Bytes)
		}
	}
	if _, err := in.NextPart(); err != io.EOF {
		return errors.New("the copy broke off")
	}
	if err := d.box.stream(ctx, r, id, partHome, true, nil, nil, "python3", "-I", "-c", rehome, m.Dir, r.Dir); err != nil {
		return fmt.Errorf("fitting it to its new folder: %w", err)
	}
	return d.store.put(r)
}

// rehome tells Claude that its folder has moved: it keeps conversations and the
// owner's trust under the folder's path.
const rehome = `
import json, os, re, sys
old, new = sys.argv[1:]
if old == new:
    sys.exit()
key = lambda p: re.sub(r"[^a-zA-Z0-9]", "-", p)
root = "/home/agent/.claude/projects"
for n in sorted(os.listdir(root)) if os.path.isdir(root) else []:
    if n == key(old) or n.startswith(key(old) + "-"):
        to = os.path.join(root, key(new) + n[len(key(old)):])
        if not os.path.lexists(to):
            os.rename(os.path.join(root, n), to)
path = "/home/agent/.claude.json"
if os.path.isfile(path):
    with open(path) as f:
        d = json.load(f)
    ps = d.get("projects")
    if isinstance(ps, dict):
        d["projects"] = {new + p[len(old):] if p == old or p.startswith(old + "/") else p: v for p, v in ps.items()}
        os.umask(0o077)
        with open(path + ".tmp", "w") as f:
            json.dump(d, f, indent=2)
        os.replace(path + ".tmp", path)
`

// ---- What the engines do for it

// pipe runs a command between two streams.
func pipe(ctx context.Context, in io.Reader, out io.Writer, name string, args ...string) error {
	p := exec.CommandContext(ctx, name, args...)
	p.WaitDelay = 5 * time.Second
	var said bytes.Buffer
	p.Stdin, p.Stdout, p.Stderr = in, out, &said
	if err := p.Run(); err != nil {
		if s := lastLine(said.String()); s != "" {
			return fmt.Errorf("%w: %s", err, plain(s))
		}
		return err
	}
	return nil
}

func (e dockerEngine) stream(ctx context.Context, r record, id, part string, write bool, in io.Reader, out io.Writer, cmd ...string) error {
	mount, dir := "type=volume,source="+e.d.volume(r.Name)+",target=/home/agent", "/home/agent"
	if part == partWork {
		mount, dir = "type=bind,source="+r.Dir+",target="+r.Dir, r.Dir
	}
	if !write {
		mount += ",readonly"
	}
	return pipe(ctx, in, out, "docker", append([]string{"run", "--rm", "-i", "--network", "none", "--read-only", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--memory", "1g", "--pids-limit", "100", "--log-driver", "none",
		"--mount", mount, "--workdir", dir, "--entrypoint", cmd[0], id}, cmd[1:]...)...)
}

func (e dockerEngine) room(_ context.Context, r record, _ string) error {
	if err := os.MkdirAll(filepath.Dir(r.Dir), 0o755); err != nil {
		return err
	}
	return os.Mkdir(r.Dir, 0o755) // the volume makes itself
}

func (c *cluster) stream(ctx context.Context, r record, id, part string, _ bool, in io.Reader, out io.Writer, cmd ...string) error {
	pod, dir := c.pod(r.Name), "/home/agent"
	if part == partWork {
		dir = r.Dir
	}
	if up, err := c.isUp(ctx, r.Name); err != nil {
		return err
	} else if !up {
		if err := c.withTool(ctx, r, id); err != nil {
			return err
		}
		pod = c.tool(r.Name)
	}
	argv := execArgs(pod, in != nil, append([]string{"sh", "-c", `cd "$1" && shift && exec "$@"`, "sh", dir}, cmd...))
	return pipe(ctx, in, out, c.kubectl, c.args(argv)...)
}

func (c *cluster) room(ctx context.Context, r record, id string) error {
	if err := c.free(ctx, r.Name); err != nil {
		return err // someone else's, so nothing here may be cleaned up
	}
	err := deleteTree(c.staging(r.Name))
	if err == nil {
		err = c.withTool(ctx, r, id)
	}
	if err == nil {
		_, err = c.inTool(ctx, r.Name, "", "mkdir", "-p", r.Dir)
	}
	if err != nil {
		if e := c.deleteHome(context.Background(), r.Name); e != nil {
			log.Printf("%s: %v", c.d.label(r.Name), e)
		}
	}
	return err
}
