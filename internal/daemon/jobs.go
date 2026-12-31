package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// A job is one piece of work: the agent is turned on, given a text, and turned off
// again when it is done. The daemon looks at each job once a second and keeps it in
// a file, so that jobs go on after a restart of the daemon.

const (
	jobHours   = 12               // how long a job may take, if not said
	readyLimit = 10 * time.Minute // from turning an agent on, without building its image
	settled    = 3                // seconds in one state before it counts as the end
)

type job struct {
	api.Job
	WasOn bool      `json:"was_on"` // then it stays on
	Fresh bool      `json:"fresh"`
	Woken bool      `json:"woken"` // turning it on was asked for
	Sent  bool      `json:"sent"`
	Boot  string    `json:"boot"` // which run of the container got the text
	Limit time.Time `json:"limit"`

	busy   bool      // a step is under way
	waited time.Time // since when it could have become ready
	word   string    // last activity
	since  time.Time // of that
}

func (j job) active() bool { return j.Ended.IsZero() }

type jobs struct {
	path string
	mu   sync.Mutex
	all  map[string]*job // the latest of each agent
}

func openJobs(home string) (*jobs, error) {
	s := &jobs{path: filepath.Join(home, "jobs.json"), all: map[string]*job{}}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	return s, json.Unmarshal(b, &s.all)
}

func (s *jobs) save() error { // the caller holds mu
	b, err := json.Marshal(s.all)
	if err != nil {
		return err
	}
	return writeFile(s.path, b)
}

// update changes an agent's job and saves it.
func (s *jobs) update(j *job, f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
	if err := s.save(); err != nil {
		log.Printf("keeping the list of jobs: %v", err)
	}
}

func (s *jobs) drop(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.all[name] != nil {
		delete(s.all, name)
		s.save()
	}
}

// running returns the state of an agent's job, or "" if it has none under way.
func (s *jobs) running(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j := s.all[name]; j != nil && j.active() {
		return j.State
	}
	return ""
}

// Job returns an agent's latest job.
func (d *Daemon) Job(name string) (api.Job, error) {
	if _, err := d.agent(name); err != nil {
		return api.Job{}, err
	}
	d.jobs.mu.Lock()
	defer d.jobs.mu.Unlock()
	if j := d.jobs.all[name]; j != nil {
		return j.Job, nil
	}
	return api.Job{}, badf("%s has had no job yet", name)
}

// StartJob accepts a job and returns at once.
func (d *Daemon) StartJob(name string, q api.JobRequest) (api.Job, error) {
	var none api.Job
	r, err := d.claudeOnly(name) // others do not report when they are done
	if err != nil {
		return none, err
	}
	hours := q.Hours
	if hours == 0 {
		hours = jobHours
	}
	switch {
	case typed(q.Text) == "":
		return none, badf("say what the job is")
	case len(q.Text) > maxInput:
		return none, badf("that text is too long")
	case !(hours > 0 && hours <= 24*7):
		return none, badf("a job can take up to 168 hours")
	}
	if r.On {
		if err := idle(r, d.activity(r)); err != nil {
			return none, err
		}
	}
	now := time.Now()
	j := &job{Job: api.Job{Text: q.Text, State: api.JobStarting, Started: now}, WasOn: r.On, Fresh: q.Fresh,
		Limit: now.Add(time.Duration(hours * float64(time.Hour)))}
	d.jobs.mu.Lock()
	defer d.jobs.mu.Unlock()
	was := d.jobs.all[name]
	if was != nil && was.active() {
		return none, badf("%s already has a job under way", name)
	}
	d.jobs.all[name] = j
	if err := d.jobs.save(); err != nil {
		d.jobs.all[name] = was
		if was == nil {
			delete(d.jobs.all, name)
		}
		return none, err
	}
	return j.Job, nil
}

func (d *Daemon) runJobs(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		d.jobs.mu.Lock()
		all := maps.Clone(d.jobs.all)
		for name, j := range all {
			if !j.active() || j.busy {
				delete(all, name)
				continue
			}
			j.busy = true
		}
		d.jobs.mu.Unlock()
		for name, j := range all {
			go func() {
				d.step(context.WithoutCancel(ctx), name, j)
				d.jobs.mu.Lock()
				j.busy = false
				d.jobs.mu.Unlock()
			}()
		}
	}
}

// step takes a job one step further, if it is time for that. Only one runs at a
// time for each job, and only it changes the job.
func (d *Daemon) step(ctx context.Context, name string, j *job) {
	r, err := d.agent(name)
	if err != nil {
		d.endJob(ctx, name, j, "", "the agent was moved or removed", true)
		return
	}
	switch now := time.Now(); {
	case j.Woken && r.Failed:
		d.endJob(ctx, name, j, "job", "the agent kept crashing", true)
		return
	case j.Woken && !r.On:
		d.endJob(ctx, name, j, "", "the agent was turned off", true)
		return
	case now.After(j.Limit):
		d.endJob(ctx, name, j, "job", fmt.Sprintf("it was not done after %s", j.Limit.Sub(j.Started).Round(time.Minute)), false)
		return
	}
	switch {
	case !j.Woken:
		if j.Fresh {
			if _, err := d.Switch(ctx, name, ""); err != nil {
				d.endJob(ctx, name, j, "job", "starting a new conversation: "+err.Error(), false)
				return
			}
		}
		if !j.WasOn {
			if err := d.SetState(ctx, name, "on"); err != nil {
				d.endJob(ctx, name, j, "job", "turning the agent on: "+err.Error(), false)
				return
			}
		}
		d.jobs.update(j, func() { j.Woken = true })
	case !j.Sent:
		d.hand(ctx, r, j)
	default:
		d.follow(ctx, r, j)
	}
}

