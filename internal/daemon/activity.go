package daemon

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// activities maps the words that the hook in the container writes. An agent can
// write to that file too, so anything else is ignored.
var activities = map[string]string{
	"ready":      api.ActivityReady,
	"working":    api.ActivityWorking,
	"waiting":    api.ActivityWaiting,
	"unanswered": api.ActivityWaiting, // for some seconds, so it is worth a notification
	"done":       api.ActivityDone,
	"error":      api.ActivityError,
}

func (d *Daemon) activityDir(name string) string {
	return filepath.Join(d.cfg.Home, "activity", name)
}

// activity returns one of the words above, or "" if it is not known.
func (d *Daemon) activity(r record) string {
	if r.Type != "claude" {
		return ""
	}
	// The agent controls this folder: do not follow a link or wait on a pipe.
	f, err := os.OpenFile(filepath.Join(d.activityDir(r.Name), "activity"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(f, 32))
	w := strings.TrimSpace(string(b))
	if activities[w] == "" {
		return ""
	}
	return w
}

// shortTurn is how quick a reply must be to not be worth a notification: the
// owner is most likely still there.
const shortTurn = time.Minute

type turn struct {
	word    string
	started time.Time // when it began to work, zero if it has not
}

// next takes in what an agent is doing now and returns what to notify, if anything.
func (t *turn) next(word string, now time.Time) string {
	if word == t.word {
		return ""
	}
	t.word = word
	began := t.started
	switch word {
	case "working", "waiting", "unanswered":
		if t.started.IsZero() {
			t.started = now
		}
		if word == "unanswered" {
			return "waiting"
		}
		return ""
	}
	t.started = time.Time{}
	if word == "error" || word == "done" && !began.IsZero() && now.Sub(began) >= shortTurn {
		return word
	}
	return ""
}

// watchActivity passes changes on to linked hosts and sends notifications.
func (d *Daemon) watchActivity(ctx context.Context) {
	turns := map[string]*turn{}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		changed := false
		here := map[string]bool{}
		for _, r := range d.store.all() {
			here[r.Name] = true
			word := ""
			if r.On {
				word = d.activity(r)
			}
			t := turns[r.Name]
			if t == nil {
				// Seen for the first time, as after a daemon restart: not news.
				t = &turn{}
				t.next(word, time.Now())
				turns[r.Name] = t
				continue
			}
			was := t.word
			if event := t.next(word, time.Now()); event != "" {
				d.notify.send(d.label(r.Name), event)
			}
			changed = changed || activities[was] != activities[word]
		}
		for name := range turns {
			if !here[name] {
				delete(turns, name)
			}
		}
		if changed {
			d.found.poke()
		}
	}
}
