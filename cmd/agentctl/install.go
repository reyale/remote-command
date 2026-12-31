package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/reyale/remote-command/internal/api"
	"github.com/reyale/remote-command/internal/daemon"
)

// ---- Checks before anything is changed

type severity int

const (
	fine severity = iota
	warning
	stops
)

type check struct {
	severity  severity
	text, fix string
}

// machine is what the checks look at, so that tests can make one up.
type machine struct {
	uid     int
	home    string // of the user
	path    string // $PATH
	run     func(name string, args ...string) (stdout, stderr string, err error)
	has     func(program string) bool
	free    func(dir string) (gb float64, ok bool)
	reach   func(url string) error
	listens func(addr string) bool             // whether some program does
	work    func() (under []api.Work, up bool) // of the daemon that runs now
}

const (
	imageGB  = 5.0 // what building the standard image takes at most
	roomGB   = 15.0
	userUnit = "agentctl.service"
)

// Where the standard image is made from. All are needed to build it.
var sources = []string{"https://registry-1.docker.io/v2/", "https://deb.debian.org/", "https://claude.ai/install.sh",
	"https://chatgpt.com/codex/install.sh", "https://antigravity.google/cli/install.sh"}

// preflight finds all problems at once. needImage tells that the standard image is
// not there yet.
func (m machine) preflight() (out []check, needImage bool) {
	add := func(s severity, fix, f string, a ...any) { out = append(out, check{s, fmt.Sprintf(f, a...), fix}) }

	if m.uid == 0 {
		add(stops, "run it as the user who will own the agents, without sudo", "This is root, but agents run as an ordinary user")
	}
	if !m.has("systemctl") {
		add(stops, "", "There is no systemd here, which keeps the daemon running")
	} else if _, _, err := m.run("systemctl", "--user", "show-environment"); err != nil {
		add(stops, "log in to this account directly, on the desktop or over ssh, and not with su or sudo", "Your systemd user session does not answer")
	} else {
		add(fine, "", "systemd runs services for you")
	}
	if m.has("git") {
		add(fine, "", "git is installed")
	} else {
		add(stops, "install git with your package manager", "git is missing")
	}

	needImage = true
	if !m.has("docker") {
		add(stops, "https://docs.docker.com/engine/install/", "Docker is missing")
	} else if s, serr, err := m.run("docker", "info", "--format", "{{.ServerVersion}}|{{.MemoryLimit}}|{{.CPUCfsQuota}}|{{.DockerRootDir}}|{{.OperatingSystem}}|{{.SecurityOptions}}"); err != nil || strings.HasPrefix(s, "|") {
		if strings.Contains(strings.ToLower(serr), "permission denied") {
			add(stops, "sudo usermod -aG docker $USER, then log out and in again (this lets you act as root through Docker)", "You may not use Docker")
		} else {
			add(stops, "sudo systemctl enable --now docker", "Docker does not answer")
		}
	} else {
		f := append(strings.Split(s, "|"), make([]string, 6)...)
		add(fine, "", "Docker %s answers", f[0])
		if f[1] != "true" || f[2] != "true" {
			add(warning, "", "Docker cannot limit memory or CPUs here, so agents could use the whole host")
		}
		if strings.Contains(f[5], "rootless") || strings.Contains(f[5], "userns") {
			add(warning, "", "Docker gives containers other user IDs here. Agents may be unable to write to their folders; this is not tested")
		}
		if strings.Contains(f[4], "Docker Desktop") {
			add(warning, "https://docs.docker.com/engine/install/", "This is Docker Desktop, which is not tested and stops when you log out")
		}
		_, _, err := m.run("docker", "image", "inspect", daemon.DefaultImage)
		needImage = err != nil
		if gb, ok := m.free(f[3]); ok {
			switch {
			case needImage && gb < imageGB:
				add(stops, "docker system df shows what Docker could free", "Only %.0f GB is free for Docker, and the image for agents takes up to %.0f GB to build", gb, imageGB)
			case gb < roomGB:
				add(warning, "docker system df shows what Docker could free", "Only %.0f GB is free for Docker", gb)
			default:
				add(fine, "", "%.0f GB is free for Docker", gb)
			}
		}
	}
	if needImage {
		errs := make([]error, len(sources))
		var all sync.WaitGroup
		for i, u := range sources {
			all.Go(func() { errs[i] = m.reach(u) })
		}
		all.Wait()
		bad := false
		for i, err := range errs {
			if err != nil {
				bad = true
				add(stops, "check the connection, and any proxy or firewall", "The image for agents needs %s, which does not answer: %v", sources[i], err)
			}
		}
		if !bad {
			add(fine, "", "What the image for agents is made from can be downloaded")
		}
	}

	bin := filepath.Join(m.home, ".local", "bin")
	if !slices.Contains(filepath.SplitList(m.path), bin) {
		add(warning, `add this to ~/.profile: PATH="$HOME/.local/bin:$PATH"`, "%s is not in your PATH", bin)
	}
	work, up := m.work()
	if up {
		add(fine, "", "agentctl runs here already, so this is an update")
	} else if m.listens(daemon.DefaultWebAddr) {
		add(warning, "", "Another program uses port %s, so the website and links to other hosts will not work", strings.TrimPrefix(daemon.DefaultWebAddr, ":"))
	}
	for _, w := range work {
		if w.Ended.IsZero() {
			add(stops, "try again when it is done", "Updating would interrupt a %s: %s", w.Kind, w.Name)
		}
	}
	return out, needImage
}

