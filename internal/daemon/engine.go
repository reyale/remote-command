package daemon

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"
)

// engine runs the agents' containers: Docker on this host, or a Kubernetes
// cluster. What agents exist and whether they should be on is the daemon's
// business. Callers hold the agent's lock for anything that changes it.
type engine interface {
	list(ctx context.Context) (map[string]container, error)
	usable(id string) error // whether containers can be made from this image now
	// start brings an agent up, first replacing its container if the image or
	// settings changed. It does nothing if the agent is up.
	start(ctx context.Context, r record, id string) error
	stop(ctx context.Context, name string) error
	remove(ctx context.Context, name string) error // the container only
	// limits applies new limits, if there is a container. errLater means that
	// they count from the next start.
	limits(ctx context.Context, r record) error
	exec(ctx context.Context, name, stdin string, args ...string) (string, error)
	logs(ctx context.Context, name string) (string, error)
	attach(name string) []string
	activity(ctx context.Context, r record) string

	// Signing in happens in a container of its own, while the agent is off.
	setupCommand(ctx context.Context, r record, auth, id string) ([]string, error) // the client turns -i into -it
	setup(ctx context.Context, r record, auth, id, stdin string, cmd ...string) (string, error)
	setupExec(ctx context.Context, name, stdin string, args ...string) (string, error)
	setupStop(name string)

	// inHome runs a short command on the agent's home, and inWork a script in its
	// folder, whether or not the agent is on.
	inHome(ctx context.Context, r record, id string, write bool, stdin string, args ...string) (string, error)
	inWork(ctx context.Context, r record, id, script string) (string, error)
	deleteHome(ctx context.Context, name string) error

	// For moving agents: stream runs a command in the agent's home or folder, and
	// room makes sure that these exist. If they are new and that fails, it leaves
	// nothing behind.
	stream(ctx context.Context, r record, id, part string, write bool, in io.Reader, out io.Writer, cmd ...string) error
	room(ctx context.Context, r record, id string, fresh bool) error
}

var errLater = errors.New("the new limits apply from the next restart")

// dockerEngine runs agents on this host.
type dockerEngine struct{ d *Daemon }

func (e dockerEngine) list(ctx context.Context) (map[string]container, error) {
	return e.d.dockerContainers(ctx)
}

func (e dockerEngine) usable(string) error { return nil }

func (e dockerEngine) start(ctx context.Context, r record, id string) error {
	d := e.d
	cs, err := d.containers(ctx)
	if err != nil {
		return err
	}
	c, ok := cs[r.Name]
	if ok && c.up() {
		return nil
	}
	if !isDir(r.Dir) {
		return badf("the agent's folder %s is missing", r.Dir)
	}
	hash := configHash(r, id)
	if ok && c.Config.Labels[labelConfig] != hash {
		if _, err := docker(ctx, "rm", d.cname(r.Name)); err != nil {
			return err
		}
		ok = false
	}
	if ok {
		if err := e.limits(ctx, r); err != nil {
			return err
		}
	} else {
		args := append([]string{"create", "--name", d.cname(r.Name), "--restart", "unless-stopped",
			"--log-opt", "max-size=10m", "--log-opt", "max-file=3",
			"--label", labelOwner + "=" + d.cfg.Owner, "--label", labelAgent + "=" + r.Name,
			"--label", labelConfig + "=" + hash}, d.boxArgs(r)...)
		// Kept outside the clone and the home volume, where the daemon can read it.
		if err := os.MkdirAll(d.activityDir(r.Name), 0o700); err != nil {
			return err
		}
		args = append(args, "--mount", "type=bind,source="+d.activityDir(r.Name)+",target=/run/agentctl")
		args = append(args, "--env", "AGENT_AUTH="+r.Auth, id)
		if _, err := docker(ctx, args...); err != nil {
			return err
		}
		if _, err := dockerIn(ctx, string(scripts), "cp", "-", d.cname(r.Name)+":/"); err != nil {
			docker(ctx, "rm", d.cname(r.Name)) // or the next start would use it as it is
			return err
		}
	}
	_, err = docker(ctx, "start", d.cname(r.Name))
	return err
}

func (e dockerEngine) limits(ctx context.Context, r record) error {
	_, err := docker(ctx, "update", "--memory", memArg(r.MemoryMB), "--memory-swap", memArg(r.MemoryMB),
		"--cpus", cpuArg(r.CPUs), e.d.cname(r.Name))
	return err
}

