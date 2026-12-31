package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

const (
	buildLimit  = 30 * time.Minute
	buildLogMax = 64 << 10

	// Labels on built images. All start with the standard image's, so
	// labelImage must be set again.
	labelImage  = "agentctl.image"
	labelRecipe = "agentctl.recipe" // hash of the recipe
	labelBase   = "agentctl.base"   // ID of the standard image under it
)

// tail keeps the end of what is written to it.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if n := len(t.b) - buildLogMax; n > 0 {
		t.b = append(t.b[:0], t.b[n:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(t.b), "")
}

// build is one image being built, or how the last try ended.
type build struct {
	started time.Time
	done    chan struct{}
	log     tail
	err     error // these once done is closed
	ended   time.Time
}

func (b *build) running() bool {
	select {
	case <-b.done:
		return false
	default:
		return true
	}
}

type builder struct {
	d   *Daemon
	one *sync.Mutex // builds are heavy, so one at a time, also across clusters

	mu   sync.Mutex
	last map[string]*build
}

// tag is the image that a recipe makes.
func (d *Daemon) tag(name string) string { return d.cfg.Images + name + ":latest" }

// recipeOf is the opposite. It returns "" for images that have no recipe here.
func (d *Daemon) recipeOf(image string) string {
	n, ok := strings.CutPrefix(image, d.cfg.Images)
	n, ok2 := strings.CutSuffix(n, ":latest")
	if !ok || !ok2 || !recipeNameOK(n) {
		return ""
	}
	if _, ok := d.recipes.get(n); !ok {
		return ""
	}
	return n
}

// resolveImage turns the name of a recipe into its image.
func (d *Daemon) resolveImage(s string) string {
	if s == "" || s == "base" {
		return DefaultImage
	}
	if _, ok := d.recipes.get(s); ok {
		return d.tag(s)
	}
	return s
}

// imageName is how users know an image: by its recipe, if it has one.
func (d *Daemon) imageName(image string) string {
	if image == DefaultImage {
		return "base"
	}
	if n := d.recipeOf(image); n != "" {
		return n
	}
	return image
}

func (m *builder) get(name string) *build {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.last[name]
}

// progress says whether an image is being built, or its last build failed.
func (m *builder) progress(image string) (building, failed bool) {
	b := m.get(m.d.imageName(image))
	if b == nil {
		return false, false
	}
	if b.running() {
		return true, false
	}
	return false, b.err != nil
}

// start builds a recipe's image, or joins the build that is already running.
//
// For a cluster, "base" is also a name here, and images are sent to its registry.
func (m *builder) start(name string, force bool) *build {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b := m.last[name]; b != nil && b.running() {
		return b
	}
	b := &build{started: time.Now(), done: make(chan struct{})}
	m.last[name] = b
	go func() {
		m.one.Lock()
		b.err = m.run(name, force, b)
		m.one.Unlock()
		if b.err != nil {
			log.Printf("image %s: %v", name, b.err)
		}
		b.ended = time.Now()
		close(b.done)
		m.d.found.poke()
	}()
	return b
}

func (m *builder) run(name string, force bool, b *build) error {
	ctx, cancel := context.WithTimeout(context.Background(), buildLimit)
	defer cancel()
	c := m.d.cluster
	if c == nil {
		return m.make(ctx, name, b)
	}
	image := DefaultImage
	if name != "base" {
		image = m.d.tag(name)
		x, _ := m.d.recipes.get(name)
		is, err := inspectImages(ctx, image, DefaultImage)
		if err != nil {
			return err
		}
		if force || stale(is[image], is[DefaultImage], x.Hash) != "" {
			if err := m.make(ctx, name, b); err != nil {
				return err
			}
		}
	}
	id, err := m.d.imageID(ctx, image)
	if err != nil {
		return err
	}
	return c.publish(ctx, id, &b.log)
}

