package daemon

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/reyale/remote-command/internal/api"
)

const maxInput = 20000

// inputKeys are the keys that can be pressed from the website, with tmux's names.
var inputKeys = map[string]string{
	"enter": "Enter", "escape": "Escape", "up": "Up", "down": "Down", "1": "1", "2": "2", "3": "3", "4": "4",
}

// typed drops control characters, so that text cannot act as key presses.
func typed(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\t", "    ")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, s))
}

// Input types text into an agent's terminal, or presses one key.
//
// Enter follows the text only if the agent is known not to be asking something:
// at a permission prompt, Enter would approve it.
func (d *Daemon) Input(ctx context.Context, name string, q api.InputRequest) (api.InputReply, error) {
	defer d.lock(name)()
	var out api.InputReply
	r, err := d.agent(name)
	if err != nil {
		return out, err
	}
	key, known := inputKeys[q.Key]
	text := typed(q.Text)
	switch {
	case len(q.Text) > maxInput:
		return out, badf("that text is too long")
	case q.Key != "" && !known:
		return out, badf("unknown key %q", q.Key)
	case (q.Key == "") == (text == ""):
		return out, badf("give either text or a key")
	}
	if a, err := d.Get(ctx, name); err != nil {
		return out, err
	} else if a.State != "running" {
		return out, badf("%s is not running", name)
	}
	before := ""
	if q.Unattended {
		if q.Key != "" {
			return out, badf("keys are for people")
		}
		if err := idle(r, d.box.activity(ctx, r)); err != nil {
			return out, err
		}
		if before, err = d.reported(ctx, name); err != nil {
			return out, err
		}
	}
	// Someone may have scrolled up in the terminal, where keys mean other things.
	script := `tmux if-shell -F -t main '#{pane_in_mode}' 'send-keys -t main -X cancel'; `
	if key != "" {
		_, err = d.box.exec(ctx, name, "", "sh", "-c", script+`exec tmux send-keys -t main "$1"`, "sh", key)
		out.Entered = key == "Enter"
		return out, err
	}
	script += `tmux load-buffer -b input - && tmux paste-buffer -p -d -b input -t main`
	if _, err := d.box.exec(ctx, name, text, "sh", "-c", script+` && sleep 0.3`); err != nil {
		return out, err
	}
	switch d.box.activity(ctx, r) { // looked at last, in case a prompt just came up
	case "ready", "working", "done", "error":
		_, err = d.box.exec(ctx, name, "", "tmux", "send-keys", "-t", "main", "Enter")
		out.Entered = err == nil
	}
	if q.Unattended && err == nil {
		return out, d.begins(ctx, r, before, out.Entered)
	}
	return out, err
}

// idle says why an agent cannot be given work by a program now, if so.
func idle(r record, word string) error {
	switch {
	case r.Type != "claude":
		return badf("%s does not report what it is doing, so only a person can type to it", r.Name)
	case word == "ready" || word == "done" || word == "error":
		return nil
	case word == "working":
		return badf("%s is still working on something", r.Name)
	case word == "":
		return badf("%s is not ready yet", r.Name)
	}
	return badf("%s is waiting for an answer from you", r.Name)
}

// reported tells when an agent last reported what it does.
func (d *Daemon) reported(ctx context.Context, name string) (string, error) {
	return d.box.exec(ctx, name, "", "stat", "-c", "%y", "/run/agentctl/activity")
}

// beginLimit is how long an agent may take to begin with what was typed.
const beginLimit = 15 * time.Second

// begins waits until an agent's state is about the text just typed. Otherwise a
// program that asks for it next could take the end of earlier work for that of this.
func (d *Daemon) begins(ctx context.Context, r record, before string, entered bool) error {
	if !entered {
		return badf("%s has just asked something, so the text is typed but not sent", r.Name)
	}
	for end := time.Now().Add(beginLimit); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		switch d.activity(r) { // the same as in its state
		case "working", "waiting", "unanswered":
			return nil
		case "done", "error": // maybe of this work already, if it was quick
			if now, err := d.reported(ctx, r.Name); err == nil && now != before {
				if w := d.box.activity(ctx, r); w == "done" || w == "error" {
					return nil
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return badf("the text was typed, but %s has not begun with it; look at its screen", r.Name)
}
