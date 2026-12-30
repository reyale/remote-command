package daemon

import (
	"context"
	"strings"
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
	// Someone may have scrolled up in the terminal, where keys mean other things.
	script := `tmux if-shell -F -t main '#{pane_in_mode}' 'send-keys -t main -X cancel'; `
	if key != "" {
		_, err = docker(ctx, "exec", d.cname(name), "sh", "-c", script+`exec tmux send-keys -t main "$1"`, "sh", key)
		out.Entered = key == "Enter"
		return out, err
	}
	script += `tmux load-buffer -b input - && tmux paste-buffer -p -d -b input -t main`
	if _, err := dockerIn(ctx, text, "exec", "-i", d.cname(name), "sh", "-c", script+` && sleep 0.3`); err != nil {
		return out, err
	}
	switch d.activity(r) { // looked at last, in case a prompt just came up
	case "ready", "working", "done", "error":
		_, err = docker(ctx, "exec", d.cname(name), "tmux", "send-keys", "-t", "main", "Enter")
		out.Entered = err == nil
	}
	return out, err
}
