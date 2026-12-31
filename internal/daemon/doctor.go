package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// Doctor looks for things that would stop agents from running unattended.
func (d *Daemon) Doctor(ctx context.Context) []api.Finding {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var out []api.Finding
	good := func(f string, a ...any) { out = append(out, api.Finding{OK: true, Text: fmt.Sprintf(f, a...)}) }
	bad := func(fix, f string, a ...any) { out = append(out, api.Finding{Text: fmt.Sprintf(f, a...), Fix: fix}) }
	ask := func(name string, args ...string) string {
		s, _ := exec.CommandContext(ctx, name, args...).Output() // some answer "no" with an error code
		return strings.TrimSpace(string(s))
	}

	if d.cluster != nil {
		d.cluster.doctor(ctx, good, bad)
		return out
	}
	d.clusters.mu.Lock()
	if d.clusters.lacksKubectl {
		bad("https://kubernetes.io/docs/tasks/tools/", "A Kubernetes cluster runs here, but agentctl needs kubectl to use it")
	}
	d.clusters.mu.Unlock()
	v, err := docker(ctx, "info", "--format", "{{.ServerVersion}} {{.MemoryLimit}} {{.CPUCfsQuota}}")
	up := err == nil
	if f := strings.Fields(v); !up || len(f) != 3 {
		bad("sudo systemctl start docker", "Docker does not answer: %v", err)
	} else if f[1] != "true" || f[2] != "true" {
		bad("", "Docker %s cannot limit memory or CPUs here, so agents could use the whole host", f[0])
	} else {
		good("Docker %s answers", f[0])
	}
	if s := ask("systemctl", "is-enabled", "docker.service"); s == "disabled" && ask("systemctl", "is-enabled", "docker.socket") != "enabled" {
		bad("sudo systemctl enable docker", "Docker does not start at boot")
	}
	linger := ask("loginctl", "show-user", strconv.Itoa(os.Getuid()), "-p", "Linger", "--value")
	unit := ask("systemctl", "--user", "is-enabled", "agentctl.service")
	switch {
	case unit != "enabled":
		bad("agentctl daemon install", "The daemon is not installed as a service, so it does not start by itself")
	case linger != "yes":
		bad("sudo loginctl enable-linger "+ask("id", "-un"), "The daemon only starts when you log in, not at boot")
	default:
		good("The daemon starts at boot")
	}
	if s := d.sleeps(ask); s != "" {
		good("%s; its agents pause until it wakes", s) // often wanted, as on a laptop
	}

	var st syscall.Statfs_t
	if err := syscall.Statfs(d.cfg.Home, &st); err == nil && st.Blocks > 0 {
		free, pct := float64(st.Bavail)*float64(st.Bsize)/(1<<30), int(100*st.Bavail/st.Blocks)
		if pct < 5 || free < 5 {
			bad("docker system df", "The disk is nearly full: %.0f GB (%d%%) free", free, pct)
		} else {
			good("%.0f GB (%d%%) of disk space free", free, pct)
		}
	}

	if up {
		s, err := docker(ctx, "image", "inspect", "-f", "{{.Id}} {{.Created}}", DefaultImage)
		id, created, _ := strings.Cut(strings.TrimSpace(s), " ")
		if err != nil {
			bad("agentctl image update", "The standard image is not built yet")
		} else if t, err := time.Parse(time.RFC3339Nano, created); err == nil && time.Since(t) > 30*24*time.Hour {
			bad("agentctl image update", "The Claude, Codex and agy CLIs are %d days old", int(time.Since(t).Hours()/24))
		} else {
			good("The standard image is built")
		}
		d.checkAgents(ctx, id, bad)
	}
	var kept []string
	for _, r := range d.store.everything() {
		if r.Removed {
			kept = append(kept, r.Name)
		}
	}
	if len(kept) > 0 {
		out = append(out, api.Finding{OK: true, Text: "Data is kept for removed agents: " + strings.Join(kept, ", "), Fix: "agentctl remove NAME --purge"})
	}
	return out
}

func (d *Daemon) checkAgents(ctx context.Context, image string, bad func(fix, f string, a ...any)) {
	cs, err := d.containers(ctx)
	if err != nil {
		return
	}
	for _, r := range d.store.all() {
		c, ok := cs[r.Name]
		switch s := state(r, c, ok); {
		case s == "failed":
			bad("agentctl logs "+r.Name, "%s kept crashing and was stopped", r.Name)
		case s == "needs setup":
			bad("agentctl setup "+r.Name, "%s is not signed in", r.Name)
		case !isDir(r.Dir):
			bad("", "The folder of %s is missing: %s", r.Name, r.Dir)
		case ok && c.up() && r.Image == DefaultImage && image != "" && c.Image != image:
			bad("agentctl restart "+r.Name, "%s still runs an older image", r.Name)
		}
	}
}

// sleeps reports whether the desktop suspends the host when nobody uses it.
// Only GNOME is known.
func (d *Daemon) sleeps(ask func(string, ...string) string) string {
	const power = "org.gnome.settings-daemon.plugins.power"
	if ask("systemctl", "is-enabled", "sleep.target") == "masked" {
		return ""
	}
	if t := ask("gsettings", "get", power, "sleep-inactive-ac-type"); t != "'suspend'" && t != "'hibernate'" {
		return ""
	}
	n, err := strconv.Atoi(ask("gsettings", "get", power, "sleep-inactive-ac-timeout"))
	if err != nil || n <= 0 {
		return ""
	}
	return fmt.Sprintf("This host goes to sleep after %d minutes without keyboard or mouse use", max(1, n/60))
}
