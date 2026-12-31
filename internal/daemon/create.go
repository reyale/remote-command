package daemon

import (
	"context"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

const (
	repoDepth = 4 // folders below the home folder
	maxRepos  = 300
)

// Repos lists the git repositories in the owner's home folder, the latest used
// first, leaving out hidden folders and the agents' own clones.
func (d *Daemon) Repos() []string {
	type found struct {
		path string
		used time.Time
	}
	var all []found
	root := d.cfg.Repos
	if root == "" {
		return []string{}
	}
	end := time.Now().Add(3 * time.Second)
	filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if time.Now().After(end) || len(all) >= maxRepos {
			return fs.SkipAll
		}
		if err != nil || !e.IsDir() {
			return nil // unreadable folders are skipped; links are not followed
		}
		if p != root && strings.HasPrefix(e.Name(), ".") || e.Name() == "node_modules" || p == d.cfg.CloneDir {
			return fs.SkipDir
		}
		if fi, err := os.Lstat(filepath.Join(p, ".git")); err == nil && fi.IsDir() {
			all = append(all, found{p, fi.ModTime()})
			return fs.SkipDir
		}
		if rel, _ := filepath.Rel(root, p); strings.Count(rel, string(filepath.Separator)) >= repoDepth-1 {
			return fs.SkipDir
		}
		return nil
	})
	sort.SliceStable(all, func(i, j int) bool { return all[i].used.After(all[j].used) })
	out := []string{}
	for _, f := range all {
		if d.cluster != nil && read(f.path, ".git/config") != "" && !strings.Contains(read(f.path, ".git/config"), `[remote "origin"]`) {
			continue // a cluster clones from there
		}
		out = append(out, f.path)
	}
	return out
}

var scpRepo = regexp.MustCompile(`^[A-Za-z0-9_][\w.-]*@[A-Za-z0-9][\w.-]*:[^\s:-][^\s]*$`)

// Create adds an agent from the website. It can do less than the command line:
// it only clones, and only a listed repository or one at an ordinary address, so
// that the website's password does not open other folders on this host.
func (d *Daemon) Create(ctx context.Context, name string, q api.CreateRequest) (api.Agent, error) {
	if q.Type == "agy" {
		return api.Agent{}, badf("agy asks questions while signing in, so add it with: agentctl add")
	}
	if _, ok := d.recipes.get(q.Image); !ok && q.Image != "" && q.Image != "base" {
		return api.Agent{}, badf("no image called %q", q.Image)
	}
	u, err := url.Parse(q.Repo)
	remote := err == nil && (u.Scheme == "https" || u.Scheme == "ssh") && u.Host != "" && !strings.HasPrefix(u.Host, "-")
	if !remote && !scpRepo.MatchString(q.Repo) && !slices.Contains(d.Repos(), q.Repo) {
		return api.Agent{}, badf("choose a repository from the list, or give an address that starts with https:// or git@")
	}
	if err := d.Add(ctx, api.AddRequest{Name: name, Type: q.Type, Repo: q.Repo, Image: q.Image}); err != nil {
		return api.Agent{}, err
	}
	return d.Get(ctx, name)
}

// ---- Signing in without a terminal

const signInLimit = 15 * time.Minute

// signInJob is a sign-in under way, or how the last one ended.
type signInJob struct {
	auth    string
	state   string // "working", "done" or "failed"
	message string
	cancel  context.CancelFunc
}

func (d *Daemon) job(name string) (signInJob, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	j := d.signIns[name]
	if j == nil {
		return signInJob{}, false
	}
	return *j, true
}

// runs the setup in a terminal that nobody is attached to, wide enough for the
// sign-in link to stay on one line.
//
// It records the exit code itself: tmux does not know it if the setup ends at once.
const signInScript = `end=$(mktemp -u)
tmux -f /opt/agentctl/tmux.conf new-session -d -s main -x 1000 -y 50 "agent-setup; echo \$? > $end.new; mv $end.new $end" || exit 1
until [[ -e $end ]]; do
  tmux has-session -t main || exit 1
  sleep 0.5
done
code=$(cat "$end")
[[ $code == 0 ]] || tmux capture-pane -p -t main
exit "$code"`

