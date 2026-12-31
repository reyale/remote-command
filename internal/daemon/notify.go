package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// maxEvents is how many events a host keeps for the website.
const maxEvents = 200

// maxNotes is how many notifications one agent can cause in an hour, since it
// can write its own activity file. ntfy.sh allows 250 a day in total.
const maxNotes = 20

// notifyTarget is shared by linked hosts. The higher version wins.
type notifyTarget struct {
	URL     string   `json:"url,omitempty"`
	Token   string   `json:"token,omitempty"`
	Skip    []string `json:"skip,omitempty"`
	Version int64    `json:"version"`
}

// order decides between two changes that were made at the same time.
func (t notifyTarget) order() string {
	return t.URL + " " + t.Token + " " + strings.Join(t.Skip, ",")
}

type note struct {
	agent, event string // agent as in the command line
	link         string // to the agent on the website, if that is on
}

// notifier sends notifications to an ntfy topic. They hold the agent's name and
// what happened, but nothing of its conversation.
type notifier struct {
	d      *Daemon
	path   string
	client *http.Client
	queue  chan note

	mu     sync.Mutex
	to     notifyTarget
	sent   map[string][]time.Time
	events []api.Event // oldest first
}

func openNotifier(d *Daemon) (*notifier, error) {
	n := &notifier{
		d: d, path: filepath.Join(d.cfg.Home, "notify.json"), queue: make(chan note, 100), sent: map[string][]time.Time{},
		client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse // the topic and token are for this server only
		}},
	}
	if b, err := os.ReadFile(n.eventsPath()); err == nil {
		if err := json.Unmarshal(b, &n.events); err != nil {
			log.Printf("the list of past notifications is damaged, so it starts anew: %v", err)
			n.events = nil
		}
	}
	b, err := os.ReadFile(n.path)
	if errors.Is(err, fs.ErrNotExist) {
		return n, nil
	}
	if err != nil {
		return nil, err
	}
	return n, json.Unmarshal(b, &n.to)
}

func (n *notifier) eventsPath() string { return filepath.Join(n.d.cfg.Home, "events.json") }

// recent returns the events that this host knows of, newest first.
func (n *notifier) recent() []api.Event {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := append([]api.Event{}, n.events...) // not nil, which would be null in JSON
	slices.Reverse(out)
	return out
}

func (n *notifier) settings() api.NotifySettings {
	t := n.target()
	return api.NotifySettings{URL: t.URL, Skip: t.Skip}
}

// skip changes which kinds of event are sent, here and on linked hosts.
func (n *notifier) skip(kinds []string) error {
	for _, k := range kinds {
		if !slices.Contains(api.NotifyKinds, k) {
			return badf("no kind of notification called %q", k)
		}
	}
	n.mu.Lock()
	t := n.to
	t.Skip = slices.Compact(slices.Sorted(slices.Values(kinds)))
	t.Version++
	err := n.keep(t)
	n.mu.Unlock()
	if err == nil {
		n.d.links.poke()
	}
	return err
}

func (n *notifier) target() notifyTarget {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.to
}

// keep saves a target. The caller holds the lock.
func (n *notifier) keep(t notifyTarget) error {
	b, err := json.Marshal(t)
	if err == nil {
		err = writeFile(n.path, b)
	}
	if err == nil {
		n.to = t
	}
	return err
}

var topicRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// split checks an address and returns its server and topic.
func (t notifyTarget) split() (server, topic string, err error) {
	u, err := url.Parse(t.URL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", badf("the address must look like https://ntfy.sh/your-topic")
	}
	topic = strings.Trim(u.Path, "/")
	if !topicRE.MatchString(topic) {
		return "", "", badf("a topic can have letters, digits, - and _, and at most 64 of them")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !homeName(u.Hostname())) {
		return "", "", badf("the address must start with https:// unless the server is on your own network")
	}
	if len(t.Token) > 200 || strings.ContainsFunc(t.Token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", "", badf("that is not an ntfy access token")
	}
	return u.Scheme + "://" + u.Host + "/", topic, nil
}

func homeName(h string) bool {
	if ip := net.ParseIP(h); ip != nil {
		return isPrivate(ip)
	}
	return !strings.Contains(h, ".") || strings.HasSuffix(h, ".local")
}

// set changes the address here and on linked hosts. An empty one turns it off.
func (n *notifier) set(q api.NotifySettings) error {
	t := notifyTarget{URL: strings.TrimRight(q.URL, "/"), Token: q.Token}
	if t.URL != "" {
		if u, err := url.Parse(t.URL); err == nil && u.Host != "" && u.Path == "" {
			t.URL += "/agentctl-" + strings.ToLower(rand.Text()[:20])
		}
		if _, _, err := t.split(); err != nil {
			return err
		}
	} else {
		t.Token = ""
	}
	n.mu.Lock()
	t.Version, t.Skip = n.to.Version+1, n.to.Skip
	err := n.keep(t)
	n.mu.Unlock()
	if err == nil {
		n.d.links.poke()
	}
	return err
}

