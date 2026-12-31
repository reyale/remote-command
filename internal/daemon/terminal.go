package daemon

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// The terminal of an agent, for the command line on this host or a linked one.
//
// The caller names an agent and nothing else. What runs is always this daemon's
// own command to attach to that agent's tmux, inside its container, and it is
// run without a shell. So whatever a caller sends, it is typed inside the
// container and never on the host.
//
// The website and tokens cannot get here: they have no such call, and serveTerminal
// refuses anyone on the network who did not prove to be a linked host.

const (
	maxTerminals  = 32 // open at once, on one host
	trustInterval = 2 * time.Second
	viewerEnv     = "AGENTCTL_TERMINAL"
)

// endViewer ends the tmux client of one terminal. Docker and Kubernetes leave it
// running in the container when the connection to it is cut, or left with
// docker's own keys.
const endViewer = `for p in /proc/[0-9]*; do grep -qxz "` + viewerEnv + `=$1" "$p/environ" 2>/dev/null && kill "${p#/proc/}"; done; true`

func wantsTerminal(r *http.Request) bool {
	return r.Method == "POST" && r.Header.Get("Upgrade") == api.TerminalUpgrade && strings.HasSuffix(r.URL.Path, "/terminal")
}

func (d *Daemon) serveTerminal(w http.ResponseWriter, r *http.Request, name string) {
	host := d.links.d // also for an agent in a cluster
	who, trusted := "this host", func() bool { return true }
	if r.TLS != nil {
		if !host.links.trusts(r) {
			status(w, http.StatusForbidden, errNotLinked)
			return
		}
		who, trusted = host.links.nameOf(peerID(r)), func() bool { return host.links.trusts(r) }
	}
	if !wantsTerminal(r) {
		reply(w, nil, badf("this call needs an upgrade to %s", api.TerminalUpgrade))
		return
	}
	c, err := d.Attach(r.Context(), name)
	if err == nil && len(c.Argv) == 0 {
		err = badf("%s: %s", name, c.State)
	}
	if err == nil && host.terminals.Add(1) > maxTerminals {
		err = badf("%d terminals are open on %s already", maxTerminals, host.node)
		host.terminals.Add(-1)
	} else if err == nil {
		defer host.terminals.Add(-1)
	}
	if err != nil {
		reply(w, nil, err)
		return
	}
	conn, buf, err := upgrade(w)
	if err != nil {
		log.Printf("terminal of %s: %v", d.label(name), err)
		return
	}
	f := api.NewFrames(conn, buf)
	defer f.Close()
	defer whileTrusted(trusted, f.Close)()
	log.Printf("%s opened a terminal of %s", who, d.label(name))
	defer log.Printf("%s closed a terminal of %s", who, d.label(name))
	kind, b, err := f.Receive()
	cols, rows, ok := api.ParseSize(b)
	if err != nil || kind != api.FrameSize || !ok {
		return
	}
	id := rand.Text()
	at := len(c.Argv) - len(attachCommand)
	argv := slices.Concat(c.Argv[:at], []string{"env", viewerEnv + "=" + id}, c.Argv[at:])
	if _, err := show(f, exec.Command(argv[0], argv[1:]...), cols, rows); err != nil {
		log.Printf("terminal of %s: %v", d.label(name), err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	d.box.exec(ctx, name, "", "sh", "-c", endViewer, "sh", id) // the agent may be off by now
}

// attachCommand is what runs in the container.
var attachCommand = []string{"tmux", "attach-session", "-t", "main"}

// show connects cmd's terminal with f until either ends. cut means that it was f.
func show(f *api.Frames, cmd *exec.Cmd, cols, rows uint16) (cut bool, err error) {
	tty, err := startInPty(cmd, cols, rows)
	if err != nil {
		return false, err
	}
	defer tty.Close()
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			kind, b, err := f.Receive()
			if err != nil {
				return
			}
			switch kind {
			case api.FrameData:
				if _, err := tty.Write(b); err != nil {
					return
				}
			case api.FrameSize:
				if cols, rows, ok := api.ParseSize(b); ok {
					resize(tty, cols, rows)
				}
			}
		}
	}()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		b := make([]byte, 16<<10)
		for {
			n, err := tty.Read(b)
			if n > 0 && f.Send(api.FrameData, b[:n]) != nil || err != nil {
				return
			}
		}
	}()
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	select {
	case <-exited:
		select { // what it still had to show
		case <-ended:
		case <-time.After(2 * time.Second):
		}
		code := byte(0)
		if !cmd.ProcessState.Success() {
			code = 1
		}
		f.Send(api.FrameEnd, []byte{code})
		return false, nil
	case <-gone:
	}
	cmd.Process.Kill()
	<-exited
	return true, nil
}

// upgrade takes the connection over from the HTTP server.
func upgrade(w http.ResponseWriter) (net.Conn, *bufio.Reader, error) {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, nil, err
	}
	conn.SetDeadline(time.Time{}) // the server's limits are for short calls
	if _, err := fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", api.TerminalUpgrade); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, rw.Reader, nil
}

// whileTrusted calls end once trusted no longer holds, until it is stopped: an
// open terminal must not outlive the link that allowed it.
func whileTrusted(trusted func() bool, end func()) (stop func()) {
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(trustInterval):
				if !trusted() {
					end()
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

// relay passes a terminal on between the command line here and a linked host.
func (l *links) relay(w http.ResponseWriter, r *http.Request, h linkedHost, path string) {
	auth, err := l.authority()
	if err != nil {
		reply(w, nil, err)
		return
	}
	c, err := l.client(h)
	if err != nil {
		reply(w, nil, err)
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+net.JoinHostPort(h.Addr, strconv.Itoa(h.Port))+path, nil)
	if err != nil {
		reply(w, nil, err)
		return
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", api.TerminalUpgrade)
	slow := time.AfterFunc(20*time.Second, cancel)
	resp, err := c.Do(req)
	if !slow.Stop() && err == nil {
		resp.Body.Close()
		err = context.Canceled
	}
	if err != nil {
		status(w, http.StatusBadGateway, fmt.Errorf("%s cannot be reached", h.Name))
		return
	}
	defer resp.Body.Close()
	far, ok := resp.Body.(io.ReadWriteCloser)
	if !ok || resp.StatusCode != http.StatusSwitchingProtocols {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		err := l.unknownCall(h, resp.StatusCode)
		if err == nil {
			err = errors.New(message(b, resp.StatusCode))
		}
		reply(w, nil, err)
		return
	}
	near, buf, err := upgrade(w)
	if err != nil {
		return
	}
	defer near.Close()
	end := func() { near.Close(); far.Close() }
	defer whileTrusted(func() bool { return l.stillLinked(h.ID, auth) }, end)()
	both := make(chan struct{}, 2)
	go func() { io.Copy(far, buf); end(); both <- struct{}{} }()
	go func() { io.Copy(near, far); end(); both <- struct{}{} }()
	<-both
	<-both
}

// trusts reports whether a call comes from a host that may give commands now.
func (l *links) trusts(r *http.Request) bool {
	return l.proved(r) && l.refuses(peerID(r), "") == nil
}

// stillLinked is the same for a host that was called with a.
func (l *links) stillLinked(id string, a *authority) bool {
	now, err := l.authority()
	if err != nil || now != a || l.refuses(id, "") != nil {
		return false
	}
	return slices.ContainsFunc(l.known(), func(h linkedHost) bool { return h.ID == id })
}

func (l *links) nameOf(id string) string {
	for _, h := range l.known() {
		if h.ID == id {
			return h.Name
		}
	}
	return "a linked host"
}
