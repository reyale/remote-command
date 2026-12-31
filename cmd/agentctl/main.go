// Command agentctl manages Claude, Codex and Antigravity agents.
package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/reyale/remote-command/images/base"
	"github.com/reyale/remote-command/internal/api"
	"github.com/reyale/remote-command/internal/daemon"
)

const usage = `agentctl manages Claude, Codex and Antigravity agents in containers.

  agentctl ls
  agentctl top                    how busy nodes and agents are
  agentctl add NAME --type claude|codex|agy (--repo PATH_OR_URL | --dir FOLDER)
                    [--account | --api-key] [--memory 12g] [--cpus 6] [--image NAME]
                                  signs in and turns it on
  agentctl setup NAME [--account | --api-key]
                                  sign in again, or change how
  agentctl on | off | restart NAME
  agentctl attach NAME            leave it running with Ctrl-b, then d
  agentctl logs NAME
  agentctl job NAME "WHAT TO DO" [--new] [--wait] [--hours 12]
                                  turn it on, have it do this, and turn it off again;
                                  --new does it in a fresh conversation
  agentctl job NAME               its latest job, with the agent's last message
  agentctl new NAME               start a fresh conversation, keep the old one
  agentctl sessions NAME          list its conversations
  agentctl resume NAME ID         go back to one (these three: Claude only)
  agentctl set NAME [--memory 12g] [--cpus 6] [--image NAME]
  agentctl migrate NAME NODE      move it to another node, with its login,
                                  conversations and files
  agentctl remove NAME            keeps its login, conversations and files
  agentctl remove NAME --purge    deletes them too, after asking
  agentctl doctor                 look for problems on all nodes
  agentctl image ls               images on all nodes, and who uses them
  agentctl image edit NAME [--file FILE]
                                  write a recipe that adds to the standard image;
                                  linked hosts get it too
  agentctl image show | rm NAME   show or delete a recipe
  agentctl image build NAME       build now, if out of date; agents that are turned
                                  on or restarted also do this
  agentctl image log NAME         output of the last build
  agentctl image update           build the standard image with current CLIs
  agentctl web                    show the website's addresses
  agentctl web password           set its password, which turns it on
  agentctl web off
  agentctl token add | rm NAME    let a program, such as a scheduler, use the REST API
  agentctl token ls
  agentctl notify                 show where notifications go
  agentctl notify URL [--token]   send them to an ntfy topic, for all linked hosts;
                                  without a topic in the URL, a secret one is made up
  agentctl notify test | off
  agentctl nodes                  where agents can run: hosts and Kubernetes clusters
  agentctl hosts link             print a code that lets another host join
  agentctl hosts join CODE        run on the other host
  agentctl cluster ls | rm NAME   Kubernetes clusters that this host manages; those
                                  that run on it are found by themselves
  agentctl cluster add NAME [--kubeconfig FILE] [--context NAME] [--registry ADDRESS]
                                  agents there are NAME/AGENT; -h shows more options
  agentctl fetch CLUSTER/AGENT    bring its commits into the repository you are in
  agentctl hosts leave            unlink this host
  agentctl hosts forget NAME      take a host that is gone off the list
  agentctl hosts new-key          shut out all other hosts; link them again after
  agentctl daemon install | run
  agentctl version                of this command; nodes shows every host's

A node is a host or a Kubernetes cluster. An agent on another one is NODE/NAME, as
in: agentctl off robo/blog
On another host, add and setup go over ssh, and paths are on that host.
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			fmt.Fprintln(os.Stderr, "agentctl:", err)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(usage)
		return nil
	}
	home, err := api.Home()
	if err != nil {
		return err
	}
	c := api.NewClient(api.Socket(home))
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "ls":
		return list(c)
	case "version", "--version":
		v := daemon.Version()
		fmt.Printf("agentctl %s, protocol %d\n", cmp.Or(v.Build, "unknown"), v.Protocol)
		return nil
	case "daemon":
		return daemonCmd(home, rest)
	case "nodes":
		if len(rest) > 0 {
			return errors.New("usage: agentctl nodes; to add one, see: agentctl hosts link, and agentctl cluster add")
		}
		return nodes(c)
	case "hosts":
		return hosts(c, rest)
	case "doctor":
		return doctor(c)
	case "top":
		return top(c)
	case "cluster":
		return clusterCmd(c, rest)
	case "notify":
		return notify(c, rest)
	case "token":
		return token(c, rest)
	case "web":
		return web(c, rest)
	case "image":
		return image(c, rest)
	}
	verbs := map[string]func(*api.Client, string, []string) error{
		"add": add, "setup": setup, "attach": attach, "logs": logs, "set": set, "remove": remove,
		"new": newSession, "fetch": fetch, "migrate": migrate, "job": job, "sessions": sessions, "resume": resume,
		"on":      starting(change("PUT", "state", api.StateRequest{State: "on"}, "is on")),
		"off":     change("PUT", "state", api.StateRequest{State: "off"}, "is off"),
		"restart": starting(change("POST", "restart", nil, "restarted")),
	}
	f, ok := verbs[cmd]
	if !ok {
		return fmt.Errorf("unknown command %q; see agentctl help", cmd)
	}
	if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
		return fmt.Errorf("usage: agentctl %s NAME", cmd)
	}
	name := rest[0]
	if node, n, ok := strings.Cut(name, "/"); ok {
		h, err := findNode(c, node)
		if err != nil {
			return err
		}
		if h.Self {
			name = n
		} else if h.Kind == "k8s" && h.Via == "" {
			// This host manages it.
		} else if h.Kind == "k8s" && cmd == "fetch" {
			return fmt.Errorf("%s is managed by %s; run this there", node, h.Via)
		} else if cmd == "attach" && canShow(c, h) {
			return attachFar(c, name, rest[1:])
		} else if h.Kind == "k8s" && (cmd == "add" || cmd == "setup" || cmd == "attach") {
			// That host may know it by a shorter name.
			return overSSH(h.Via, append([]string{cmd, strings.TrimPrefix(name, h.Via+".")}, rest[1:]...))
		} else if cmd == "add" || cmd == "setup" || cmd == "attach" {
			return overSSH(node, append([]string{cmd, n}, rest[1:]...))
		}
	}
	return f(c, name, rest[1:])
}

// starting is for commands that build the agent's image first if it is out of date.
func starting(f func(*api.Client, string, []string) error) func(*api.Client, string, []string) error {
	return func(c *api.Client, name string, rest []string) error {
		if err := f(c, name, rest); err != nil {
			return err
		}
		var a api.Agent
		if c.Do("GET", api.AgentPath(name, ""), nil, &a) == nil && a.Building {
			node, _, ok := strings.Cut(name, "/")
			if ok {
				a.Image = node + "/" + a.Image
			}
			fmt.Printf("Its image is being built first; to follow that: agentctl image build %s\n", a.Image)
		}
		return nil
	}
}

func remove(c *api.Client, name string, args []string) error {
	f := flag.NewFlagSet("remove", flag.ContinueOnError)
	purge := f.Bool("purge", false, "also delete its login, conversations and clone")
	yes := f.Bool("yes", false, "with --purge: do not ask")
	if err := parse(f, args); err != nil {
		return err
	}
	if !*purge {
		return change("DELETE", "", nil, "removed; its login, conversations and files are kept")(c, name, nil)
	}
	var p api.Doomed
	if err := c.Do("GET", api.AgentPath(name, "purge"), nil, &p); err != nil {
		return err
	}
	fmt.Printf("This deletes %s for good, with its login and conversations.\n", name)
	if !p.DeletesDir {
		fmt.Println("Its folder is not deleted:", p.Dir)
	} else {
		fmt.Println("It also deletes its folder:", p.Dir)
		if p.Unchecked != "" {
			fmt.Println("  Could not check it for unsaved work:", p.Unchecked)
		} else if p.Changes == 0 && p.CommitCount == 0 {
			fmt.Println("  Everything in it is committed and exists elsewhere.")
		}
		if p.Changes > 0 {
			fmt.Printf("  Files with changes that are not committed: %d\n", p.Changes)
		}
		if p.CommitCount > 0 {
			fmt.Printf("  Commits that you have not fetched: %d\n", p.CommitCount)
			for _, s := range p.Commits {
				fmt.Println("   ", s)
			}
			if n := p.CommitCount - len(p.Commits); n > 0 {
				fmt.Printf("    and %d more\n", n)
			}
		}
	}
	if !*yes {
		if !interactive() {
			return errors.New("nothing was deleted; without a terminal, --purge needs --yes")
		}
		s, err := ask(bufio.NewReader(os.Stdin), "Type the agent's name to delete it: ")
		if _, short, ok := strings.Cut(name, "/"); err != nil || (s != name && !(ok && s == short)) {
			return errors.New("nothing was deleted")
		}
	}
	if err := c.Do("POST", api.AgentPath(name, "purge"), api.PurgeRequest{Check: p.Check}, nil); err != nil {
		return err
	}
	fmt.Println(name, "deleted")
	return nil
}

func newSession(c *api.Client, name string, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected %q", args[0])
	}
	if err := c.Do("PUT", api.AgentPath(name, "session"), api.SessionRequest{}, nil); err != nil {
		return err
	}
	fmt.Printf("%s has a fresh conversation; the old one is in: agentctl sessions %s\n", name, name)
	return nil
}

func resume(c *api.Client, name string, args []string) error {
	if len(args) != 1 || args[0] == "" {
		return fmt.Errorf("usage: agentctl resume NAME ID, with an ID from: agentctl sessions %s", name)
	}
	var s api.Session
	if err := c.Do("PUT", api.AgentPath(name, "session"), api.SessionRequest{ID: args[0]}, &s); err != nil {
		return err
	}
	fmt.Printf("%s is back in %s  %s\n", name, s.ID[:8], s.Title)
	return nil
}

func sessions(c *api.Client, name string, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected %q", args[0])
	}
	var ss []api.Session
	if err := c.Do("GET", api.AgentPath(name, "sessions"), nil, &ss); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "ID\tLAST USED\tTITLE")
	current := false
	for _, s := range ss {
		if s.Title == "" {
			s.Title = "(no title)"
		}
		if s.Current {
			s.Title, current = s.Title+"  <- current", true
		}
		fmt.Fprintf(w, "%.8s\t%s\t%s\n", s.ID, s.Updated.Format("2006-01-02 15:04"), s.Title)
	}
	w.Flush()
	if !current {
		fmt.Println("The current conversation is new and has no messages yet.")
	}
	return nil
}

func doctor(c *api.Client) error {
	var hs []api.Node
	if err := c.Do("GET", "/v1/nodes", nil, &hs); err != nil {
		return err
	}
	problems := 0
	for _, h := range hs {
		if !h.Self && !h.Linked {
			continue
		}
		fmt.Println(h.Name)
		var fs []api.Finding
		if !h.Self && h.Status != "online" {
			// It may just be asleep, so this is not counted as a problem.
			fmt.Printf("  --  This node is %s, so it was not checked\n", h.Status)
		} else if err := c.Do("GET", "/v1/nodes/"+url.PathEscape(h.ID)+"/doctor", nil, &fs); err != nil {
			fs = []api.Finding{{Text: "Could not check: " + err.Error()}}
		}
		if h.Outdated {
			fs = append(fs, api.Finding{Text: "It is behind: another linked host runs a newer agentctl than its " + cmp.Or(h.Version.Build, "unknown"),
				Fix: "install the newer agentctl there, then: systemctl --user restart agentctl"})
		}
		for _, f := range fs {
			mark := "ok"
			if !f.OK {
				mark = "!!"
				problems++
			}
			fmt.Printf("  %s  %s\n", mark, f.Text)
			if f.Fix != "" {
				fmt.Printf("      %s\n", f.Fix)
			}
		}
	}
	switch problems {
	case 0:
		fmt.Println("No problems found.")
		return nil
	case 1:
		return errors.New("1 thing needs attention")
	}
	return fmt.Errorf("%d things need attention", problems)
}

// canShow reports whether the host with an agent on h can pass its terminal on.
func canShow(c *api.Client, h api.Node) bool {
	if h.Via != "" {
		var err error
		if h, err = findNode(c, h.Via); err != nil {
			return false
		}
	}
	return h.Version != nil && h.Version.Protocol >= api.TerminalProtocol
}

func findNode(c *api.Client, name string) (api.Node, error) {
	var hs []api.Node
	if err := c.Do("GET", "/v1/nodes", nil, &hs); err != nil {
		return api.Node{}, err
	}
	for _, h := range hs {
		if h.Name == name && (h.Self || h.Linked) {
			return h, nil
		}
	}
	return api.Node{}, fmt.Errorf("no node called %q; see: agentctl nodes", name)
}

// overSSH runs a command that needs a terminal on another host. The owner's own
// ssh login is used, and nothing the other host sent is run here.
func overSSH(host string, args []string) error {
	path, err := exec.LookPath("ssh")
	if err != nil {
		return err
	}
	// Programs in these folders are often not found over ssh.
	remote := `PATH="$HOME/.local/bin:$HOME/go/bin:$PATH" exec agentctl`
	for _, a := range args {
		remote += " " + quote(a)
	}
	argv := []string{"ssh"}
	if interactive() {
		argv = append(argv, "-t")
	}
	return syscall.Exec(path, append(argv, "--", host, remote), os.Environ())
}

// quote makes s a single word for the shell.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func change(method, sub string, body any, done string) func(*api.Client, string, []string) error {
	return func(c *api.Client, name string, rest []string) error {
		if len(rest) > 0 {
			return fmt.Errorf("unexpected %q", rest[0])
		}
		if err := c.Do(method, api.AgentPath(name, sub), body, nil); err != nil {
			return err
		}
		fmt.Println(name, done)
		return nil
	}
}

func list(c *api.Client) error {
	var hs []api.NodeAgents
	if err := c.Do("GET", "/v1/all", nil, &hs); err != nil {
		return err
	}
	var as []api.Agent
	var notes []string
	for _, h := range hs {
		switch {
		case h.Error != "" && h.Self:
			return errors.New(h.Error)
		case h.Error != "":
			notes = append(notes, h.Name+": "+h.Error)
		case !h.Self && h.Status != "online":
			s := h.Name + " is " + h.Status
			if len(h.Agents) > 0 {
				s += "; its agents are shown as last known"
			}
			notes = append(notes, s)
		}
		for _, a := range h.Agents {
			if a.Activity != "" {
				a.State = a.Activity
			}
			if !h.Self {
				a.Name = h.Name + "/" + a.Name
				if h.Status != "online" {
					a.State += "?"
				}
			}
			as = append(as, a)
		}
	}
	defer func() {
		for _, n := range notes {
			fmt.Println(n)
		}
	}()
	if len(as) == 0 {
		fmt.Println("No agents yet. Add one with: agentctl add NAME --type claude --repo PATH")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tTYPE\tIMAGE\tSTATE\tSIGN-IN\tREMOTE CONTROL\tMEMORY\tCPUS\tFOLDER")
	for _, a := range as {
		auth, rc := a.Auth, "no"
		if auth == "" {
			auth, rc = "-", "-"
		} else if a.RemoteControl {
			rc = "yes"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%.3gg\t%g\t%s\n",
			a.Name, a.Type, cmp.Or(a.Image, "-"), a.State, auth, rc, float64(a.MemoryMB)/1024, a.CPUs, a.Dir)
	}
	return w.Flush()
}

// memory parses "12g", "512m" or a plain number of megabytes.
func memory(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	num, mult := strings.ToLower(s), 1.0
	if n, ok := strings.CutSuffix(num, "g"); ok {
		num, mult = n, 1024
	} else if n, ok := strings.CutSuffix(num, "m"); ok {
		num = n
	}
	v, err := strconv.ParseFloat(num, 64)
	if err != nil || !(v > 0 && v < 1e9) {
		return 0, fmt.Errorf("%q is not a memory size; try 12g or 512m", s)
	}
	return int64(v * mult), nil
}

func parse(f *flag.FlagSet, args []string) error {
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return fmt.Errorf("unexpected %q", f.Arg(0))
	}
	return nil
}

func add(c *api.Client, name string, args []string) error {
	f := flag.NewFlagSet("add", flag.ContinueOnError)
	typ := f.String("type", "", "claude, codex or agy")
	repo := f.String("repo", "", "repository to clone for the agent")
	dir := f.String("dir", "", "share this folder instead of making a clone")
	mem := f.String("memory", "", "memory limit (default: half the host)")
	cpus := f.Float64("cpus", 0, "CPU limit (default: half the host)")
	image := f.String("image", "", "image, from agentctl image ls (default: the standard one)")
	how := signInFlags(f)
	if err := parse(f, args); err != nil {
		return err
	}
	if err := how.check(); err != nil {
		return err
	}
	q := api.AddRequest{Name: name, Type: *typ, Repo: *repo, Dir: *dir, CPUs: *cpus, Image: *image}
	var err error
	if q.MemoryMB, err = memory(*mem); err != nil {
		return err
	}
	// The daemon has its own working folder, so send full paths.
	if st, e := os.Stat(q.Repo); q.Repo != "" && e == nil && st.IsDir() {
		if q.Repo, err = filepath.Abs(q.Repo); err != nil {
			return err
		}
	}
	if q.Dir != "" {
		if q.Dir, err = filepath.Abs(q.Dir); err != nil {
			return err
		}
	}
	path := "/v1/agents"
	if node, n, ok := strings.Cut(name, "/"); ok { // in a cluster
		path, q.Name = "/v1/nodes/"+url.PathEscape(node)+"/agents", n
	}
	if err := c.Do("POST", path, q, nil); err != nil {
		return err
	}
	var a api.Agent
	if err := c.Do("GET", api.AgentPath(name, ""), nil, &a); err != nil {
		return err
	}
	a.Name = name
	fmt.Printf("Added %s, working in %s\n", name, a.Dir)
	if a.Auth == "" { // an agent that was removed and added back is still signed in
		if err := signIn(c, a, how); err != nil {
			return fmt.Errorf("%w\n%s was added but is not signed in; to finish, run: agentctl setup %s, then agentctl on %s", err, name, name, name)
		}
	}
	return change("PUT", "state", api.StateRequest{State: "on"}, "is on; open it with: agentctl attach "+name)(c, name, nil)
}

func isTerminal(f *os.File) bool {
	_, err := ioctlTermios(f.Fd())
	return err == nil
}

func ask(in *bufio.Reader, q string) (string, error) {
	fmt.Print(q)
	s, err := in.ReadString('\n')
	return strings.ToLower(strings.TrimSpace(s)), err
}

// signInHow is the owner's choice of sign-in, as given by flags.
type signInHow struct{ account, key, trust *bool }

func signInFlags(f *flag.FlagSet) signInHow {
	return signInHow{
		f.Bool("account", false, "sign in with a vendor account (allows remote control)"),
		f.Bool("api-key", false, "use an API key (no remote control)"),
		f.Bool("trust", false, "trust the agent's folder without asking"),
	}
}

func (h signInHow) check() error {
	if *h.account && *h.key {
		return errors.New("choose either --account or --api-key")
	}
	if !interactive() && (!*h.trust || *h.account == *h.key) {
		return errors.New("without a terminal, signing in needs --trust and either --account or --api-key")
	}
	return nil
}

func interactive() bool { return isTerminal(os.Stdin) && isTerminal(os.Stdout) }

func setup(c *api.Client, name string, args []string) error {
	f := flag.NewFlagSet("setup", flag.ContinueOnError)
	how := signInFlags(f)
	if err := parse(f, args); err != nil {
		return err
	}
	if err := how.check(); err != nil {
		return err
	}
	var a api.Agent
	if err := c.Do("GET", api.AgentPath(name, ""), nil, &a); err != nil {
		return err
	}
	a.Name = name
	if err := signIn(c, a, how); err != nil {
		return err
	}
	fmt.Printf("%s is signed in. Next: agentctl on %s\n", name, name)
	return nil
}

func signIn(c *api.Client, a api.Agent, how signInHow) error {
	name, account, key, trust := a.Name, how.account, how.key, how.trust
	in := bufio.NewReader(os.Stdin)
	if !*account && !*key {
		s, err := ask(in, "Sign in with:\n  1) a vendor account, which allows remote control from your phone\n  2) an API key, terminal only\nChoose 1 or 2: ")
		if err != nil {
			return err
		}
		switch s {
		case "1":
			*account = true
		case "2":
			*key = true
		default:
			return errors.New("setup cancelled")
		}
	}
	auth := api.AuthAPIKey
	if *account {
		auth = api.AuthAccount
	}
	node, _, cluster := strings.Cut(name, "/")
	if !cluster {
		node = ""
	}
	if cluster || a.Image != "base" && !strings.ContainsAny(a.Image, "/:") {
		if err := buildImage(c, node, a.Image, false); err != nil {
			return err
		}
	}
	// Check with the daemon first, so nobody answers questions for nothing.
	var cmd api.Command
	if err := c.Do("GET", api.AgentPath(name, "setup")+"?auth="+auth, nil, &cmd); err != nil {
		return err
	}
	if !*trust {
		q := fmt.Sprintf("Let %s work in %s and use the settings and hooks in it", a.Type, a.Dir)
		if *account {
			q += ", and be controlled remotely from your account"
		}
		if s, err := ask(in, q+"? [y/N] "); err != nil || (s != "y" && s != "yes") {
			return errors.New("setup cancelled")
		}
	}
	argv := cmd.Argv
	if interactive() {
		if i := slices.Index(argv, "-i"); i > 0 {
			argv[i] = "-it"
		}
	}
	p := exec.Command(argv[0], argv[1:]...)
	p.Stdin, p.Stdout, p.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := p.Run(); err != nil {
		return fmt.Errorf("sign-in did not finish: %v", err)
	}
	return c.Do("PUT", api.AgentPath(name, "auth"), api.AuthRequest{Auth: auth}, nil)
}

func attach(c *api.Client, name string, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected %q", args[0])
	}
	var cmd api.Command
	if err := c.Do("GET", api.AgentPath(name, "attach"), nil, &cmd); err != nil {
		return err
	}
	if len(cmd.Argv) == 0 {
		next := "on"
		if cmd.State == "needs setup" {
			next = "setup"
		}
		return fmt.Errorf("%s: %s; try: agentctl %s %s", name, cmd.State, next, name)
	}
	if !isTerminal(os.Stdin) || !isTerminal(os.Stdout) {
		return errors.New("attach needs a terminal")
	}
	path, err := exec.LookPath(cmd.Argv[0])
	if err != nil {
		return err
	}
	return syscall.Exec(path, cmd.Argv, os.Environ())
}

func logs(c *api.Client, name string, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected %q", args[0])
	}
	var s string
	if err := c.Do("GET", api.AgentPath(name, "logs"), nil, &s); err != nil {
		return err
	}
	fmt.Println(strings.TrimRight(s, "\n"))
	return nil
}

func set(c *api.Client, name string, args []string) error {
	f := flag.NewFlagSet("set", flag.ContinueOnError)
	mem := f.String("memory", "", "memory limit")
	cpus := f.Float64("cpus", 0, "CPU limit")
	image := f.String("image", "", "image, from agentctl image ls")
	if err := parse(f, args); err != nil {
		return err
	}
	mb, err := memory(*mem)
	if err != nil {
		return err
	}
	if mb == 0 && *cpus == 0 && *image == "" {
		return errors.New("give --memory, --cpus or --image")
	}
	if *image != "" {
		if err := c.Do("PUT", api.AgentPath(name, "image"), api.ImageRequest{Image: *image}, nil); err != nil {
			return err
		}
		fmt.Printf("%s uses the image %s from its next restart\n", name, *image)
		if mb == 0 && *cpus == 0 {
			return nil
		}
	}
	if err := c.Do("PUT", api.AgentPath(name, "limits"), api.LimitsRequest{MemoryMB: mb, CPUs: *cpus}, nil); err != nil {
		return err
	}
	fmt.Println(name, "updated")
	return nil
}

func hosts(c *api.Client, args []string) error {
	if len(args) > 0 {
		return hostCmd(c, args)
	}
	return nodes(c)
}

// nodes lists where agents can run, and hosts that could be linked.
func nodes(c *api.Client) error {
	var hs []api.Node
	if err := c.Do("GET", "/v1/nodes", nil, &hs); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NODE\tKIND\tADDRESS\tSTATUS\tAGENTCTL\tLAST SEEN")
	for _, h := range hs {
		status, seen := h.Status, "now"
		if h.Degraded {
			status += ", low on disk"
		}
		if h.LastSeen.IsZero() {
			seen = "-"
		} else if ago := time.Since(h.LastSeen).Round(time.Second); ago > 15*time.Second {
			seen = ago.String() + " ago"
		}
		if h.Via != "" {
			h.Address = "through " + h.Via
		}
		kind := "host"
		if h.Kind == "k8s" {
			kind = "kubernetes"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", h.Name, kind, h.Address, status, version(h), seen)
	}
	return w.Flush()
}

func version(h api.Node) string {
	if h.Version == nil {
		return "-"
	}
	s := cmp.Or(h.Version.Build, "unknown")
	if h.Outdated {
		s += ", behind"
	}
	return s
}

func hostCmd(c *api.Client, args []string) error {
	switch {
	case len(args) == 1 && args[0] == "link":
		var k api.LinkCode
		if err := c.Do("POST", "/v1/link", nil, &k); err != nil {
			return err
		}
		fmt.Printf("On the other host, within %d minutes, run:\n\n  agentctl hosts join %s\n\n", int(time.Until(k.Expires).Round(time.Minute).Minutes()), k.Code)
		fmt.Println("The code works once. Linked hosts fully control each other's agents.")
	case len(args) == 2 && args[0] == "join":
		var name string
		if err := c.Do("POST", "/v1/join", api.JoinRequest{Code: args[1]}, &name); err != nil {
			return err
		}
		fmt.Println("Linked with", name)
	case len(args) == 1 && args[0] == "leave":
		if err := c.Do("POST", "/v1/leave", nil, nil); err != nil {
			return err
		}
		fmt.Println("This host is no longer linked. Its agents keep running.")
	case len(args) == 2 && args[0] == "forget":
		if err := c.Do("DELETE", "/v1/nodes/"+url.PathEscape(args[1]), nil, nil); err != nil {
			return err
		}
		fmt.Println(args[1], "is off the list. It still has the key; to shut it out, run: agentctl hosts new-key")
	case len(args) == 1 && args[0] == "new-key":
		if err := c.Do("POST", "/v1/new-key", nil, nil); err != nil {
			return err
		}
		fmt.Println("All other hosts are shut out. To link one again, run agentctl hosts leave on it, then join it with a new code.")
	default:
		return errors.New("usage: agentctl hosts [link | join CODE | leave | forget NAME | new-key]")
	}
	return nil
}

func top(c *api.Client) error {
	var hs []api.NodeAgents
	if err := c.Do("GET", "/v1/all", nil, &hs); err != nil {
		return err
	}
	gb := func(mb int64) string { return fmt.Sprintf("%.1f", float64(mb)/1024) }
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NODE\tCPU\tMEMORY\tDISK\tLOAD\tPROMISED TO AGENTS\tCONDITION")
	for _, h := range hs {
		m := h.Metrics
		if m == nil {
			s := h.Status
			if h.Self || s == "online" {
				s = "no figures yet"
			}
			if h.Kind == "k8s" && s == "no figures yet" {
				s = "no figures; it may have no metrics-server"
			}
			fmt.Fprintf(w, "%s\t-\t-\t-\t-\t-\t%s\n", h.Name, s)
			continue
		}
		var mb int64
		var cpus float64
		for _, a := range h.Agents {
			if a.On {
				mb, cpus = mb+a.MemoryMB, cpus+a.CPUs
			}
		}
		cond := "OK"
		if len(m.Conditions) > 0 {
			cond = strings.Join(m.Conditions, ", ")
		}
		disk, load := fmt.Sprintf("%.0f%%", m.DiskPercent), fmt.Sprintf("%.2f", m.Load)
		if h.Kind == "k8s" {
			disk, load = "-", "-"
		}
		fmt.Fprintf(w, "%s\t%.0f%% of %d\t%s of %s GB\t%s\t%s\t%g CPUs, %s GB\t%s\n",
			h.Name, m.CPUPercent, h.CPUs, gb(m.MemoryUsedMB), gb(m.MemoryMB), disk, load, cpus, gb(mb), cond)
	}
	fmt.Fprintln(w)
	w.Flush()
	fmt.Fprintln(w, "AGENT\tSTATE\tCPUS\tMEMORY")
	n := 0
	for _, h := range hs {
		for _, a := range h.Agents {
			if a.State != "running" || h.Metrics == nil {
				continue
			}
			if a.Activity != "" {
				a.State = a.Activity
			}
			if !h.Self {
				a.Name = h.Name + "/" + a.Name
			}
			n++
			fmt.Fprintf(w, "%s\t%s\t%.2f of %g\t%s of %s GB\n", a.Name, a.State, a.UsedCPUs, a.CPUs, gb(a.UsedMemoryMB), gb(a.MemoryMB))
		}
	}
	if n == 0 {
		fmt.Println("No agents are running.")
		return nil
	}
	return w.Flush()
}

func notify(c *api.Client, args []string) error {
	var s api.NotifySettings
	switch {
	case len(args) == 0:
		if err := c.Do("GET", "/v1/notify", nil, &s); err != nil {
			return err
		}
	case len(args) == 1 && args[0] == "test":
		if err := c.Do("POST", "/v1/notify/test", nil, nil); err != nil {
			return err
		}
		fmt.Println("Sent. It should be on your phone now.")
		return nil
	case len(args) == 1 && args[0] == "off":
		if err := c.Do("PUT", "/v1/notify", s, nil); err != nil {
			return err
		}
	case strings.HasPrefix(args[0], "http") && (len(args) == 1 || len(args) == 2 && args[1] == "--token"):
		s.URL = args[0]
		if len(args) == 2 {
			var err error
			if s.Token, err = readSecret("ntfy access token: "); err != nil {
				return err
			}
		}
		if err := c.Do("PUT", "/v1/notify", s, &s); err != nil {
			return err
		}
	default:
		return errors.New("usage: agentctl notify [https://SERVER[/TOPIC] [--token] | test | off]")
	}
	if s.URL == "" {
		fmt.Println("Notifications are off. Turn them on with: agentctl notify https://ntfy.sh")
		return nil
	}
	fmt.Println("Notifications go to:", s.URL)
	if len(s.Skip) > 0 {
		fmt.Println("Not sent, as chosen on the website:", strings.Join(s.Skip, ", "))
	}
	fmt.Println("Subscribe to that topic in the ntfy app, then try: agentctl notify test")
	fmt.Println("Without an access token, anyone who knows the topic can read them, so keep it to yourself.")
	return nil
}

func readSecret(prompt string) (string, error) {
	if isTerminal(os.Stdin) {
		restore, err := hideInput(os.Stdin.Fd())
		if err != nil {
			return "", err
		}
		defer restore()
		fmt.Print(prompt)
		defer fmt.Println()
	}
	s, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if s = strings.TrimSpace(s); s == "" {
		return "", errors.Join(errors.New("nothing was given"), err)
	}
	return s, nil
}

func web(c *api.Client, args []string) error {
	var s api.WebStatus
	switch {
	case len(args) == 0:
		if err := c.Do("GET", "/v1/web", nil, &s); err != nil {
			return err
		}
	case len(args) == 1 && args[0] == "password":
		pw, err := newPassword()
		if err != nil {
			return err
		}
		if err := c.Do("PUT", "/v1/web/password", api.PasswordRequest{Password: pw}, &s); err != nil {
			return err
		}
	case len(args) == 1 && args[0] == "off":
		if err := c.Do("DELETE", "/v1/web", nil, nil); err != nil {
			return err
		}
	default:
		return errors.New("usage: agentctl web [password | off]")
	}
	if !s.On {
		fmt.Println("The website is off. Turn it on with: agentctl web password")
		return nil
	}
	fmt.Println("The website is on:")
	for _, u := range s.URLs {
		fmt.Println(" ", u)
	}
	fmt.Println("Root certificate fingerprint (SHA-256), to compare before trusting it on a phone:")
	fmt.Println(" ", s.Fingerprint)
	return nil
}

func token(c *api.Client, args []string) error {
	switch {
	case len(args) == 2 && args[0] == "add":
		var t api.NewToken
		if err := c.Do("POST", "/v1/tokens", api.TokenRequest{Name: args[1]}, &t); err != nil {
			return err
		}
		fmt.Println(t.Token)
		fmt.Fprintln(os.Stderr, "It is shown only now. It can see agents, turn them on and off, and give them work, here and on linked hosts.")
		var s api.WebStatus
		if c.Do("GET", "/v1/web", nil, &s) == nil && !s.On {
			fmt.Fprintln(os.Stderr, "It works once the website is on: agentctl web password")
		}
		return nil
	case len(args) == 2 && args[0] == "rm":
		return c.Do("DELETE", "/v1/tokens/"+url.PathEscape(args[1]), nil, nil)
	case len(args) == 1 && args[0] == "ls":
		var all []api.Token
		if err := c.Do("GET", "/v1/tokens", nil, &all); err != nil {
			return err
		}
		if len(all) == 0 {
			fmt.Println("No tokens. Make one with: agentctl token add NAME")
		}
		for _, t := range all {
			fmt.Printf("%s  made %s\n", t.Name, t.Made.Local().Format("2006-01-02 15:04"))
		}
		return nil
	}
	return errors.New("usage: agentctl token add NAME | rm NAME | ls")
}

// newPassword asks twice on a terminal, or reads one line from standard input.
func newPassword() (string, error) {
	in := bufio.NewReader(os.Stdin)
	if !isTerminal(os.Stdin) {
		s, err := in.ReadString('\n')
		if err != nil && s == "" {
			return "", errors.New("no password given")
		}
		return strings.TrimRight(s, "\r\n"), nil
	}
	restore, err := hideInput(os.Stdin.Fd())
	if err != nil {
		return "", err
	}
	defer restore()
	read := func(q string) (string, error) {
		fmt.Print(q)
		s, err := in.ReadString('\n')
		fmt.Println()
		return strings.TrimRight(s, "\r\n"), err
	}
	a, err := read("New website password (at least 10 characters): ")
	if err != nil {
		return "", err
	}
	b, err := read("Again: ")
	if err != nil {
		return "", err
	}
	if a != b {
		return "", errors.New("the passwords do not match")
	}
	return a, nil
}

// deleteOldImages deletes agentctl's own images that a newer one replaced.
// Docker refuses to delete those that a container still uses.
func deleteOldImages() int {
	out, err := exec.Command("docker", "images", "-q", "--no-trunc", "--filter", "dangling=true", "--filter", "label=agentctl.image=base").Output()
	if err != nil {
		return 0
	}
	n := 0
	for _, id := range strings.Fields(string(out)) {
		if exec.Command("docker", "rmi", id).Run() == nil {
			n++
		}
	}
	return n
}

func imageUpdate() error {
	dir, err := os.MkdirTemp("", "agentctl-image-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	err = fs.WalkDir(base.Files, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := base.Files.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, p), b, 0o644)
	})
	if err != nil {
		return err
	}
	args := []string{"build", "-t", daemon.DefaultImage,
		"--build-arg", fmt.Sprintf("UID=%d", os.Getuid()),
		"--build-arg", fmt.Sprintf("GID=%d", os.Getgid()),
		"--build-arg", fmt.Sprintf("CLI_REFRESH=%d", time.Now().Unix()), dir}
	// Downloads sometimes fail. With the same arguments, another try continues
	// from the steps that worked.
	for try := 1; ; try++ {
		p := exec.Command("docker", args...)
		p.Stdout, p.Stderr = os.Stdout, os.Stderr
		err := p.Run()
		if err == nil {
			break
		}
		if try == 3 {
			return fmt.Errorf("the image did not build, so agents keep the current one: %v", err)
		}
		fmt.Println("That did not work; trying again in 5 seconds.")
		time.Sleep(5 * time.Second)
	}
	fmt.Println("Image updated. Agents use it after their next restart, which also rebuilds images made from it.")
	if n := deleteOldImages(); n > 0 {
		fmt.Printf("Old images deleted: %d. Ones that agents still use are kept until a later update.\n", n)
	}
	return nil
}

func daemonCmd(home string, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: agentctl daemon install | run")
	}
	switch args[0] {
	case "run":
		cfg, err := daemon.DefaultConfig(home)
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		return daemon.Run(ctx, cfg)
	case "install":
		return install()
	}
	return fmt.Errorf("unknown daemon command %q", args[0])
}

func install() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	conf, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(conf, "systemd", "user")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	unit := fmt.Sprintf(`[Unit]
Description=agentctl daemon

[Service]
ExecStart="%s" daemon run
Restart=always
RestartSec=2

[Install]
WantedBy=default.target
`, exe)
	if err := os.WriteFile(filepath.Join(dir, "agentctl.service"), []byte(unit), 0o644); err != nil {
		return err
	}
	for _, a := range [][]string{{"daemon-reload"}, {"enable", "agentctl.service"}, {"restart", "agentctl.service"}} {
		p := exec.Command("systemctl", append([]string{"--user"}, a...)...)
		p.Stdout, p.Stderr = os.Stdout, os.Stderr
		if err := p.Run(); err != nil {
			return fmt.Errorf("systemctl --user %s: %v", a[0], err)
		}
	}
	fmt.Println("The agentctl daemon is running and starts when you log in.")
	out, err := exec.Command("loginctl", "show-user", strconv.Itoa(os.Getuid()), "-p", "Linger", "--value").Output()
	if err != nil || strings.TrimSpace(string(out)) != "yes" {
		fmt.Println("To start it at boot without logging in, run: sudo loginctl enable-linger $USER")
	}
	return nil
}
