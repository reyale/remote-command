package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// Agents send each other messages with the agent-msg command in their containers.
// It leaves calls in the folder that it shares with the daemon, which looks there
// once a second. A message goes straight into the mailbox in the other agent's home,
// or fails: nothing is held or tried again. Once that agent is idle, one line typed
// into its terminal tells it that there is a message, but not what it says, since
// what is typed counts as said by the owner.

const (
	maxMessage   = 100_000
	messagesHour = 60 // so that two agents cannot keep each other busy all night
	msgTool      = "/usr/local/bin/agent-msg"
)

type mail struct {
	mu   sync.Mutex
	busy map[string]bool        // agents whose calls or notices are being seen to
	due  map[string]time.Time   // when to look for new messages again; at once if missing
	sent map[string][]time.Time // in the last hour
}

type msgCall struct {
	ID   string `json:"id"`
	Op   string `json:"op"`
	To   string `json:"to"`
	Re   string `json:"re"`
	Text string `json:"text"`
}

type msgAnswer struct {
	Text  string `json:"text,omitempty"`
	Error string `json:"error,omitempty"`
}

func (d *Daemon) runMessages(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		for _, r := range d.store.all() {
			if !r.On || r.Moving || r.Removed || r.Type != "claude" {
				continue
			}
			if d.calls(r.Name) {
				d.see("calls "+r.Name, func() { d.answerCalls(context.WithoutCancel(ctx), r) })
			}
			word := d.activity(r)
			d.mail.mu.Lock()
			if word == "" { // it starts, maybe with messages from before
				delete(d.mail.due, r.Name)
			}
			due := time.Now().After(d.mail.due[r.Name])
			d.mail.mu.Unlock()
			if due && idle(r, word) == nil && d.jobs.running(r.Name) == "" {
				d.see("tell "+r.Name, func() { d.tell(context.WithoutCancel(ctx), r) })
			}
		}
	}
}

// see runs f in the background, unless the last one with this key still runs.
func (d *Daemon) see(key string, f func()) {
	m := &d.mail
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy[key] {
		return
	}
	if m.busy == nil {
		m.busy = map[string]bool{}
	}
	m.busy[key] = true
	go func() {
		f()
		m.mu.Lock()
		delete(m.busy, key)
		m.mu.Unlock()
	}()
}

// calls tells whether an agent has left any. The agent controls this folder: do
// not follow a link out of it or wait on a pipe.
func (d *Daemon) calls(name string) bool {
	root, err := os.OpenRoot(d.activityDir(name))
	if err != nil {
		return false
	}
	defer root.Close()
	f, err := root.OpenFile("out", os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	some, _ := f.Readdirnames(1)
	return len(some) > 0
}

func (d *Daemon) answerCalls(ctx context.Context, r record) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := d.box.exec(ctx, r.Name, "", msgTool, "--take")
	var qs []msgCall
	if err == nil {
		err = json.Unmarshal([]byte(out), &qs)
	}
	if err != nil || len(qs) == 0 {
		return
	}
	answers := map[string]msgAnswer{}
	for _, q := range qs {
		var a msgAnswer
		switch q.Op {
		case "list":
			a.Text = d.addressBook(ctx, r)
		case "send":
			if err := d.sendMessage(ctx, r, q); err != nil {
				a.Error = err.Error()
			}
		default:
			a.Error = "agentctl on this host does not know this command"
		}
		answers[q.ID] = a
	}
	b, _ := json.Marshal(answers)
	if _, err := d.box.exec(ctx, r.Name, string(b), msgTool, "--answer"); err != nil {
		log.Printf("%s: answering its calls: %v", d.label(r.Name), err)
	}
}

func (d *Daemon) address(name string) string { return d.host + "/" + name }

