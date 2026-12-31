//go:build docker

package daemon

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

func viewers(t *testing.T, c string) int {
	return strings.Count(sh(t, "docker", "exec", c, "sh", "-c", "tmux list-clients; true"), "attached")
}

func TestTerminalFromALinkedHost(t *testing.T) {
	t.Parallel()
	there, c := live(t, "claude", "apikey")
	there.node, there.web.addr = "one", "127.0.0.1:0"
	t.Cleanup(there.web.stop)
	here := member(t, "two")
	link(t, there, here)
	here.links.checkAll(t.Context())
	on(t, there)
	cl := commandLine(t, here)
	open := func() *api.Frames {
		t.Helper()
		f, err := cl.Terminal("one/a")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(f.Close)
		f.Send(api.FrameSize, api.Size(90, 30))
		waitFor(t, f, "ready")
		return f
	}
	closes := func(what string, f *api.Frames) {
		t.Helper()
		end := time.AfterFunc(10*time.Second, func() { t.Error(what + ": it stayed open"); f.Close() })
		defer end.Stop()
		for {
			if kind, _, err := f.Receive(); err != nil || kind == api.FrameEnd {
				return
			}
		}
	}
	none := func(what string) {
		t.Helper()
		eventually(t, what+": nobody is attached and nothing is counted", 15*time.Second, func() bool { return viewers(t, c) == 0 && there.terminals.Load() == 0 })
	}

	f := open()
	f.Send(api.FrameData, []byte("hello from two\r"))
	waitFor(t, f, "hello from two")
	f.Send(api.FrameSize, api.Size(133, 41))
	eventually(t, "the new size arrived", 5*time.Second, func() bool {
		return strings.Contains(sh(t, "docker", "exec", c, "tmux", "list-clients"), "133x41")
	})

	// The furthest that tmux itself lets one go is a shell in the container.
	mark := "/tmp/" + there.cfg.Owner
	f.Send(api.FrameData, []byte("\x02:"))
	time.Sleep(300 * time.Millisecond)
	f.Send(api.FrameData, []byte(`run-shell "cat /etc/hostname > `+mark+`"`+"\r"))
	eventually(t, "tmux ran it in the container", 5*time.Second, func() bool {
		return sh(t, "docker", "exec", c, "sh", "-c", "cat "+mark+" 2>/dev/null; true") == c
	})
	if _, err := os.Stat(mark); err == nil {
		os.Remove(mark)
		t.Fatal("it ran on the host")
	}
	f.Send(api.FrameData, []byte("\x02d")) // the usual way to leave
	closes("Ctrl-b d", f)
	none("Ctrl-b d")

	f = open()
	f.Send(api.FrameData, []byte("\x10\x11")) // docker's own keys to leave
	closes("Ctrl-p Ctrl-q", f)
	none("Ctrl-p Ctrl-q")

	// Keys that stop programs, sent before anything has set the terminal up.
	f, err := cl.Terminal("one/a")
	if err != nil {
		t.Fatal(err)
	}
	f.Send(api.FrameSize, api.Size(80, 24))
	f.Send(api.FrameData, []byte("\x1a\x1c\x03"))
	time.Sleep(time.Second)
	f.Close()
	none("early keys")

	f, second := open(), open()
	f.Close() // as when a laptop goes to sleep
	eventually(t, "only the one that was cut is gone", 15*time.Second, func() bool { return viewers(t, c) == 1 })
	second.Send(api.FrameData, []byte("still here\r"))
	waitFor(t, second, "still here")

	// Taking the link away ends what is open.
	if err := there.links.newKey(); err != nil {
		t.Fatal(err)
	}
	closes("a new key", second)
	none("a new key")
	if stateOf(t, there) != "running" {
		t.Error("the agent was stopped")
	}
	if _, err := cl.Terminal("one/a"); err == nil {
		t.Error("it opened without the new key")
	}
}