func (m *builder) make(ctx context.Context, name string, b *build) error {
	x, ok := m.d.recipes.get(name)
	if !ok {
		return badf("no image called %q", name)
	}
	base, err := m.d.imageID(ctx, DefaultImage)
	if err != nil {
		return err
	}
	tag := m.d.tag(name)
	fresh := strings.TrimSuffix(tag, "latest") + "new"
	// The recipe comes on standard input, so it cannot copy files from this host.
	p := exec.CommandContext(ctx, "docker", "build", "-t", fresh, "--label", labelImage+"="+name,
		"--label", labelRecipe+"="+x.Hash, "--label", labelBase+"="+base, "-")
	p.Env = append(p.Environ(), "BUILDKIT_PROGRESS=plain")
	p.Stdin, p.Stdout, p.Stderr = strings.NewReader(x.Text), &b.log, &b.log
	if err := p.Run(); err != nil {
		if ctx.Err() != nil {
			return badf("the build took over %d minutes", int(buildLimit.Minutes()))
		}
		return badf("the build failed; see: agentctl image log %s", name)
	}
	defer docker(ctx, "rmi", fresh) // only takes the name away once it has the other one
	got, err := docker(ctx, "image", "inspect", "-f", "{{.Config.User}} {{json .Config.Entrypoint}}", fresh)
	if err != nil {
		return err
	}
	if got = strings.TrimSpace(got); got != `agent ["tini","--"]` {
		return badf("the recipe must start with FROM %s, end with USER agent, and leave ENTRYPOINT alone", DefaultImage)
	}
	if _, err := docker(ctx, "tag", fresh, tag); err != nil {
		return err
	}
	// Delete images that newer ones replaced. Docker keeps those that agents use.
	docker(ctx, "image", "prune", "-f", "--filter", "label="+labelRecipe)
	return nil
}

type imageInfo struct {
	ID      string   `json:"Id"`
	Tags    []string `json:"RepoTags"`
	Created time.Time
	Size    int64
	Config  struct{ Labels map[string]string }
}

// inspectImages returns those of the images that exist, by name.
func inspectImages(ctx context.Context, names ...string) (map[string]imageInfo, error) {
	out, err := docker(ctx, append([]string{"image", "inspect"}, names...)...)
	if err != nil && !strings.Contains(err.Error(), "No such image") {
		return nil, err
	}
	var list []imageInfo
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("docker image inspect: %w", err)
	}
	found := map[string]imageInfo{}
	for _, i := range list {
		for _, t := range i.Tags {
			found[t] = i
		}
	}
	return found, nil
}

// stale says why an image needs building, or "".
func stale(i, base imageInfo, hash string) string {
	switch {
	case i.ID == "":
		return "not built"
	case i.Config.Labels[labelRecipe] != hash:
		return "recipe changed"
	case base.ID != "" && i.Config.Labels[labelBase] != base.ID:
		return "standard image is newer"
	}
	return ""
}

// needsBuild returns the recipe to build before an agent can start on this image,
// or "" if the image is up to date or not one of ours.
func (d *Daemon) needsBuild(ctx context.Context, image string) (string, error) {
	name := d.recipeOf(image)
	if name == "" && d.cluster == nil {
		return "", nil
	}
	is, err := inspectImages(ctx, image, DefaultImage)
	if err != nil {
		return "", err
	}
	if name != "" {
		if x, ok := d.recipes.get(name); ok && stale(is[image], is[DefaultImage], x.Hash) != "" {
			return name, nil
		}
	}
	if id := is[image].ID; id != "" && d.box.usable(id) != nil {
		return d.imageName(image), nil // it has to be sent to the registry
	}
	return "", nil
}

// buildFor builds an agent's image in the background and then starts or restarts
// the agent, on the older image if the new one does not build.
func (d *Daemon) buildFor(name, recipe string, restart bool) {
	b := d.builds.start(recipe, false)
	go func() {
		<-b.done
		defer d.lock(name)()
		r, err := d.agent(name)
		if err != nil || !r.On || d.imageName(r.Image) != recipe {
			return // turned off, removed or changed meanwhile
		}
		ctx := context.Background()
		if restart {
			if id, err := d.imageID(ctx, r.Image); err != nil || d.box.usable(id) != nil {
				return // no image at all, so leave the agent as it is
			}
			err = d.stop(ctx, name)
		}
		if r.Failed && err == nil {
			r.Failed = false
			err = d.store.put(r)
		}
		if err == nil {
			err = d.start(ctx, r)
		}
		if err != nil && b.err == nil {
			log.Printf("%s: %v", name, err)
		}
		d.found.poke()
	}()
}