func (d *Daemon) addressBook(ctx context.Context, r record) string {
	var b strings.Builder
	for _, h := range d.links.d.All(ctx) {
		for _, a := range h.Agents {
			at := h.Name + "/" + a.Name
			what := a.State
			if a.State == "running" && a.Activity != "" {
				what = strings.ReplaceAll(a.Activity, "for you", "for its user")
			}
			switch {
			case at == d.address(r.Name):
				what = "this is you"
			case !h.Self && h.Status != "online":
				what = "its host is " + h.Status
			case a.Type != "claude":
				what = "cannot get messages"
			}
			fmt.Fprintf(&b, "%s\t%s agent\tfolder %s\t%s\n", at, a.Type, a.Dir[strings.LastIndex(a.Dir, "/")+1:], what)
		}
	}
	return strings.TrimSpace(b.String())
}

// addressee finds an agent by HOST/NAME, or by its name if there is only one.
func (d *Daemon) addressee(ctx context.Context, to string) (api.HostAgents, api.Agent, error) {
	place, name, full := strings.Cut(to, "/")
	if !full {
		place, name = "", to
	}
	var host api.HostAgents
	var agent api.Agent
	found := 0
	for _, h := range d.links.d.All(ctx) {
		for _, a := range h.Agents {
			if a.Name == name && (place == "" || place == h.Name) {
				host, agent = h, a
				found++
			}
		}
	}
	switch {
	case found == 0:
		return host, agent, badf("there is no agent %q; see agent-msg list", to)
	case found > 1:
		return host, agent, badf("there are several agents called %q; see agent-msg list", to)
	}
	return host, agent, nil
}

