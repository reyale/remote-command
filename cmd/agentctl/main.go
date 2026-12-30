// Command agentctl manages Claude, Codex and Antigravity agents.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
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
  agentctl add NAME --type claude|codex|agy (--repo PATH_OR_URL | --dir FOLDER)
                    [--account | --api-key] [--memory 12g] [--cpus 6] [--image IMAGE]
                                  signs in and turns it on
  agentctl setup NAME [--account | --api-key]
                                  sign in again, or change how
  agentctl on | off | restart NAME
  agentctl attach NAME            leave it running with Ctrl-b, then d
  agentctl logs NAME
  agentctl set NAME [--memory 12g] [--cpus 6]
  agentctl remove NAME            keeps its login, conversations and files
  agentctl image update           build the standard image with current CLIs
  agentctl web                    show the website's addresses
  agentctl web password           set its password, which turns it on
  agentctl web off
  agentctl hosts                  machines running agentctl on this network
  agentctl daemon install | run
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
	case "daemon":
		return daemonCmd(home, rest)
	case "hosts":
		return hosts(c)
	case "web":
		return web(c, rest)
	case "image":
		if len(rest) != 1 || rest[0] != "update" {
			return errors.New("usage: agentctl image update")
		}
		return imageUpdate()
	}
	verbs := map[string]func(*api.Client, string, []string) error{
		"add": add, "setup": setup, "attach": attach, "logs": logs, "set": set,
		"on":      change("PUT", "state", api.StateRequest{State: "on"}, "is on"),
		"off":     change("PUT", "state", api.StateRequest{State: "off"}, "is off"),
		"restart": change("POST", "restart", nil, "restarted"),
		"remove":  change("DELETE", "", nil, "removed; its login, conversations and files are kept"),
	}
	f, ok := verbs[cmd]
	if !ok {
		return fmt.Errorf("unknown command %q; see agentctl help", cmd)
	}
	if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
		return fmt.Errorf("usage: agentctl %s NAME", cmd)
	}
	if strings.Contains(rest[0], "/") {
		return errors.New("managing agents on other hosts is not built yet")
	}
	return f(c, rest[0], rest[1:])
}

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
	var as []api.Agent
	if err := c.Do("GET", "/v1/agents", nil, &as); err != nil {
		return err
	}
	if len(as) == 0 {
		fmt.Println("No agents yet. Add one with: agentctl add NAME --type claude --repo PATH")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tTYPE\tSTATE\tSIGN-IN\tREMOTE CONTROL\tMEMORY\tCPUS\tFOLDER")
	for _, a := range as {
		auth, rc := a.Auth, "no"
		if auth == "" {
			auth, rc = "-", "-"
		} else if a.RemoteControl {
			rc = "yes"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%.3gg\t%g\t%s\n",
			a.Name, a.Type, a.State, auth, rc, float64(a.MemoryMB)/1024, a.CPUs, a.Dir)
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
	image := f.String("image", "", "container image (default: the standard image)")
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
	if err := c.Do("POST", "/v1/agents", q, nil); err != nil {
		return err
	}
	var a api.Agent
	if err := c.Do("GET", api.AgentPath(name, ""), nil, &a); err != nil {
		return err
	}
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
		argv = append([]string{"docker", "run", "-t"}, argv[2:]...)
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
	if err := parse(f, args); err != nil {
		return err
	}
	mb, err := memory(*mem)
	if err != nil {
		return err
	}
	if mb == 0 && *cpus == 0 {
		return errors.New("give --memory, --cpus or both")
	}
	if err := c.Do("PUT", api.AgentPath(name, "limits"), api.LimitsRequest{MemoryMB: mb, CPUs: *cpus}, nil); err != nil {
		return err
	}
	fmt.Println(name, "updated")
	return nil
}

func hosts(c *api.Client) error {
	var hs []api.Host
	if err := c.Do("GET", "/v1/hosts", nil, &hs); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tADDRESS\tSTATUS\tLAST SEEN")
	for _, h := range hs {
		status, seen := h.Status, "now"
		if h.Degraded {
			status += ", low on disk"
		}
		if ago := time.Since(h.LastSeen).Round(time.Second); ago > 15*time.Second {
			seen = ago.String() + " ago"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", h.Name, h.Address, status, seen)
	}
	return w.Flush()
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
	p := exec.Command("docker", "build", "-t", daemon.DefaultImage,
		"--build-arg", fmt.Sprintf("UID=%d", os.Getuid()),
		"--build-arg", fmt.Sprintf("GID=%d", os.Getgid()),
		"--build-arg", fmt.Sprintf("CLI_REFRESH=%d", time.Now().Unix()), dir)
	p.Stdout, p.Stderr = os.Stdout, os.Stderr
	if err := p.Run(); err != nil {
		return fmt.Errorf("the image did not build, so agents keep the current one: %v", err)
	}
	fmt.Println("Image updated. Agents use it after their next restart.")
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