// Images lists the standard image and those of the recipes, as they are here.
func (d *Daemon) Images(ctx context.Context) ([]api.Image, error) {
	names, tags := []string{"base"}, []string{DefaultImage}
	heads := map[string]recipeHead{}
	for _, h := range d.recipes.heads() {
		if h.Hash != "" {
			names, tags = append(names, h.Name), append(tags, d.tag(h.Name))
			heads[h.Name] = h
		}
	}
	is, err := inspectImages(ctx, tags...)
	if err != nil {
		return nil, err
	}
	var out []api.Image
	for n, name := range names {
		i := is[tags[n]]
		x := api.Image{Name: name, State: api.ImageReady, SizeMB: i.Size / 1e6, Agents: []string{}}
		if i.ID != "" {
			x.Built = &i.Created
		} else {
			x.State = api.ImageMissing
		}
		if name != "base" {
			if why := stale(i, is[DefaultImage], heads[name].Hash); why != "" && i.ID != "" {
				x.State, x.Note = api.ImageStale, why
			}
		}
		if b := d.builds.get(name); b != nil && b.running() {
			x.State, x.Note = api.ImageBuilding, ""
		} else if b != nil && b.err != nil && (x.State != api.ImageReady || d.cluster != nil) {
			x.Failed, x.Note = true, b.err.Error()
		}
		for _, r := range d.store.all() {
			if r.Image == tags[n] {
				x.Agents = append(x.Agents, r.Name)
			}
		}
		slices.Sort(x.Agents)
		out = append(out, x)
	}
	return out, nil
}

// BuildImage starts a build unless the image is up to date. It does not wait.
func (d *Daemon) BuildImage(ctx context.Context, name string, force bool) (api.BuildReply, error) {
	if name == "base" && d.cluster == nil {
		return api.BuildReply{}, badf("build the standard image on its own host with: agentctl image update")
	}
	image := DefaultImage
	if name != "base" {
		if _, err := d.Recipe(name); err != nil {
			return api.BuildReply{}, err
		}
		image = d.tag(name)
	}
	need, err := d.needsBuild(ctx, image)
	if err != nil || need == "" && !force {
		return api.BuildReply{}, err
	}
	d.builds.start(name, force)
	return api.BuildReply{Started: true}, nil
}

func (d *Daemon) BuildLog(name string) (string, error) {
	b := d.builds.get(name)
	if b == nil {
		return "", badf("%s has not been built since the daemon started", name)
	}
	return b.log.String(), nil
}

// RemoveImage deletes a recipe on all linked hosts, and its image.
func (d *Daemon) RemoveImage(name string) error {
	var users []string
	for _, h := range d.All(context.Background()) {
		for _, a := range h.Agents {
			if a.Image == name {
				users = append(users, h.Name+"/"+a.Name)
			}
		}
	}
	if len(users) > 0 {
		return badf("%s is used by %s", name, strings.Join(users, ", "))
	}
	if err := d.recipes.remove(name); err != nil {
		return err
	}
	d.dropImage(name)
	d.links.poke()
	return nil
}

func (d *Daemon) dropImage(name string) {
	// Forced, since an agent that is off, or not restarted since it got another
	// image, still has a container made from this one. A running one is not
	// disturbed: Docker then only takes the name away.
	if _, err := docker(context.Background(), "rmi", "-f", d.tag(name)); err != nil && !strings.Contains(err.Error(), "No such image") {
		log.Printf("deleting image %s: %v", name, err)
	}
}

// SetImage chooses the image an agent has from its next restart.
func (d *Daemon) SetImage(name, image string) error {
	defer d.lock(name)()
	r, err := d.agent(name)
	if err != nil {
		return err
	}
	if _, ok := d.recipes.get(image); !ok && image != "base" {
		return badf("no image called %q; see: agentctl image ls", image)
	}
	r.Image = d.resolveImage(image)
	return d.store.put(r)
}

// fetchRecipes brings in recipes that a linked host has a newer copy of.
func (l *links) fetchRecipes(ctx context.Context, h linkedHost, heads []recipeHead) {
	for _, name := range l.d.recipes.wanted(heads[:min(len(heads), maxRecipes)]) {
		tctx, cancel := context.WithTimeout(ctx, checkTimeout)
		code, b, err := l.send(tctx, h, "GET", "/v1/peer/recipes/"+name, nil)
		cancel()
		var x recipe
		if err == nil && code != 200 {
			err = fmt.Errorf("it replied %d", code)
		}
		if err == nil {
			err = json.NewDecoder(bytes.NewReader(b)).Decode(&x)
		}
		if err == nil && x.Name != name {
			err = errors.New("it sent another one")
		}
		if err == nil {
			err = l.d.recipes.adopt(x)
		}
		if err != nil {
			log.Printf("recipe %s from %s: %v", name, h.Name, err)
		}
	}
}
