package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const (
	labelOwner  = "agentctl.owner"
	labelAgent  = "agentctl.agent"
	labelConfig = "agentctl.config"
)

type container struct {
	ID           string
	Name         string
	Image        string // ID
	RestartCount int
	State        struct {
		Pid    int
		Status string // created, running, restarting, exited, ..., or "starting" in a cluster
	}
	Note   string // in a cluster: why it does not start
	Config struct{ Labels map[string]string }
}

func (c container) up() bool {
	return c.State.Status == "running" || c.State.Status == "restarting" || c.State.Status == "starting"
}

// run executes a command and returns its output, or its error text on failure.
func run(ctx context.Context, name string, args ...string) (string, error) {
	return runIn(ctx, "", name, args...)
}

// runIn is run with something to read on standard input.
func runIn(ctx context.Context, stdin, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if ctx.Err() != nil {
			msg = "timed out"
		} else if msg == "" {
			msg = err.Error()
		}
		verb := ""
		if len(args) > 0 {
			verb = " " + args[0]
		}
		return out.String(), fmt.Errorf("%s%s: %s", name, verb, msg)
	}
	return out.String(), nil
}

func docker(ctx context.Context, args ...string) (string, error) {
	return dockerIn(ctx, "", args...)
}

func dockerIn(ctx context.Context, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return runIn(ctx, stdin, "docker", args...)
}

// containers returns this daemon's containers by agent name.
func (d *Daemon) containers(ctx context.Context) (map[string]container, error) {
	return d.box.list(ctx)
}

func (d *Daemon) dockerContainers(ctx context.Context) (map[string]container, error) {
	ids, err := docker(ctx, "ps", "-aq", "--filter", "label="+labelOwner+"="+d.cfg.Owner)
	if err != nil {
		return nil, err
	}
	out := map[string]container{}
	if strings.TrimSpace(ids) == "" {
		d.sampler.seen(out)
		return out, nil
	}
	js, err := docker(ctx, append([]string{"inspect", "--type", "container"}, strings.Fields(ids)...)...)
	if err != nil && !strings.Contains(err.Error(), "No such container") {
		return nil, err
	}
	var list []container
	if err := json.Unmarshal([]byte(js), &list); err != nil {
		return nil, fmt.Errorf("docker inspect: %w", err)
	}
	for _, c := range list {
		out[c.Config.Labels[labelAgent]] = c
	}
	d.sampler.seen(out)
	return out, nil
}