// hand gives an agent the text once it is ready.
func (d *Daemon) hand(ctx context.Context, r record, j *job) {
	a, err := d.Get(ctx, r.Name)
	if err != nil {
		return // asked again in a second
	}
	if a.State == "image build failed" {
		d.endJob(ctx, r.Name, j, "job", "the agent's image did not build", false)
		return
	}
	if j.waited.IsZero() || a.State == "building image" {
		j.waited = time.Now()
	}
	word := d.activity(r)
	able := word == "ready" || j.WasOn && !j.Fresh && idle(r, word) == nil // else it may be from before the start
	if a.State != "running" || !able {
		if time.Since(j.waited) > readyLimit {
			d.endJob(ctx, r.Name, j, "job", "the agent did not become ready; look at its screen", false)
		}
		return
	}
	boot, err := d.boot(ctx, r.Name)
	if err != nil {
		return
	}
	// Noted first: after a crash of the daemon, it is better not to send than to
	// send twice.
	d.jobs.update(j, func() { j.Sent, j.Boot = true, boot })
	if _, err := d.Input(ctx, r.Name, api.InputRequest{Text: j.Text, Unattended: true}); err != nil {
		d.endJob(ctx, r.Name, j, "job", err.Error(), false)
		return
	}
	d.jobs.update(j, func() { j.State = api.JobWorking })
}

// boot tells one run of an agent's container from the next.
func (d *Daemon) boot(ctx context.Context, name string) (string, error) {
	s, err := d.box.exec(ctx, name, "", "sh", "-c", "cat /proc/sys/kernel/random/boot_id; hostname; cut -d' ' -f22 /proc/1/stat")
	return strings.Join(strings.Fields(s), " "), err
}

// follow waits for the end of the work.
func (d *Daemon) follow(ctx context.Context, r record, j *job) {
	word := d.activity(r)
	if word != j.word {
		j.word, j.since = word, time.Now()
	}
	state := api.JobWorking
	switch word {
	case "waiting", "unanswered":
		state = api.JobWaiting // it goes on once its owner answers
	case "":
		return // it is just starting again, or cannot be asked
	}
	if state != j.State {
		d.jobs.update(j, func() { j.State = state })
	}
	if state == api.JobWaiting || word == "working" || time.Since(j.since) < settled*time.Second {
		return
	}
	switch word {
	case "done":
		d.endJob(ctx, r.Name, j, "", "", false)
	case "error": // its owner has been told already
		d.endJob(ctx, r.Name, j, "", "an error ended its work", false)
	case "ready":
		boot, err := d.boot(ctx, r.Name)
		if err != nil {
			return
		}
		if boot != j.Boot {
			d.endJob(ctx, r.Name, j, "job", "the agent was started again before it was done", false)
		} else { // someone is there and pressed Escape
			d.endJob(ctx, r.Name, j, "", "someone interrupted it, so the agent was left on", true)
		}
	}
}

// endJob ends a job, which was done if there is no problem. It turns the agent off
// unless it was on before or is to be left as it is.
func (d *Daemon) endJob(ctx context.Context, name string, j *job, event, problem string, leave bool) {
	state, result := api.JobDone, ""
	if problem != "" {
		state = api.JobFailed
	}
	r, ok := d.store.get(name)
	if ok && j.Sent && j.word != "" {
		result = d.lastWords(ctx, r)
	}
	if !leave && !j.WasOn {
		if err := d.SetState(ctx, name, "off"); err != nil {
			log.Printf("%s: turning it off after its job: %v", d.label(name), err)
			problem = strings.TrimPrefix(problem+"; ", "; ") + "it could not be turned off: " + err.Error()
		}
	}
	d.jobs.update(j, func() { j.State, j.Note, j.Result, j.Ended = state, problem, result, time.Now() })
	if event != "" {
		d.notify.send(d, name, event)
	}
	log.Printf("%s: job %s %s", d.label(name), state, problem)
}

const lastMessage = `
import glob, json
out = ""
try:
    s = open("/home/agent/.agentctl/session").read().strip()[:36]
    for f in glob.glob("/home/agent/.claude/projects/*/" + glob.escape(s) + ".jsonl"):
        for line in open(f, errors="replace"):
            if '"assistant"' not in line:
                continue
            try:
                d = json.loads(line)
                if d["type"] != "assistant" or d.get("isSidechain"):
                    continue
                t = "\n".join(b["text"] for b in d["message"]["content"] if b["type"] == "text").strip()
                out = t or out
            except (ValueError, KeyError, TypeError):
                pass
except OSError:
    pass
print(json.dumps(out[:20000]))
`

// lastWords returns the last message of an agent's conversation, if it can.
func (d *Daemon) lastWords(ctx context.Context, r record) string {
	s, err := d.inVolume(ctx, r, false, lastMessage, "python3", "-I", "-")
	var out string
	if err == nil {
		err = json.Unmarshal([]byte(s), &out)
	}
	if err != nil {
		log.Printf("%s: reading what it said last: %v", d.label(r.Name), err)
		return ""
	}
	return strings.ToValidUTF8(typed(out), "")
}
