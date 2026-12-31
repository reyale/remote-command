package daemon

import (
	"fmt"
	"net/http"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// Linked hosts tell each other their version with every check, a few seconds apart.
// Hosts may run different builds: a newer one only adds calls and fields, and what
// the other does not know is refused by it, which cannot do harm.
//
// protocol goes up with every change that a linked host can notice. oldestProtocol
// goes up only when a change breaks with the past: hosts below it are then not
// sent anything, and nothing is taken from them, until they are updated.
// 0 stands for builds from before hosts told their version.
const (
	protocol       = 3 // 2 added terminals, 3 moving Codex and agy agents and messages to them
	oldestProtocol = 0
)

const statusIncompatible = "incompatible"

// Version is this program's own version.
var Version = sync.OnceValue(func() api.Version {
	v := api.Version{Protocol: protocol, Oldest: oldestProtocol}
	if b, ok := debug.ReadBuildInfo(); ok {
		v.Build, v.Time = buildOf(b)
	}
	return v
})

func buildOf(b *debug.BuildInfo) (string, time.Time) {
	set := map[string]string{}
	for _, s := range b.Settings {
		set[s.Key] = s.Value
	}
	rev := set["vcs.revision"]
	if rev == "" {
		return strings.Trim(b.Main.Version, "()"), time.Time{} // go install, or a test
	}
	t, _ := time.Parse(time.RFC3339, set["vcs.time"])
	rev = rev[:min(len(rev), 7)]
	if set["vcs.modified"] == "true" {
		rev += "+changes"
	}
	return rev, t
}

func compatible(a, b api.Version) bool { return a.Protocol >= b.Oldest && b.Protocol >= a.Oldest }

// older reports whether a is known to be from before b.
func older(a, b api.Version) bool {
	if a.Protocol != b.Protocol {
		return a.Protocol < b.Protocol
	}
	return !a.Time.IsZero() && a.Time.Before(b.Time)
}

var buildRE = regexp.MustCompile(`^[A-Za-z0-9.+_-]{1,60}$`)

// clean drops what another host has no business sending, since this is shown.
func clean(v api.Version) api.Version {
	if !buildRE.MatchString(v.Build) {
		v.Build = ""
	}
	return v
}

// refuses says why a host cannot be worked with, or nothing.
func (l *links) refuses(id, name string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.contacts[id]; c != nil && c.status == statusIncompatible {
		return badf("%s and %s run versions of agentctl that do not work together; update %s", l.d.node, name, l.behind(c, name))
	}
	return nil
}

// behind names the host to update. The caller holds mu.
func (l *links) behind(c *contact, name string) string {
	if older(l.version, c.version) {
		return l.d.node
	}
	return name
}

// unknownCall explains a reply that says that the other host does not have a call,
// if its version is why. Some calls are not for other hosts in any version.
func (l *links) unknownCall(h linkedHost, code int) error {
	if code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	c := l.contacts[h.ID]
	if c == nil {
		c = &contact{}
	}
	switch {
	case older(l.version, c.version):
		return badf("%s has a newer agentctl that does this differently; update %s", h.Name, l.d.node)
	case older(c.version, l.version):
		return badf("%s has an older agentctl%s that cannot do this; update it first", h.Name, buildNote(c.version))
	}
	return nil
}

func buildNote(v api.Version) string {
	if v.Build == "" {
		return ""
	}
	return fmt.Sprintf(" (%s)", v.Build)
}

// markOutdated finds the hosts that run an older version than another one that is
// online. It leaves clusters out, since no agentctl runs there.
func markOutdated(nodes []api.Node) {
	var newest api.Version
	for _, h := range nodes {
		if h.Version != nil && older(newest, *h.Version) {
			newest = *h.Version
		}
	}
	for i, h := range nodes {
		nodes[i].Outdated = h.Version != nil && older(*h.Version, newest)
	}
}
