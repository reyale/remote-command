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

type scriptFile struct {
	name, path string
	mode       int64
}

var scriptFiles = []scriptFile{
	{"agent-start", "usr/local/bin/agent-start", 0o755},
	{"agent-run", "usr/local/bin/agent-run", 0o755},
	{"agent-session-hook", "usr/local/bin/agent-session-hook", 0o755},
	{"agent-activity-hook", "usr/local/bin/agent-activity-hook", 0o755},
	{"agent-msg", "usr/local/bin/agent-msg", 0o755},
	{"claude-settings.json", "opt/agentctl/claude-settings.json", 0o644},
	{"agy-hooks.json", "opt/agentctl/agy-hooks.json", 0o644},
	{"codex-requirements.toml", "etc/codex/requirements.toml", 0o644},
	{"codex.rules", "etc/codex/rules/agentctl.rules", 0o644},
	{"tmux.conf", "opt/agentctl/tmux.conf", 0o644},
}

func packScripts() ([]byte, string) {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, f := range scriptFiles {
		body, err := base.Files.ReadFile(f.name)
		if err == nil {
			err = w.WriteHeader(&tar.Header{Name: f.path, Mode: f.mode, Size: int64(len(body))}) // owned by root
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

// inVolume runs a short command on the agent's home, whether or not it is on.
func (d *Daemon) inVolume(ctx context.Context, r record, write bool, stdin string, args ...string) (string, error) {
	id, err := d.anyImage(ctx, r)
	if err != nil {
		return "", err
	}
	return d.box.inHome(ctx, r, id, write, stdin, args...)
}

// talksOf finds an agent's conversations as (ID, title, file), and what the agent
// said last in one. Each CLI keeps them its own way.
const talksOf = `
import glob, json, os, re, shutil, sqlite3, sys, tempfile
home = "/home/agent"
def objects(path, *words):
    with open(path, errors="replace") as lines:
        for line in lines:
            if not words or any(w in line for w in words):
                try:
                    d = json.loads(line)
                    if isinstance(d, dict):
                        yield d
                except ValueError:
                    pass

class claude:
    def talks():
        for f in glob.glob(home + "/.claude/projects/*/*.jsonl"):
            title, rank = "", 0
            kinds = {"last-prompt": (1, "lastPrompt"), "ai-title": (2, "aiTitle"), "custom-title": (3, "customTitle")}
            for d in objects(f, '-title"', '"last-prompt"'):
                try:
                    r, key = kinds[d["type"]]
                    if r >= rank and d[key]:
                        title, rank = d[key], r
                except (KeyError, TypeError):
                    pass
            yield os.path.basename(f)[:-6], title, f
    def said(f):
        for d in objects(f, '"assistant"'):
            if d["type"] == "assistant" and not d.get("isSidechain"):
                yield "\n".join(b["text"] for b in d["message"]["content"] if b["type"] == "text")

class codex:
    def talks():
        titles = {}
        if os.path.exists(home + "/.codex/session_index.jsonl"):
            for d in objects(home + "/.codex/session_index.jsonl"):
                titles[d.get("id")] = d.get("thread_name")
        for f in glob.glob(home + "/.codex/sessions/*/*/*/rollout-*.jsonl"):
            first = next(objects(f), {}).get("payload", {})
            if not isinstance(first.get("source"), dict): # or it is a subagent's
                yield f[-42:-6], titles.get(f[-42:-6]), f
    def said(f):
        for d in objects(f, '"task_complete"'):
            if d["type"] == "event_msg" and d["payload"]["type"] == "task_complete":
                yield d["payload"].get("last_agent_message") or ""

class agy:
    root = home + "/.gemini/antigravity-cli/"
    def log(id):
        return agy.root + "brain/" + id + "/.system_generated/logs/transcript.jsonl"
    def talks():
        titles, inner = {}, set()
        try: # a copy, because SQLite cannot read it from a read-only disk
            with tempfile.TemporaryDirectory(dir="/dev/shm") as tmp:
                for f in glob.glob(agy.root + "conversation_summaries.db*"):
                    if not f.endswith("-shm"):
                        shutil.copy(f, tmp)
                db = sqlite3.connect(tmp + "/conversation_summaries.db")
                for id, title, preview, sub in db.execute("select conversation_id, title, preview, non_top_level from conversation_summaries"):
                    titles[id] = title or preview
                    if sub:
                        inner.add(id)
                db.close()
        except (OSError, sqlite3.Error):
            pass
        for f in glob.glob(agy.root + "conversations/*.db"):
            id = os.path.basename(f)[:-3]
            if id in inner:
                continue
            log = agy.log(id)
            if not titles.get(id) and os.path.exists(log):
                for d in objects(log, '"USER_INPUT"'):
                    m = re.search(r"<USER_REQUEST>\s*(.*?)\s*</USER_REQUEST>", str(d.get("content")), re.S)
                    if m:
                        titles[id] = m[1]
                        break
            yield id, titles.get(id), log if os.path.exists(log) else f
    def said(f):
        for d in objects(f, '"PLANNER_RESPONSE"'):
            if d.get("source") == "MODEL" and d.get("type") == "PLANNER_RESPONSE":
                yield d.get("content") or ""

cli = {"claude": claude, "codex": codex, "agy": agy}[sys.argv[1]]
try:
    with open(home + "/.agentctl/session") as f:
        current = f.read().strip()[:36]
except OSError:
    current = ""
`

const listSessions = talksOf + `
out = [{"id": id, "title": str(title or "")[:200], "time": os.path.getmtime(f)} for id, title, f in cli.talks()]
out.sort(key=lambda s: -s["time"])
print(json.dumps({"current": current, "sessions": out[:200]}))
`

const lastMessage = talksOf + `
out = ""
for id, _, f in cli.talks():
    if id == current and not f.endswith(".db"):
        try:
            for t in cli.said(f):
                out = t.strip() or out
        except (KeyError, TypeError, AttributeError):
            pass
print(json.dumps(out[:20000]))
`

// signedIn returns an agent that has been set up, so that it can hold conversations.
func (d *Daemon) signedIn(name string) (record, error) {
	r, err := d.agent(name)
	switch {
	case err != nil:
		return r, err
	case r.Auth == "":
		return r, badf("%s needs setup first; run: agentctl setup %s", name, name)
	}
	return r, nil
}

// Sessions lists an agent's conversations, the latest first.
func (d *Daemon) Sessions(ctx context.Context, name string) ([]api.Session, error) {
	defer d.lock(name)() // a switch under way would make this list wrong
	r, err := d.signedIn(name)
	if err != nil {
		return nil, err
	}
	return d.sessions(ctx, r)
}

func (d *Daemon) sessions(ctx context.Context, r record) ([]api.Session, error) {
	s, err := d.inVolume(ctx, r, false, listSessions, "python3", "-I", "-", r.Type)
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
	r, err := d.signedIn(name)
	if err != nil {
		return api.Session{}, err
	}
	if _, err := d.imageID(ctx, r.Image); err != nil {
		return api.Session{}, err
	}
	// Only Claude lets others choose the ID. The rest say it with the first message.
	to, save := api.Session{Current: true}, "new"
	if r.Type == "claude" {
		to.ID = newSessionID()
		save = to.ID
	}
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
		save = to.ID
	}
	if err := d.stop(ctx, name); err != nil {
		return to, err
	}
	// If this fails, the agent still comes back, with the conversation it had.
	_, err = d.inVolume(ctx, r, true, save+"\n", "sh", "-c",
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
