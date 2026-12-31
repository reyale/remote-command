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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// Moving an agent copies its home and its folder to another host or cluster. The
// agent is off meanwhile. The original is marked as removed before the new one
// starts, so the two never run at the same time, and is only deleted once the new
// one runs, so nothing is lost if a move fails.

const (
	moveLimit = 3 * time.Hour
	startWait = 5 * time.Minute // a cluster may have to load the image first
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

	Commits []string `json:"commits,omitempty"` // its latest, to tell what only an old copy has
	Replace string   `json:"replace,omitempty"` // from api.MoveRequest
}

// amount is how much a folder holds. Both sides count, to see that all arrived.
type amount struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

type welcome struct {
	Building bool        `json:"building"`      // the image is not there yet, so ask again
	Old      *api.Doomed `json:"old,omitempty"` // in the way, and the owner has not agreed to replace it
}

// moveJob is a move under way, or how the last one ended.
type moveJob struct {
	to      string
	target  string
	started time.Time
	copying bool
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
	get   func(context.Context) (api.Agent, error)
}

func (d *Daemon) destination(name, target string) (destination, error) {
	var out destination
	self := d.links.d // the host's own Daemon, also for an agent in a cluster
	for _, h := range self.found.Nodes(time.Now()) {
		if h.Target == target && target != "" {
			if !h.Self && h.Status != "online" {
				return out, badf("%s is %s", h.Name, h.Status)
			}
			out.name = h.Name
		}
	}
	if out.name == "" {
		return out, badf("no such node; see: agentctl nodes")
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
		out.get = func(ctx context.Context) (api.Agent, error) { return to.Get(ctx, name) }
		return out, nil
	}
	h, _, err := self.links.find(host)
	if err != nil {
		return out, err
	}
	path := "/v1/agents/" + name
	if k8s != "" {
		path = "/v1/nodes/" + url.PathEscape(k8s) + path[3:]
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
		if err := self.links.unknownCall(h, code); err != nil {
			return err
		}
		return answer(code, reply, v)
	}
	out.check = func(ctx context.Context, m luggage) (w welcome, err error) {
		return w, call(ctx, "POST", "/expect", m, &w)
	}
	out.on = func(ctx context.Context) error {
		defer self.links.check(ctx, h) // so that the next listing shows it
		return call(ctx, "PUT", "/state", api.StateRequest{State: "on"}, nil)
	}
	out.get = func(ctx context.Context) (a api.Agent, err error) { return a, call(ctx, "GET", "", nil, &a) }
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
		return answer(resp.StatusCode, b, nil)
	}
	return out, nil
}

func answer(code int, b []byte, v any) error {
	switch {
	case code != http.StatusOK:
		return badf("%s", message(b, code))
	case v != nil:
		return json.Unmarshal(b, v)
	}
	return nil
}

// Move starts moving an agent, unless there is an old copy in the way that the
// owner has not agreed to replace.
func (d *Daemon) Move(ctx context.Context, name string, q api.MoveRequest) (api.MoveReply, error) {
	var none api.MoveReply
	r, err := d.signedIn(name)
	if err != nil {
		return none, err
	}
	if r.Shared {
		return none, badf("%s works in your own folder %s, which cannot be moved with it; add a new agent there instead", name, r.Dir)
	}
	if j, ok := d.job(name); ok && j.state == "working" {
		return none, badf("%s is being signed in", name)
	}
	to, err := d.destination(name, q.Target)
	if err != nil {
		return none, err
	}
	m := luggage{Type: r.Type, Auth: r.Auth, Dir: r.Dir, Source: r.Source, Image: d.imageName(r.Image), MemoryMB: r.MemoryMB, CPUs: r.CPUs, Replace: q.Replace}
	m.Commits = d.commits(ctx, r)
	w, err := to.check(ctx, m)
	if err != nil {
		return none, err
	}
	if w.Old != nil {
		return api.MoveReply{Old: w.Old}, nil
	}
	j := &moveJob{to: to.name, target: q.Target, started: time.Now(), state: "working", message: "Getting ready to move to " + to.name}
	d.mu.Lock()
	defer d.mu.Unlock()
	if old := d.moves[name]; old != nil && old.state == "working" {
		return none, badf("%s is already being moved", name)
	}
	if d.moves == nil {
		d.moves = map[string]*moveJob{}
	}
	d.moves[name] = j
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), moveLimit)
		defer cancel()
		note, err := d.move(ctx, name, m, to, j, q.Keep)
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
	return none, nil
}

// commits lists the latest commits in an agent's clone, if they can be read.
func (d *Daemon) commits(ctx context.Context, r record) []string {
	id, err := d.anyImage(ctx, r)
	if err != nil {
		return nil
	}
	out, err := d.box.inWork(ctx, r, id, "git rev-list --all HEAD -n 5000")
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(strings.Fields(out), func(c string) bool { return !commitRE.MatchString(c) })
}

