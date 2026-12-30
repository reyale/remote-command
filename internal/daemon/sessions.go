package daemon

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/reyale/remote-command/images/base"
	"github.com/reyale/remote-command/internal/api"
)

// scripts are put into every container when it is made, over the ones in the
// image. That way they always match this daemon, and an agentctl update does not
// need a new image, which would also bring new versions of the vendor CLIs.
var scripts, scriptsKey = packScripts()

func packScripts() ([]byte, string) {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, f := range []struct {
		name, dir string
		mode      int64
	}{
		{"agent-start", "usr/local/bin/", 0o755},
		{"agent-run", "usr/local/bin/", 0o755},
		{"agent-session-hook", "usr/local/bin/", 0o755},
		{"agent-activity-hook", "usr/local/bin/", 0o755},
		{"claude-settings.json", "opt/agentctl/", 0o644},
		{"tmux.conf", "opt/agentctl/", 0o644},
	} {
		body, err := base.Files.ReadFile(f.name)
		if err == nil {
			err = w.WriteHeader(&tar.Header{Name: f.dir + f.name, Mode: f.mode, Size: int64(len(body))}) // owned by root
		}
		if err == nil {
			_, err = w.Write(body)
		}
		if err != nil {
			panic(err)
		}
	}
	w.Close()
	return b.Bytes(), digest(b.Bytes())
}

var sessionRE = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func newSessionID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// inVolume runs a short command on the agent's home volume, whether or not the
// agent is on. It has no network.
func (d *Daemon) inVolume(ctx context.Context, r record, write bool, stdin string, args ...string) (string, error) {
	mount := "type=volume,source=" + d.volume(r.Name) + ",target=/home/agent"
	if !write {
		mount += ",readonly"
	}
	image := r.Image
	if _, err := d.imageID(ctx, image); err != nil {
		image = DefaultImage // its own may not be built yet
	}
	argv := append([]string{"run", "--rm", "-i", "--network", "none", "--read-only", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--memory", "1g", "--pids-limit", "100",
		"--mount", mount, "--entrypoint", args[0], image}, args[1:]...)
	return dockerIn(ctx, stdin, argv...)
}

const listSessions = `
import glob, json, os
out = []
for f in glob.glob("/home/agent/.claude/projects/*/*.jsonl"):
    title, rank = "", 0
    kinds = {"last-prompt": (1, "lastPrompt"), "ai-title": (2, "aiTitle"), "custom-title": (3, "customTitle")}
    with open(f, errors="replace") as lines:
        for line in lines:
            if '-title"' not in line and '"last-prompt"' not in line:
                continue
            try:
                d = json.loads(line)
                r, key = kinds[d["type"]]
                if r >= rank and d[key]:
                    title, rank = str(d[key])[:200], r
            except (ValueError, KeyError, TypeError):
                pass
    out.append({"id": os.path.basename(f)[:-6], "title": title, "time": os.path.getmtime(f)})
out.sort(key=lambda s: -s["time"])
try:
    current = open("/home/agent/.agentctl/session").read().strip()[:36]
except OSError:
    current = ""
print(json.dumps({"current": current, "sessions": out[:200]}))
`

// claudeOnly is the first check of every conversation command.
func (d *Daemon) claudeOnly(name string) (record, error) {
	r, err := d.agent(name)
	switch {
	case err != nil:
		return r, err
	case r.Type != "claude":
		return r, badf("this only works for Claude agents so far, and %s is a %s agent", name, r.Type)
	case r.Auth == "":
		return r, badf("%s needs setup first; run: agentctl setup %s", name, name)
	}
	return r, nil
}

// Sessions lists an agent's conversations, the latest first.
func (d *Daemon) Sessions(ctx context.Context, name string) ([]api.Session, error) {
	defer d.lock(name)() // a switch under way would make this list wrong
	r, err := d.claudeOnly(name)
	if err != nil {
		return nil, err
	}
	return d.sessions(ctx, r)
}

func (d *Daemon) sessions(ctx context.Context, r record) ([]api.Session, error) {
	s, err := d.inVolume(ctx, r, false, listSessions, "python3", "-I", "-")
	if err != nil {
		return nil, fmt.Errorf("listing the conversations: %w", err)
	}
	var got struct {
		Current  string
		Sessions []struct {
			ID, Title string
			Time      float64
		}
	}
	if err := json.Unmarshal([]byte(s), &got); err != nil {
		return nil, fmt.Errorf("listing the conversations: %w", err)
	}
	out := []api.Session{}
	for _, x := range got.Sessions {
		if sessionRE.MatchString(x.ID) {
			out = append(out, api.Session{ID: x.ID, Title: plain(x.Title), Updated: time.Unix(int64(x.Time), 0), Current: x.ID == got.Current})
		}
	}
	return out, nil
}

// Switch makes an agent use another conversation: a new one if id is empty, or
// else the past one whose ID starts with id. The agent stays on or off.
func (d *Daemon) Switch(ctx context.Context, name, id string) (api.Session, error) {
	defer d.lock(name)()
	r, err := d.claudeOnly(name)
	if err != nil {
		return api.Session{}, err
	}
	if _, err := d.imageID(ctx, r.Image); err != nil {
		return api.Session{}, err
	}
	to := api.Session{ID: newSessionID(), Current: true}
	if id != "" {
		all, err := d.sessions(ctx, r)
		if err != nil {
			return to, err
		}
		if to, err = pick(all, id); err != nil {
			return to, err
		}
		if to.Current {
			return to, badf("%s already uses that conversation", name)
		}
		to.Current = true
	}
	if err := d.stop(ctx, name); err != nil {
		return to, err
	}
	// If this fails, the agent still comes back, with the conversation it had.
	_, err = d.inVolume(ctx, r, true, to.ID+"\n", "sh", "-c",
		"mkdir -p ~/.agentctl && cat > ~/.agentctl/session.tmp && mv ~/.agentctl/session.tmp ~/.agentctl/session")
	if r.On {
		r.Failed = false
		if serr := d.store.put(r); serr != nil && err == nil {
			err = serr
		}
		if serr := d.start(ctx, r); serr != nil && err == nil {
			err = serr
		}
	}
	return to, err
}

func pick(all []api.Session, id string) (api.Session, error) {
	var found []api.Session
	for _, s := range all {
		if strings.HasPrefix(s.ID, strings.ToLower(id)) {
			found = append(found, s)
		}
	}
	switch len(found) {
	case 0:
		return api.Session{}, badf("no conversation starts with %q; see agentctl sessions", id)
	case 1:
		return found[0], nil
	}
	return api.Session{}, badf("%d conversations start with %q; give more of the ID", len(found), id)
}