// adopt takes over a linked host's settings if they are newer than ours. A host
// that is just joining always takes over the ones it finds.
func (n *notifier) adopt(t notifyTarget, joining bool) error {
	if t.Version < 0 {
		return errors.New("damaged settings")
	}
	if t.URL != "" {
		if _, _, err := t.split(); err != nil {
			return err
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	newer := t.Version > n.to.Version || t.Version == n.to.Version && t.order() > n.to.order()
	if joining {
		newer = t.Version > 0
	}
	if !newer {
		return nil
	}
	return n.keep(t)
}

// send keeps an event of an agent of d and queues a notification of it. It never
// waits for the network.
func (n *notifier) send(d *Daemon, name, event string) {
	agent, target := d.label(name), n.d.links.id()
	if d.cluster != nil {
		target += "/" + d.host
	}
	link := n.d.web.link("agent/" + url.PathEscape(target) + "/" + url.PathEscape(name))
	n.mu.Lock()
	defer n.mu.Unlock()
	var recent []time.Time
	for _, t := range n.sent[agent] {
		if time.Since(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	n.sent[agent] = recent
	if len(recent) >= maxNotes {
		return
	}
	n.sent[agent] = append(recent, time.Now())
	if len(recent)+1 == maxNotes {
		log.Printf("%s: %d notifications in an hour; no more until that slows down", agent, maxNotes)
	}
	n.events = append(n.events, api.Event{Time: time.Now(), Target: target, Host: d.host, Agent: name, Kind: event})
	n.events = slices.Clone(n.events[max(0, len(n.events)-maxEvents):])
	b, err := json.Marshal(n.events)
	if err == nil {
		err = writeFile(n.eventsPath(), b)
	}
	if err != nil {
		log.Printf("keeping the list of notifications: %v", err)
	}
	if n.to.URL == "" || slices.Contains(n.to.Skip, event) {
		return
	}
	select {
	case n.queue <- note{agent, event, link}:
	default:
	}
}

func (n *notifier) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case x := <-n.queue:
			var err error
			for _, wait := range []time.Duration{0, 3 * time.Second, 15 * time.Second} {
				select {
				case <-ctx.Done():
					return
				case <-time.After(wait):
				}
				if err = n.post(ctx, x); err == nil {
					break
				}
			}
			if err != nil {
				log.Printf("%s: notification not sent: %v", x.agent, err)
			}
		}
	}
}

func (n *notifier) test(ctx context.Context) error {
	if n.target().URL == "" {
		return badf("notifications are off; turn them on with: agentctl notify https://ntfy.sh")
	}
	if err := n.post(ctx, note{event: "test"}); err != nil {
		return badf("not sent: %v", err)
	}
	return nil
}

func (n *notifier) post(ctx context.Context, x note) error {
	t := n.target()
	if t.URL == "" {
		return nil // turned off meanwhile
	}
	server, topic, err := t.split()
	if err != nil {
		return err
	}
	type message struct {
		Topic    string   `json:"topic"`
		Title    string   `json:"title"`
		Message  string   `json:"message"`
		Priority int      `json:"priority"`
		Tags     []string `json:"tags"`
		Click    string   `json:"click,omitempty"`
	}
	who := n.d.host + "/" + x.agent
	m := message{Topic: topic, Title: who, Priority: 3, Click: x.link}
	switch x.event {
	case "waiting":
		m.Title, m.Message, m.Priority, m.Tags = who+" is waiting for you", "It asked something and needs your answer to go on.", 4, []string{"raised_hand"}
	case "done":
		m.Title, m.Message, m.Tags = who+" is done", "It finished what it was working on.", []string{"white_check_mark"}
	case "error":
		m.Title, m.Message, m.Priority, m.Tags = who+" stopped", "An error ended its work, such as a usage limit or a lost connection.", 4, []string{"warning"}
	case "crash":
		m.Title, m.Message, m.Priority, m.Tags = who+" was turned off", "It kept crashing. See: agentctl logs "+who, 4, []string{"warning"}
	case "job":
		m.Title, m.Message, m.Priority, m.Tags = who+" did not finish its job", "See: agentctl job "+x.agent, 4, []string{"warning"}
	case "test":
		m.Title, m.Message, m.Tags = "agentctl on "+n.d.host, "Notifications work.", []string{"wave"}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", server, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if t.Token != "" {
		req.Header.Set("Authorization", "Bearer "+t.Token)
	}
	r, err := n.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return err
	}
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return fmt.Errorf("the ntfy server replied %s", r.Status)
	}
	return nil
}