func (d *Daemon) says(j *moveJob, format string, a ...any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j.copying = false
	j.message = fmt.Sprintf(format, a...)
}

func (d *Daemon) move(ctx context.Context, name string, m luggage, to destination, j *moveJob, keep bool) (string, error) {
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
		if w.Old != nil {
			return "", badf("the old copy on %s has changed since you were asked; try again", to.name)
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
		err = d.carry(ctx, r, id, &m, to, j)
	}
	if err != nil {
		if e := d.unmove(name); e != nil {
			err = fmt.Errorf("%w. It could not be turned on again either: %v", err, e)
		}
		return "", err
	}

	free = d.lock(name)
	wasOn := r.On
	r.Moving, r.On, r.Failed, r.Removed = false, false, false, true
	err = d.store.put(r)
	if err == nil {
		if e := d.box.remove(ctx, name); e != nil {
			log.Printf("%s: %v", d.label(name), e) // it is off, and goes with a purge
		}
	}
	free()
	if err != nil {
		return "", fmt.Errorf("it is on %s now, turned off, but the original could not be marked as moved: %w", to.name, err)
	}
	stays := fmt.Sprintf("The original is still here, turned off; to delete it: agentctl remove %s --purge", d.label(name))
	if wasOn {
		d.says(j, "Starting it on %s", to.name)
		if err := d.arrives(ctx, to); err != nil {
			return fmt.Sprintf("It is on %s now, but does not run yet: %v. %s", to.name, err, stays), nil
		}
	}
	note := "It is on " + to.name + " now."
	if keep {
		return note + " " + stays, nil
	}
	d.says(j, "Deleting the original")
	if err := d.leaveNothing(ctx, r, id, m); err != nil {
		log.Printf("%s: the original stays: %v", d.label(name), err)
		return fmt.Sprintf("%s %s. It was not deleted because %v", note, stays, err), nil
	}
	return note, nil
}

// arrives turns the agent on at its new place and waits until it runs.
func (d *Daemon) arrives(ctx context.Context, to destination) error {
	if err := to.on(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, startWait)
	defer cancel()
	for last := "nothing heard from it"; ; {
		if a, err := to.get(ctx); err == nil {
			if a.State == "running" {
				return nil
			}
			last = "it is " + a.State
			if a.Note != "" {
				last += " (" + a.Note + ")"
			}
			if a.State == "failed" || a.State == "off" {
				return errors.New(last)
			}
		}
		select {
		case <-ctx.Done():
			return errors.New(last)
		case <-time.After(time.Second):
		}
	}
}