func thisMachine(c *api.Client, home string) machine {
	return machine{
		uid: os.Getuid(), home: home, path: os.Getenv("PATH"),
		run: func(name string, args ...string) (string, string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			var out, serr strings.Builder
			p := exec.CommandContext(ctx, name, args...)
			p.Stdout, p.Stderr = &out, &serr
			err := p.Run()
			return strings.TrimSpace(out.String()), serr.String(), err
		},
		has: func(program string) bool { _, err := exec.LookPath(program); return err == nil },
		free: func(dir string) (float64, bool) {
			var st syscall.Statfs_t
			err := syscall.Statfs(dir, &st)
			return float64(st.Bavail) * float64(st.Bsize) / (1 << 30), err == nil
		},
		reach: func(url string) error {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
			if err != nil {
				return err
			}
			resp, err := http.DefaultClient.Do(r)
			if err != nil {
				return errors.Unwrap(err) // without the address again
			}
			resp.Body.Close()
			if resp.StatusCode >= 500 {
				return errors.New(resp.Status)
			}
			return nil // it may want a login or a browser, but it is there
		},
		listens: func(addr string) bool {
			l, err := net.Listen("tcp", addr)
			if err != nil {
				return errors.Is(err, syscall.EADDRINUSE)
			}
			l.Close()
			return false
		},
		work: func() (ws []api.Work, up bool) {
			var ns []api.Node
			if c.Do("GET", "/v1/nodes", nil, &ns) != nil {
				return nil, false
			}
			c.Do("GET", "/v1/work", nil, &ws) // an old daemon does not know it
			return ws, true
		},
	}
}

func show(w io.Writer, cs []check) (stopped int) {
	for _, c := range cs {
		fmt.Fprintf(w, "  %s  %s\n", [...]string{"ok", "--", "!!"}[c.severity], c.text)
		if c.fix != "" {
			fmt.Fprintf(w, "      -> %s\n", c.fix)
		}
		if c.severity == stops {
			stopped++
		}
	}
	return stopped
}

// ---- Installing