func (e dockerEngine) stop(ctx context.Context, name string) error {
	_, err := docker(ctx, "stop", "-t", "10", e.d.cname(name))
	if err != nil && strings.Contains(err.Error(), "No such container") {
		return nil
	}
	return err
}

func (e dockerEngine) remove(ctx context.Context, name string) error {
	if _, err := docker(ctx, "rm", e.d.cname(name)); err != nil && !strings.Contains(err.Error(), "No such container") {
		return err
	}
	return nil
}

func dockerExec(ctx context.Context, container, stdin string, args []string) (string, error) {
	argv := []string{"exec"}
	if stdin != "" {
		argv = append(argv, "-i")
	}
	return dockerIn(ctx, stdin, append(append(argv, container), args...)...)
}

func (e dockerEngine) exec(ctx context.Context, name, stdin string, args ...string) (string, error) {
	return dockerExec(ctx, e.d.cname(name), stdin, args)
}

func (e dockerEngine) logs(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := run(ctx, "docker", "logs", "--tail", "200", e.d.cname(name))
	if err != nil && strings.Contains(err.Error(), "No such container") {
		return "", badf("%s has not run yet", name)
	}
	return out, err
}

func (e dockerEngine) attach(name string) []string {
	return []string{"docker", "exec", "-it", e.d.cname(name), "tmux", "attach-session", "-t", "main"}
}

func (e dockerEngine) activity(_ context.Context, r record) string { return e.d.activity(r) }

func (e dockerEngine) setupName(name string) string { return e.d.cname(name) + "-setup" }

func (e dockerEngine) setupArgs(r record, auth, id string) []string {
	argv := append([]string{"run", "--rm", "-i", "--name", e.setupName(r.Name)}, e.d.boxArgs(r)...)
	return append(argv, "--env", "AGENT_AUTH="+auth, id)
}

func (e dockerEngine) setupCommand(_ context.Context, r record, auth, id string) ([]string, error) {
	return append(append([]string{"docker"}, e.setupArgs(r, auth, id)...), "agent-setup"), nil
}

func (e dockerEngine) setup(ctx context.Context, r record, auth, id, stdin string, cmd ...string) (string, error) {
	return runIn(ctx, stdin, "docker", append(e.setupArgs(r, auth, id), cmd...)...)
}

func (e dockerEngine) setupExec(ctx context.Context, name, stdin string, args ...string) (string, error) {
	return dockerExec(ctx, e.setupName(name), stdin, args)
}

func (e dockerEngine) setupStop(name string) {
	docker(context.Background(), "stop", "-t", "1", e.setupName(name))
}

func (e dockerEngine) inHome(ctx context.Context, r record, id string, write bool, stdin string, args ...string) (string, error) {
	mount := "type=volume,source=" + e.d.volume(r.Name) + ",target=/home/agent"
	if !write {
		mount += ",readonly"
	}
	return dockerIn(ctx, stdin, append([]string{"run", "--rm", "-i", "--network", "none", "--read-only", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--memory", "1g", "--pids-limit", "100",
		"--mount", mount, "--entrypoint", args[0], id}, args[1:]...)...)
}

func (e dockerEngine) inWork(ctx context.Context, r record, id, script string) (string, error) {
	return docker(ctx, "run", "--rm", "--network", "none", "--read-only", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--memory", "1g", "--pids-limit", "100",
		"--mount", "type=bind,source="+r.Dir+",target="+r.Dir+",readonly", "--workdir", r.Dir,
		"--entrypoint", "sh", id, "-ec", script)
}

func (e dockerEngine) deleteHome(ctx context.Context, name string) error {
	if _, err := docker(ctx, "volume", "rm", e.d.volume(name)); err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such volume") {
		return err
	}
	return nil
}

// anyImage returns the agent's image, or the standard one if its own is not
// built yet, for commands that run in either.
func (d *Daemon) anyImage(ctx context.Context, r record) (string, error) {
	id, err := d.imageID(ctx, r.Image)
	if err != nil {
		id, err = d.imageID(ctx, DefaultImage)
	}
	return id, err
}

// label is an agent's name for people, who may have agents in several places.
func (d *Daemon) label(name string) string {
	if d.cluster != nil {
		return d.host + "/" + name
	}
	return name
}