// leaveNothing deletes the original of an agent that has moved, unless it is not
// what was sent any more.
func (d *Daemon) leaveNothing(ctx context.Context, sent record, id string, m luggage) error {
	defer d.lock(sent.Name)()
	r, ok := d.store.get(sent.Name)
	if !ok || r != sent {
		return errors.New("it was used again")
	}
	if !d.ownsDir(r) {
		return errors.New("its folder is not one that agentctl made")
	}
	for _, o := range d.store.everything() {
		if o.Name != r.Name && (within(o.Dir, r.Dir) || within(r.Dir, o.Dir)) {
			return fmt.Errorf("the agent %s uses its folder too", o.Name)
		}
	}
	now, err := d.amount(ctx, r, id, partWork, ".")
	if err != nil {
		return err
	}
	if now != m.Work {
		return errors.New("its folder has changed since it was copied")
	}
	return d.erase(ctx, r, true)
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

const weighScript = `cd "$1" && find . -mindepth 1 ! -type s -printf '%y %s\n' | awk '{ n++; if ($1 == "f") b += $2 } END { printf "%.0f %.0f\n", n, b }'`

func (d *Daemon) amount(ctx context.Context, r record, id, part, dir string) (amount, error) {
	var b bytes.Buffer
	var a amount
	err := d.box.stream(ctx, r, id, part, false, nil, &b, "sh", "-c", weighScript, "sh", dir)
	if err == nil {
		_, err = fmt.Sscan(b.String(), &a.Files, &a.Bytes)
	}
	if err != nil {
		return a, fmt.Errorf("looking at its files: %w", err)
	}
	return a, nil
}

func (d *Daemon) weigh(ctx context.Context, r record, id string, m *luggage) (err error) {
	if m.Home, err = d.amount(ctx, r, id, partHome, "."); err == nil {
		m.Work, err = d.amount(ctx, r, id, partWork, ".")
	}
	return err
}

// carry copies an agent that is off. The body is a luggage in JSON and two tar
// archives, as parts of one request, so that it arrives whole or not at all.
func (d *Daemon) carry(ctx context.Context, r record, id string, m *luggage, to destination, j *moveJob) error {
	if c := d.cluster; c != nil { // a new tool pod, which has its whole life before it
		if err := c.dropTool(ctx, r.Name); err != nil {
			return err
		}
		defer c.dropTool(context.Background(), r.Name)
	}
	if err := d.weigh(ctx, r, id, m); err != nil {
		return err
	}
	d.mu.Lock()
	j.total, j.copying, j.message = m.Home.Bytes+m.Work.Bytes, true, "Copying it to "+to.name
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
		if _, e := to.get(context.Background()); e == nil {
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
	if !nameRE.MatchString(name) || !slices.Contains(statusTypes, m.Type) || m.Auth != api.AuthAccount && m.Auth != api.AuthAPIKey {
		return r, badf("that is not an agent that can be moved")
	}
	old, known := d.store.get(name)
	replace := known && old.Removed && old.Type == m.Type && d.ownsDir(old)
	if replace {
		// Its place is taken over; see Expect for asking the owner first.
	} else if known && old.Removed {
		return r, badf("%s still has the data of an agent called %s that was removed or moved away; delete it first with: agentctl remove %s/%s --purge", d.node, name, d.node, name)
	} else if known {
		return r, badf("%s already has an agent called %s", d.node, name)
	}
	if m.Image != "base" {
		_, ok := d.recipes.get(m.Image)
		if !ok && d.cluster == nil { // it may still have the image itself
			_, err := d.imageID(ctx, m.Image)
			ok = err == nil
		}
		if !ok {
			return r, badf("%s has no recipe for the image %s", d.node, m.Image)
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
			return r, badf("it has %d GB of files, and agents in %s get %d GB", need>>10, d.node, c.cfg.StorageGB)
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
			return r, badf("it has %d MB of files, and %s has only %d MB of disk space left", need, d.node, left)
		}
	}
	if replace {
		return r, nil
	}
	if _, err := os.Lstat(r.Dir); err == nil {
		return r, badf("%s already exists on %s", r.Dir, d.node)
	}
	if _, err := docker(ctx, "volume", "inspect", d.volume(name)); err == nil {
		return r, badf("%s already has a Docker volume called %s", d.node, d.volume(name))
	}
	return r, nil
}

// inTheWay describes an old copy that the owner has not agreed to replace, or not
// as it is now. Commits that the arriving agent has too are left out.
func (d *Daemon) inTheWay(ctx context.Context, name string, m luggage) (*api.Doomed, error) {
	old, ok := d.store.get(name)
	if !ok {
		return nil, nil
	}
	p, err := d.doomed(ctx, old)
	if err != nil || p.Check == m.Replace {
		return nil, err
	}
	kept := p.Commits
	p.Commits = nil
	for _, c := range kept {
		short, _, _ := strings.Cut(c, " ")
		if slices.ContainsFunc(m.Commits, func(full string) bool { return strings.HasPrefix(full, short) }) {
			p.CommitCount--
		} else {
			p.Commits = append(p.Commits, c)
		}
	}
	return &p, nil
}

// Expect says whether an agent can come here, and builds its image if needed.
func (d *Daemon) Expect(ctx context.Context, name string, m luggage) (welcome, error) {
	r, err := d.arrival(ctx, name, m)
	if err != nil {
		return welcome{}, err
	}
	if old, err := d.inTheWay(ctx, name, m); err != nil || old != nil {
		return welcome{Old: old}, err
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
		return welcome{}, badf("its image %s did not build on %s; see: agentctl image log %s", recipe, d.node, d.label(recipe))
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
	old, replace := d.store.get(name)
	if p, err := d.inTheWay(ctx, name, m); err != nil {
		return err
	} else if p != nil {
		return badf("the old copy on %s has changed since you were asked; try again", d.node)
	}
	if err := d.box.room(ctx, r, id, !replace); err != nil {
		return err
	}
	python := func(part, script string, args ...string) error {
		return d.box.stream(ctx, r, id, part, true, nil, nil, append([]string{"python3", "-I", "-c", script}, args...)...)
	}
	// If the daemon stops half way, this is what the owner can purge.
	part := r
	part.Auth, part.Removed = "", true
	if replace {
		part = old // stays as it is until all of the new one is here
	}
	defer func() {
		if err == nil {
			return
		}
		ctx = context.Background() // for python as well
		var derr error
		if replace {
			derr = errors.Join(python(partHome, clearIncoming), python(partWork, clearIncoming))
		} else {
			derr = d.box.deleteHome(ctx, name)
			if d.cluster == nil {
				derr = errors.Join(derr, deleteTree(r.Dir))
			}
			if derr == nil {
				derr = d.store.drop(name)
			}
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
		if err := python(x.part, clearIncoming); err != nil { // left by an attempt that was cut short
			return err
		}
		if err := d.box.stream(ctx, r, id, x.part, true, p, nil, "sh", "-c", "mkdir "+incoming+" && exec tar -C "+incoming+" -xpf - --no-same-owner"); err != nil {
			return fmt.Errorf("unpacking it: %w", err)
		}
		got, err := d.amount(ctx, r, id, x.part, incoming)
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
	// All of it is here. Only now does what was there before go: an old copy, or
	// the files that a new volume gets from the image.
	for _, p := range []string{partHome, partWork} {
		if err := python(p, settle); err != nil {
			return fmt.Errorf("putting it in place: %w", err)
		}
	}
	if err := python(partHome, rehome, m.Dir, r.Dir); err != nil {
		return fmt.Errorf("fitting it to its new folder: %w", err)
	}
	return d.store.put(r)
}

// What arrives is first put in a folder of this name, next to what is there.
const incoming = ".agentctl-incoming"

const treeTools = `
import os, shutil, stat
new = "` + incoming + `"
def writable(p):
    if stat.S_ISDIR(os.lstat(p).st_mode):
        os.chmod(p, 0o700)
def delete(p):
    if not os.path.lexists(p):
        return
    if os.path.islink(p) or not os.path.isdir(p):
        return os.unlink(p)
    writable(p)
    for root, dirs, _ in os.walk(p):
        for d in dirs:
            writable(os.path.join(root, d))
    shutil.rmtree(p)
`

const clearIncoming = treeTools + `
delete(new)
`

const settle = treeTools + `
for n in os.listdir("."):
    if n != new:
        delete(n)
for n in os.listdir(new):
    p = os.path.join(new, n)
    mode = os.lstat(p).st_mode
    writable(p) # or a read-only folder could not change place
    os.rename(p, n)
    if stat.S_ISDIR(mode):
        os.chmod(n, stat.S_IMODE(mode))
delete(new)
`

// rehome tells the CLIs that the agent's folder has moved. Claude keeps conversations
// and the owner's trust under the folder's path. agy notes the folder in each
// conversation, and would run commands there. Codex is told by agent-run.
const rehome = `
import glob, json, os, re, sqlite3, sys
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

was, now = b"file://" + old.encode(), b"file://" + new.encode()
def number(b, i):
    n = shift = 0
    while True:
        n |= (b[i] & 127) << shift
        shift, i = shift + 7, i + 1
        if b[i - 1] < 128:
            return n, i
def packed(n):
    out = b""
    while n > 127:
        out, n = out + bytes([n & 127 | 128]), n >> 7
    return out + bytes([n])
def moved(b):
    """A protobuf message with the folder replaced, or b itself if it is not one."""
    out, i = b"", 0
    try:
        while i < len(b):
            tag, j = number(b, i)
            kind = tag & 7
            if kind == 2:
                n, k = number(b, j)
                i, v = k + n, b[k:k + n]
                if len(v) != n:
                    return b
                if v == was or v.startswith(was + b"/"):
                    v = now + v[len(was):]
                elif was in v:
                    v = moved(v)
                out += packed(tag) + packed(len(v)) + v
                continue
            if kind == 0:
                _, j = number(b, j)
            elif kind in (1, 5):
                j += 8 if kind == 1 else 4
            else:
                return b
            out, i = out + b[i:j], j
        return out if i == len(b) else b
    except IndexError:
        return b
for f in glob.glob("/home/agent/.gemini/antigravity-cli/conversations/*.db"):
    db = sqlite3.connect(f)
    for id, data in db.execute("select id, data from trajectory_metadata_blob").fetchall():
        to = moved(data)
        if to == data and was in data:
            sys.exit("agy keeps its folder in a way that agentctl does not know")
        db.execute("update trajectory_metadata_blob set data = ? where id = ?", (to, id))
    db.commit()
    db.close()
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

func (e dockerEngine) room(_ context.Context, r record, _ string, fresh bool) error {
	if !fresh {
		return nil
	}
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

func (c *cluster) room(ctx context.Context, r record, id string, fresh bool) error {
	if err := c.free(ctx, r.Name); err != nil {
		return err // someone else's, so nothing here may be cleaned up
	}
	var err error
	if fresh {
		err = deleteTree(c.staging(r.Name))
	}
	if err == nil {
		err = c.withTool(ctx, r, id)
	}
	if err == nil {
		_, err = c.inTool(ctx, r.Name, "", "mkdir", "-p", r.Dir)
	}
	if err != nil && fresh {
		if e := c.deleteHome(context.Background(), r.Name); e != nil {
			log.Printf("%s: %v", c.d.label(r.Name), e)
		}
	}
	return err
}
