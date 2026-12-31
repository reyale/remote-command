package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// Run serves the API on a Unix socket until ctx ends. Agents keep running.
func Run(ctx context.Context, cfg Config) error {
	if err := os.MkdirAll(cfg.Home, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(cfg.Home, 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(cfg.Home, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errRunning
	}
	morePath()
	d, err := New(cfg)
	if err != nil {
		return err
	}
	// The lock is ours, so a leftover socket belongs to a dead daemon.
	sock := api.Socket(cfg.Home)
	if err := os.Remove(sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		return err
	}
	srv := &http.Server{Handler: d.localHandler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		// Docker may still be starting after a boot, so keep trying.
		for d.reconcile(ctx) != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
		d.watch(ctx)
	}()
	go d.watchActivity(ctx)
	go d.runJobs(ctx)
	go d.runMessages(ctx)
	go d.notify.run(ctx)
	go d.sampler.run(ctx)
	d.clusters.run(ctx)
	// A website problem, such as a busy port, must not stop agent management.
	if err := d.web.start(); err != nil {
		log.Printf("the website did not start: %v", err)
	}
	defer d.web.stop()
	announcing := make(chan struct{})
	go func() {
		defer close(announcing)
		var both sync.WaitGroup
		both.Go(func() { d.found.run(ctx) })
		both.Go(func() { d.links.run(ctx) })
		both.Wait()
	}()
	defer func() { <-announcing }() // so the goodbye goes out
	go func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		srv.Shutdown(stop)
	}()
	log.Printf("agentctl daemon ready on %s", sock)
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		code := http.StatusInternalServerError
		var ue userError
		if errors.As(err, &ue) {
			code = http.StatusBadRequest
		}
		w.WriteHeader(code)
		v = api.Error{Message: err.Error()}
	} else if v == nil {
		v = struct{}{}
	}
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("sending a reply: %v", err)
	}
}

func decode[T any](r *http.Request) (T, error) {
	var v T
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, badf("bad request: %v", err)
	}
	return v, nil
}

// localHandler is what the Unix socket serves: the API plus website settings.
func (d *Daemon) localHandler() http.Handler {
	m := http.NewServeMux()
	m.Handle("/", d.clusterHandler())
	m.HandleFunc("POST /v1/link", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.links.code()
		reply(w, v, err)
	})
	m.HandleFunc("POST /v1/join", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.JoinRequest](r)
		name := ""
		if err == nil {
			name, err = d.links.join(r.Context(), q.Code)
		}
		reply(w, name, err)
	})
	m.HandleFunc("POST /v1/leave", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, d.links.leave(context.WithoutCancel(r.Context())))
	})
	m.HandleFunc("POST /v1/new-key", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, d.links.newKey())
	})
	m.HandleFunc("DELETE /v1/nodes/{node}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, d.links.forget(r.PathValue("node")))
	})
	m.HandleFunc("PUT /v1/notify", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.NotifySettings](r)
		if err == nil {
			err = d.notify.set(q)
		}
		reply(w, d.notify.settings(), err)
	})
	m.HandleFunc("GET /v1/clusters", func(w http.ResponseWriter, r *http.Request) {
		out := []api.Cluster{}
		for _, x := range d.clusters.list() {
			out = append(out, x.cluster.about())
		}
		reply(w, out, nil)
	})
	m.HandleFunc("POST /v1/clusters", func(w http.ResponseWriter, r *http.Request) {
		var v api.Cluster
		q, err := decode[api.ClusterRequest](r)
		if err == nil {
			v, err = d.clusters.add(r.Context(), q)
		}
		reply(w, v, err)
	})
	m.HandleFunc("DELETE /v1/clusters/{cluster}", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.clusters.drop(r.PathValue("cluster"))
		reply(w, v, err)
	})
	m.HandleFunc("GET /v1/tokens", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.tokens.list(), nil)
	})
	m.HandleFunc("POST /v1/tokens", func(w http.ResponseWriter, r *http.Request) {
		var v api.NewToken
		q, err := decode[api.TokenRequest](r)
		if err == nil {
			v, err = d.tokens.add(q.Name)
		}
		reply(w, v, err)
	})
	m.HandleFunc("DELETE /v1/tokens/{name}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, d.tokens.remove(r.PathValue("name")))
	})
	m.HandleFunc("GET /v1/web", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.web.Status(), nil)
	})
	m.HandleFunc("PUT /v1/web/password", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.PasswordRequest](r)
		if err == nil {
			err = d.web.SetPassword(q.Password)
		}
		reply(w, d.web.Status(), err)
	})
	m.HandleFunc("DELETE /v1/web", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, d.web.Off())
	})
	return oldPaths(m)
}