func (d *Daemon) sendMessage(ctx context.Context, r record, q msgCall) error {
	h, a, err := d.addressee(ctx, q.To)
	if err != nil {
		return err
	}
	to := h.Name + "/" + a.Name
	m := api.Message{ID: q.ID, From: d.address(r.Name), Re: q.Re, Sent: time.Now().Round(time.Second), Text: q.Text}
	switch {
	case to == m.From:
		return badf("%s is you", to)
	case !h.Self && h.Status != "online":
		return badf("%s is %s", h.Name, h.Status)
	case a.State != "running": // it may have changed, so its own host checks again
		return badf("%s is %s", to, a.State)
	}
	if err := checkMail(m); err != nil {
		return err
	}
	if !d.mail.may(d.address(r.Name), time.Now()) {
		return badf("you have sent %d messages in the last hour, which is the limit", messagesHour)
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	// The same way as a call from the command line, which knows every kind of host.
	path := "/v1/hosts/" + url.PathEscape(h.ID) + "/agents/" + url.PathEscape(a.Name) + "/message"
	hq, err := http.NewRequestWithContext(ctx, "POST", path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	w := &kept{code: http.StatusOK, header: http.Header{}}
	d.links.d.clusterHandler().ServeHTTP(w, hq)
	if w.code == http.StatusNotFound || w.code == http.StatusMethodNotAllowed {
		return badf("%s has an older agentctl that cannot take messages", h.Name)
	}
	if w.code != http.StatusOK {
		why := message(w.body.Bytes(), w.code)
		if strings.HasPrefix(why, "lost contact") {
			why = "lost contact with " + h.Name + ", so the message may or may not have arrived"
		}
		return badf("%s", why)
	}
	log.Printf("message %s from %s to %s", m.ID, m.From, to)
	return nil
}

// kept is a reply that stays here.
type kept struct {
	code   int
	header http.Header
	body   bytes.Buffer
}

func (k *kept) Header() http.Header         { return k.header }
func (k *kept) WriteHeader(code int)        { k.code = code }
func (k *kept) Write(b []byte) (int, error) { return k.body.Write(b) }

// may counts one more message, unless there were too many.
func (m *mail) may(from string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sent == nil {
		m.sent = map[string][]time.Time{}
	}
	var recent []time.Time
	for _, t := range m.sent[from] {
		if now.Sub(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	ok := len(recent) < messagesHour
	if ok {
		recent = append(recent, now)
	}
	m.sent[from] = recent
	return ok
}

var addressRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}/[a-z0-9][a-z0-9-]{0,30}$`)

func checkMail(m api.Message) error {
	switch {
	case !sessionRE.MatchString(m.ID) || m.Re != "" && !sessionRE.MatchString(m.Re):
		return badf("that is not a message ID")
	case !addressRE.MatchString(m.From):
		return badf("%q cannot send messages", m.From)
	case strings.TrimSpace(m.Text) == "":
		return badf("the message is empty")
	case len(m.Text) > maxMessage:
		return badf("the message is longer than %d bytes", maxMessage)
	}
	return nil
}

// Deliver puts a message in an agent's mailbox. The agent must be on.
func (d *Daemon) Deliver(ctx context.Context, name string, m api.Message) error {
	r, err := d.claudeOnly(name)
	if err != nil {
		return err
	}
	if err := checkMail(m); err != nil {
		return err
	}
	if a, err := d.Get(ctx, name); err != nil {
		return err
	} else if a.State != "running" {
		return badf("%s is %s", d.address(name), a.State)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := d.box.exec(ctx, r.Name, string(b), "sh", "-c", "[ -x "+msgTool+" ] || { echo old; exit; }; exec "+msgTool+" --deliver")
	if err != nil {
		return fmt.Errorf("%s could not take the message: %w", d.address(name), err)
	}
	switch strings.TrimSpace(out) {
	case "ok":
	case "full":
		return badf("the mailbox of %s is full", d.address(name))
	case "old":
		return badf("%s has to be restarted once before it can get messages", d.address(name))
	default:
		return badf("%s could not take the message", d.address(name))
	}
	d.mail.mu.Lock()
	delete(d.mail.due, name)
	d.mail.mu.Unlock()
	return nil
}

// tell types a notice of new messages into an agent's terminal, if there are any.
func (d *Daemon) tell(ctx context.Context, r record) {
	again := func(after time.Duration) {
		d.mail.mu.Lock()
		defer d.mail.mu.Unlock()
		if d.mail.due == nil {
			d.mail.due = map[string]time.Time{}
		}
		d.mail.due[r.Name] = time.Now().Add(after)
	}
	again(1000 * time.Hour) // set first, so that a message that comes now is not missed
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := d.box.exec(ctx, r.Name, "", "sh", "-c", "[ ! -x "+msgTool+" ] || exec "+msgTool+" --unread")
	if err != nil {
		again(10 * time.Second)
		return
	}
	var box struct {
		Typing   bool          `json:"typing"`
		Messages []api.Message `json:"messages"`
	}
	if json.Unmarshal([]byte(out), &box) != nil || len(box.Messages) == 0 {
		return
	}
	if box.Typing { // or the notice would end up in the owner's text
		again(5 * time.Second)
		return
	}
	reply, err := d.Input(ctx, r.Name, api.InputRequest{Text: notice(box.Messages), Unattended: true})
	if err != nil && !reply.Entered {
		again(5 * time.Second)
		return
	}
	args := []string{msgTool, "--told"}
	for _, m := range box.Messages {
		args = append(args, m.ID)
	}
	if _, err := d.box.exec(ctx, r.Name, "", args...); err != nil {
		log.Printf("%s: %v", d.label(r.Name), err)
	}
}

// notice has nothing that a sender can choose, besides IDs.
func notice(ms []api.Message) string {
	if len(ms) > 1 {
		return fmt.Sprintf("[agentctl] There are %d messages for you from other agents. Read them with: agent-msg read", len(ms))
	}
	m, from, re := ms[0], "another agent", ""
	if addressRE.MatchString(m.From) {
		from = "agent " + m.From
	}
	if sessionRE.MatchString(m.Re) {
		re = ", which answers " + m.Re
	}
	if !sessionRE.MatchString(m.ID) {
		return "[agentctl] There is a message for you. Read it with: agent-msg read"
	}
	return fmt.Sprintf("[agentctl] There is a message for you from %s%s. Read it with: agent-msg read %s", from, re, m.ID)
}
