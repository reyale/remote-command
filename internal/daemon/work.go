package daemon

import (
	"slices"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// workShown is how long finished work stays in the list.
const workShown = time.Hour

// Work lists what is under way on this host and the clusters it manages, or ended
// a short while ago, the latest first. After a restart of the daemon, moves and
// builds that had ended are forgotten.
func (d *Daemon) Work() []api.Work {
	out := []api.Work{}
	for _, x := range append([]*Daemon{d}, d.clusters.list()...) {
		out = append(out, x.work()...)
	}
	slices.SortStableFunc(out, func(a, b api.Work) int { return b.Started.Compare(a.Started) })
	return out
}

func (d *Daemon) work() []api.Work {
	target := d.links.id()
	if d.cluster != nil {
		target += "/" + d.host
	}
	var out []api.Work
	add := func(w api.Work) {
		if w.Ended.IsZero() || time.Since(w.Ended) < workShown {
			w.Target, w.Host = target, d.host
			out = append(out, w)
		}
	}
	d.mu.Lock()
	for name, j := range d.moves {
		w := api.Work{Kind: "move", Name: name, State: j.state, Message: j.message, To: j.to, ToTarget: j.target,
			DoneMB: min(j.copied.Load(), j.total) >> 20, TotalMB: j.total >> 20, Started: j.started, Ended: j.ended}
		if j.state == "working" && !j.copying {
			w.DoneMB, w.TotalMB = 0, 0
		}
		add(w)
	}
	d.mu.Unlock()
	d.jobs.mu.Lock()
	for name, j := range d.jobs.all {
		text := []rune(j.Text)
		if len(text) > 200 {
			text = append(text[:200], '…')
		}
		add(api.Work{Kind: "job", Name: name, State: j.State, Message: j.Note, Text: string(text), Started: j.Started, Ended: j.Ended})
	}
	d.jobs.mu.Unlock()
	d.builds.mu.Lock()
	for name, b := range d.builds.last {
		w := api.Work{Kind: "build", Name: name, State: "working", Started: b.started}
		if !b.running() {
			w.State, w.Ended = "done", b.ended
			if b.err != nil {
				w.State, w.Message = "failed", "See its build output under Images."
			}
		}
		add(w)
	}
	d.builds.mu.Unlock()
	return out
}