// Handler is the REST API for this host's own agents. Changes run to completion even if the client goes
// away, so pressing Ctrl-C cannot leave an agent half changed.
func (d *Daemon) Handler() http.Handler {
	m := http.NewServeMux()
	name := func(r *http.Request) string { return r.PathValue("name") }
	bg := func(r *http.Request) context.Context { return context.WithoutCancel(r.Context()) }

	m.HandleFunc("GET /v1/agents", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.List(r.Context())
		reply(w, v, err)
	})
	m.HandleFunc("POST /v1/agents", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.AddRequest](r)
		if err == nil {
			err = d.Add(bg(r), q)
		}
		reply(w, nil, err)
	})
	m.HandleFunc("GET /v1/agents/{name}", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.Get(r.Context(), name(r))
		reply(w, v, err)
	})
	m.HandleFunc("DELETE /v1/agents/{name}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, d.Remove(bg(r), name(r)))
	})
	m.HandleFunc("PUT /v1/agents/{name}/state", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.StateRequest](r)
		if err == nil {
			err = d.SetState(bg(r), name(r), q.State)
		}
		reply(w, nil, err)
	})
	m.HandleFunc("POST /v1/agents/{name}/restart", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, d.Restart(bg(r), name(r)))
	})
	m.HandleFunc("PUT /v1/agents/{name}/limits", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.LimitsRequest](r)
		if err == nil {
			err = d.SetLimits(bg(r), name(r), q)
		}
		reply(w, nil, err)
	})
	m.HandleFunc("GET /v1/agents/{name}/attach", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.Attach(r.Context(), name(r))
		reply(w, v, err)
	})
	m.HandleFunc("POST /v1/agents/{name}/terminal", func(w http.ResponseWriter, r *http.Request) {
		d.serveTerminal(w, r, name(r))
	})
	m.HandleFunc("GET /v1/agents/{name}/setup", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.SetupCommand(r.Context(), name(r), r.URL.Query().Get("auth"))
		reply(w, v, err)
	})
	m.HandleFunc("PUT /v1/agents/{name}/auth", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.AuthRequest](r)
		if err == nil {
			err = d.SetAuth(name(r), q.Auth)
		}
		reply(w, nil, err)
	})
	m.HandleFunc("GET /v1/agents/{name}/move", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.MoveStatus(name(r))
		reply(w, v, err)
	})
	m.HandleFunc("POST /v1/agents/{name}/move", func(w http.ResponseWriter, r *http.Request) {
		var v api.MoveReply
		q, err := decode[api.MoveRequest](r)
		if err == nil {
			v, err = d.Move(bg(r), name(r), q)
		}
		reply(w, v, err)
	})
	m.HandleFunc("POST /v1/agents/{name}/expect", func(w http.ResponseWriter, r *http.Request) {
		var v welcome
		q, err := decode[luggage](r)
		if err == nil {
			v, err = d.Expect(bg(r), name(r), q)
		}
		reply(w, v, err)
	})
	m.HandleFunc("POST /v1/agents/{name}/receive", func(w http.ResponseWriter, r *http.Request) {
		// The usual limits are far too short for this.
		c, end := http.NewResponseController(w), time.Now().Add(moveLimit)
		c.SetReadDeadline(end)
		c.SetWriteDeadline(end)
		reply(w, nil, d.Receive(r.Context(), name(r), r.Header.Get("Content-Type"), r.Body))
	})
	m.HandleFunc("POST /v1/agents/{name}/input", func(w http.ResponseWriter, r *http.Request) {
		var v api.InputReply
		q, err := decode[api.InputRequest](r)
		if err == nil {
			v, err = d.Input(bg(r), name(r), q)
		}
		reply(w, v, err)
	})
	m.HandleFunc("POST /v1/agents/{name}/message", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.Message](r)
		if err == nil {
			err = d.Deliver(r.Context(), name(r), q)
		}
		reply(w, nil, err)
	})
	m.HandleFunc("GET /v1/agents/{name}/job", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.Job(name(r))
		reply(w, v, err)
	})
	m.HandleFunc("POST /v1/agents/{name}/job", func(w http.ResponseWriter, r *http.Request) {
		var v api.Job
		q, err := decode[api.JobRequest](r)
		if err == nil {
			v, err = d.StartJob(name(r), q)
		}
		reply(w, v, err)
	})
	image := func(r *http.Request) string { return r.PathValue("image") }
	m.HandleFunc("GET /v1/images", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.Images(r.Context())
		reply(w, v, err)
	})
	m.HandleFunc("GET /v1/images/{image}", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.Recipe(image(r))
		reply(w, v, err)
	})
	m.HandleFunc("PUT /v1/images/{image}", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.RecipeRequest](r)
		if err == nil {
			err = d.recipes.edit(image(r), q.Text, q.Was)
		}
		if err == nil {
			d.links.poke()
		}
		reply(w, nil, err)
	})
	m.HandleFunc("DELETE /v1/images/{image}", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, d.RemoveImage(image(r)))
	})
	m.HandleFunc("POST /v1/images/{image}/build", func(w http.ResponseWriter, r *http.Request) {
		var v api.BuildReply
		q, err := decode[api.BuildRequest](r)
		if err == nil {
			v, err = d.BuildImage(r.Context(), image(r), q.Force)
		}
		reply(w, v, err)
	})
	m.HandleFunc("GET /v1/images/{image}/log", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.BuildLog(image(r))
		reply(w, v, err)
	})
	m.HandleFunc("PUT /v1/agents/{name}/image", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.ImageRequest](r)
		if err == nil {
			err = d.SetImage(name(r), q.Image)
		}
		reply(w, nil, err)
	})
	m.HandleFunc("GET /v1/agents/{name}/git", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.GitCommand(bg(r), name(r))
		reply(w, v, err)
	})
	m.HandleFunc("GET /v1/origin", func(w http.ResponseWriter, r *http.Request) {
		var v api.Origin
		repo, err := r.URL.Query().Get("repo"), error(nil)
		if slices.Contains(d.Repos(), repo) {
			v, err = d.Origin(r.Context(), repo)
		} else {
			err = badf("choose a repository from the list")
		}
		reply(w, v, err)
	})
	m.HandleFunc("GET /v1/repos", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.Repos(), nil)
	})
	m.HandleFunc("POST /v1/agents/{name}/create", func(w http.ResponseWriter, r *http.Request) {
		var v api.Agent
		q, err := decode[api.CreateRequest](r)
		if err == nil {
			v, err = d.Create(bg(r), name(r), q)
		}
		reply(w, v, err)
	})
	m.HandleFunc("GET /v1/agents/{name}/signin", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.SignInStatus(r.Context(), name(r))
		reply(w, v, err)
	})
	m.HandleFunc("POST /v1/agents/{name}/signin", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.SignInRequest](r)
		if err == nil {
			err = d.SignIn(bg(r), name(r), q)
		}
		reply(w, nil, err)
	})
	m.HandleFunc("DELETE /v1/agents/{name}/signin", func(w http.ResponseWriter, r *http.Request) {
		d.SignInCancel(name(r))
		reply(w, nil, nil)
	})
	m.HandleFunc("POST /v1/agents/{name}/signin/code", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.SignInCode](r)
		if err == nil {
			err = d.SignInCode(bg(r), name(r), q.Code)
		}
		reply(w, nil, err)
	})
	m.HandleFunc("GET /v1/agents/{name}/logs", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.Logs(r.Context(), name(r))
		reply(w, v, err)
	})
	m.HandleFunc("GET /v1/agents/{name}/sessions", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.Sessions(r.Context(), name(r))
		reply(w, v, err)
	})
	m.HandleFunc("PUT /v1/agents/{name}/session", func(w http.ResponseWriter, r *http.Request) {
		var v api.Session
		q, err := decode[api.SessionRequest](r)
		if err == nil {
			v, err = d.Switch(bg(r), name(r), q.ID)
		}
		reply(w, v, err)
	})
	m.HandleFunc("GET /v1/agents/{name}/purge", func(w http.ResponseWriter, r *http.Request) {
		v, err := d.Doomed(r.Context(), name(r))
		reply(w, v, err)
	})
	m.HandleFunc("POST /v1/agents/{name}/purge", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.PurgeRequest](r)
		if err == nil {
			err = d.Purge(bg(r), name(r), q.Check)
		}
		reply(w, nil, err)
	})
	m.HandleFunc("GET /v1/notify", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.notify.settings(), nil)
	})
	m.HandleFunc("POST /v1/notify/on", func(w http.ResponseWriter, r *http.Request) {
		var err error
		if d.notify.target().URL == "" {
			err = d.notify.set(api.NotifySettings{URL: "https://ntfy.sh"})
		}
		reply(w, d.notify.settings(), err)
	})
	m.HandleFunc("PUT /v1/notify/skip", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.NotifySkip](r)
		if err == nil {
			err = d.notify.skip(q.Skip)
		}
		reply(w, d.notify.settings(), err)
	})
	m.HandleFunc("GET /v1/work", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.Work(), nil)
	})
	m.HandleFunc("GET /v1/events", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.notify.recent(), nil)
	})
	m.HandleFunc("POST /v1/notify/test", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, d.notify.test(r.Context()))
	})
	m.HandleFunc("GET /v1/doctor", func(w http.ResponseWriter, r *http.Request) {
		reply(w, d.Doctor(r.Context()), nil)
	})
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		reply(w, nil, badf("no such API call: %s %s", r.Method, fmt.Sprintf("%.100s", r.URL.Path)))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.ServeHTTP(w, r)
		if r.Method != "GET" {
			d.found.poke()
		}
	})
}