// SignIn starts signing an agent in, and turns the agent on once that is done.
// The caller has agreed to trust the repository.
func (d *Daemon) SignIn(ctx context.Context, name string, q api.SignInRequest) error {
	if !q.Trust {
		return badf("signing in needs your agreement to trust the repository")
	}
	key := strings.TrimSpace(q.Key)
	if q.Auth == api.AuthAPIKey && (key == "" || len(key) > 500 || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' })) {
		return badf("that is not an API key")
	}
	r, err := d.agent(name)
	if err != nil {
		return err
	}
	if r.Type == "agy" {
		return badf("agy asks questions while signing in; run: agentctl setup %s", name)
	}
	if _, err := d.setupCheck(ctx, name, q.Auth); err != nil {
		return err
	}
	recipe, err := d.needsBuild(ctx, r.Image)
	if err != nil {
		return err
	}
	jctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), signInLimit+buildLimit)
	j := &signInJob{auth: q.Auth, state: "working", cancel: cancel}
	d.mu.Lock()
	if old := d.signIns[name]; old != nil && old.state == "working" {
		d.mu.Unlock()
		cancel()
		return badf("%s is already being signed in", name)
	}
	d.signIns[name] = j
	d.mu.Unlock()
	go func() {
		defer cancel()
		cmd := []string{"agent-setup"}
		if q.Auth == api.AuthAccount {
			cmd = []string{"bash", "-c", signInScript}
		}
		if recipe != "" {
			b := d.builds.start(recipe, false)
			select {
			case <-b.done: // if it failed, an older image may still do
			case <-jctx.Done():
			}
		}
		jctx, stop := context.WithTimeout(jctx, signInLimit)
		defer stop()
		var out string
		r, err := d.setupCheck(jctx, name, q.Auth)
		id := ""
		if err == nil {
			id, err = d.imageID(jctx, r.Image)
		}
		if err == nil {
			out, err = d.box.setup(jctx, r, q.Auth, id, key+"\n", cmd...)
		}
		if jctx.Err() != nil {
			d.box.setupStop(name) // ending the command does not end the container
			err = errors.New("it was cancelled or took too long")
		} else if err != nil {
			if s := saidLast(out); s != "" {
				err = errors.New(s)
			}
		}
		if err == nil {
			err = d.SetAuth(name, q.Auth)
		}
		if err == nil {
			err = d.SetState(context.WithoutCancel(ctx), name, "on")
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		j.state = "done"
		if err != nil {
			j.state, j.message = "failed", err.Error()
		}
	}()
	return nil
}

var signInURL = regexp.MustCompile(`https://(claude\.ai|claude\.com|platform\.claude\.com|console\.anthropic\.com)/[!-~]+`)

// saidLast is the last line of a sign-in's screen that says something new.
func saidLast(screen string) string {
	lines := strings.Split(strings.TrimSpace(screen), "\n")
	for _, l := range slices.Backward(lines) {
		l = plain(strings.TrimSpace(l))
		// The prompt's line can hold a code, which must not go anywhere.
		if l == "" || strings.HasPrefix(l, "Paste code") || strings.HasPrefix(l, "Pane is dead") {
			continue
		}
		if strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "If the browser") || strings.HasPrefix(l, "Opening browser") {
			return ""
		}
		return l[:min(len(l), 300)]
	}
	return ""
}

// SignInStatus says how a sign-in is going, with the link to open.
func (d *Daemon) SignInStatus(ctx context.Context, name string) (api.SignInStatus, error) {
	if _, err := d.agent(name); err != nil {
		return api.SignInStatus{}, err
	}
	j, ok := d.job(name)
	if !ok {
		return api.SignInStatus{State: "none"}, nil
	}
	out := api.SignInStatus{State: j.state, Message: j.message}
	r, _ := d.agent(name)
	if building, _ := d.builds.progress(r.Image); j.state == "working" && building {
		out.Message = "Building its image first. This can take some minutes."
	} else if j.state == "working" && j.auth == api.AuthAccount {
		// It fails while the container is starting or ending, which is fine.
		if s, err := d.box.setupExec(ctx, name, "", "tmux", "capture-pane", "-p", "-t", "main"); err == nil {
			out.URL, out.Message = signInURL.FindString(s), saidLast(s)
		}
	}
	return out, nil
}

var signInCode = regexp.MustCompile(`^[A-Za-z0-9_#.~=+/-]+$`)

// SignInCode passes on the code that the sign-in page showed.
func (d *Daemon) SignInCode(ctx context.Context, name, code string) error {
	if j, ok := d.job(name); !ok || j.state != "working" || j.auth != api.AuthAccount {
		return badf("%s is not being signed in; start again", name)
	}
	if code = strings.TrimSpace(code); len(code) > 4000 || !signInCode.MatchString(code) {
		return badf("that does not look like the code from the sign-in page")
	}
	_, err := d.box.setupExec(ctx, name, code, "sh", "-c",
		"tmux load-buffer -b code - && tmux paste-buffer -p -d -b code -t main && sleep 0.3 && exec tmux send-keys -t main Enter")
	return err
}

func (d *Daemon) SignInCancel(name string) {
	if j, ok := d.job(name); ok {
		j.cancel()
	}
}