func install(args []string) error {
	f := flag.NewFlagSet("install", flag.ContinueOnError)
	only := f.Bool("check", false, "only look whether it would work")
	if err := f.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil || f.NArg() > 0 {
		return errors.New("usage: agentctl install [--check]")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	os.Unsetenv("AGENTCTL_HOME") // the service does not have it
	state, err := api.Home()
	if err != nil {
		return err
	}
	c := api.NewClient(api.Socket(state))

	fmt.Println("Checking this host")
	cs, needImage := thisMachine(c, home).preflight()
	if n := show(os.Stdout, cs); n > 0 {
		return fmt.Errorf("nothing was changed; put right what is marked !! (%d) and run this again", n)
	}
	if *only {
		fmt.Println("agentctl can be installed here. Nothing was changed.")
		return nil
	}

	fmt.Println("Installing")
	target := filepath.Join(home, ".local", "bin", "agentctl")
	conf, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	unit := filepath.Join(conf, "systemd", "user", userUnit)
	oldUnit, unitErr := os.ReadFile(unit)
	putBack, err := putProgram(target)
	if err != nil {
		return err
	}
	fmt.Printf("  ok  The program is %s\n", target)
	if err := startService(c, unit, target); err != nil {
		said := journal()
		if unitErr != nil { // there was no agentctl before
			exec.Command("systemctl", "--user", "disable", "--now", userUnit).Run()
			return fmt.Errorf("%w. It is turned off again. It said:\n%s", err, said)
		}
		back := putBack()
		if back == nil {
			back = os.WriteFile(unit, oldUnit, 0o644)
		}
		if back == nil {
			exec.Command("systemctl", "--user", "daemon-reload").Run()
			back = exec.Command("systemctl", "--user", "restart", userUnit).Run()
		}
		if back != nil {
			return fmt.Errorf("%w, and going back to the version from before failed: %v. It said:\n%s", err, back, said)
		}
		return fmt.Errorf("%w, so the version from before runs again. The new one said:\n%s", err, said)
	}
	fmt.Println("  ok  The daemon runs and answers")
	if !lingers() {
		// For yourself this often needs no password.
		exec.Command("loginctl", "--no-ask-password", "enable-linger").Run()
	}
	if needImage {
		fmt.Println("Building the image for agents. This takes some minutes.")
		if err := imageUpdate(); err != nil {
			return fmt.Errorf("agentctl is installed, but %w\nTry again with: agentctl image update", err)
		}
	}
	fmt.Println("Checking the result")
	doctor(c, true) // its findings do not undo the installation
	fmt.Println("Done. Add an agent with: agentctl add NAME --type claude --repo PATH_OR_URL")
	return nil
}

// putProgram copies this program to its place, and returns how to put the old one back.
func putProgram(target string) (putBack func() error, err error) {
	nothing := func() error { return nil }
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return nil, err
	}
	if to, err := filepath.EvalSymlinks(target); err == nil && to == exe {
		return nothing, nil // it is in place
	}
	b, err := os.ReadFile(exe)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, err
	}
	old, err := os.ReadFile(target)
	if errors.Is(err, os.ErrNotExist) {
		return nothing, replaceFile(target, b)
	} else if err != nil {
		return nil, err
	}
	if err := replaceFile(target+".previous", old); err != nil {
		return nil, err
	}
	return func() error { return replaceFile(target, old) }, replaceFile(target, b)
}

// replaceFile puts a program in place in one go, also while the old one runs.
func replaceFile(path string, b []byte) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, b, 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// startService makes the daemon a service of this user and waits until it answers.
func startService(c *api.Client, unit, exe string) error {
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		return err
	}
	text := fmt.Sprintf(`[Unit]
Description=agentctl daemon

[Service]
ExecStart="%s" daemon run
Restart=always
RestartSec=2

[Install]
WantedBy=default.target
`, exe)
	if err := os.WriteFile(unit, []byte(text), 0o644); err != nil {
		return err
	}
	for _, a := range [][]string{{"daemon-reload"}, {"enable", userUnit}, {"restart", userUnit}} {
		if out, err := exec.Command("systemctl", append([]string{"--user"}, a...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl --user %s: %v %s", a[0], err, strings.TrimSpace(string(out)))
		}
	}
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		var ns []api.Node
		if c.Do("GET", "/v1/nodes", nil, &ns) == nil {
			return nil
		}
	}
	return errors.New("the daemon does not start")
}

func journal() string {
	out, _ := exec.Command("journalctl", "--user", "-u", userUnit, "-t", "agentctl", "-n", "5", "--no-pager", "-o", "cat").Output()
	return string(out)
}

func lingers() bool {
	out, err := exec.Command("loginctl", "show-user", strconv.Itoa(os.Getuid()), "-p", "Linger", "--value").Output()
	return err == nil && strings.TrimSpace(string(out)) == "yes"
}
