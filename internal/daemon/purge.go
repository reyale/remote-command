package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/reyale/remote-command/internal/api"
)

const maxShown = 20 // unfetched commits listed before a purge

// ownsDir reports whether agentctl made the agent's folder, so that a purge may
// delete it. A shared folder is the owner's.
func (d *Daemon) ownsDir(r record) bool {
	if r.Shared || !nameRE.MatchString(r.Name) || r.Dir != filepath.Join(d.cfg.CloneDir, r.Name) {
		return false
	}
	st, err := os.Lstat(r.Dir)
	return err == nil && st.IsDir()
}

// Doomed says what purging an agent would delete. It also works for agents that
// were removed before.
func (d *Daemon) Doomed(ctx context.Context, name string) (api.Doomed, error) {
	defer d.lock(name)()
	r, ok := d.store.get(name)
	if !ok {
		return api.Doomed{}, badf("no agent called %q", name)
	}
	return d.doomed(ctx, r)
}

func (d *Daemon) doomed(ctx context.Context, r record) (api.Doomed, error) {
	out := api.Doomed{Dir: r.Dir}
	if d.ownsDir(r) {
		for _, o := range d.store.everything() {
			if o.Name != r.Name && (within(o.Dir, r.Dir) || within(r.Dir, o.Dir)) {
				return out, badf("agent %q also uses %s; purge or move that one first", o.Name, r.Dir)
			}
		}
		out.DeletesDir = true
		if err := d.unsaved(ctx, r, &out); err != nil {
			out.Unchecked = err.Error()
		}
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %v %d %q %q", out.Dir, out.DeletesDir, out.Changes, out.Commits, out.Unchecked))
	out.Check = hex.EncodeToString(sum[:])
	return out, nil
}

var commitRE = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// unsaved finds work that exists only in the agent's clone.
//
// The agent controls the clone's git settings, and those can make git run
// programs. So git only ever looks at it inside a container that has no network
// and cannot write, never on the host.
func (d *Daemon) unsaved(ctx context.Context, r record, out *api.Doomed) error {
	image := r.Image
	if _, err := d.imageID(ctx, image); err != nil {
		image = DefaultImage
		if _, err := d.imageID(ctx, image); err != nil {
			return errors.New("there is no image to check it with")
		}
	}
	const script = `git --no-optional-locks status --porcelain | wc -l &&
git log --all HEAD --not --remotes --format='%H %s'`
	s, err := docker(ctx, "run", "--rm", "--network", "none", "--read-only", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--memory", "1g", "--pids-limit", "100",
		"--mount", "type=bind,source="+r.Dir+",target="+r.Dir+",readonly", "--workdir", r.Dir,
		"--entrypoint", "sh", image, "-ec", script)
	if err != nil {
		return fmt.Errorf("git could not read it: %w", err)
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if out.Changes, err = strconv.Atoi(strings.TrimSpace(lines[0])); err != nil {
		return errors.New("git gave an unexpected answer")
	}
	have := d.sourceHas(ctx, r.Source, lines[1:])
	for _, l := range lines[1:] {
		id, subject, _ := strings.Cut(l, " ")
		if !commitRE.MatchString(id) || have[id] {
			continue
		}
		out.CommitCount++
		if len(out.Commits) < maxShown {
			out.Commits = append(out.Commits, id[:10]+" "+plain(subject))
		}
	}
	return nil
}

// sourceHas reports which commits the owner's own repository already has. It
// only knows for clones of a folder on this host.
func (d *Daemon) sourceHas(ctx context.Context, source string, lines []string) map[string]bool {
	have := map[string]bool{}
	if !filepath.IsAbs(source) || !isDir(source) {
		return have
	}
	for _, l := range lines[:min(len(lines), 500)] {
		id, _, _ := strings.Cut(l, " ")
		if commitRE.MatchString(id) {
			if _, err := run(ctx, "git", "-C", source, "cat-file", "-e", id+"^{commit}"); err == nil {
				have[id] = true
			}
		}
	}
	return have
}

// plain makes text from an agent safe to show on a terminal.
func plain(s string) string {
	s = strings.Map(func(c rune) rune {
		if !unicode.IsPrint(c) {
			return -1
		}
		return c
	}, s)
	if r := []rune(s); len(r) > 100 {
		s = string(r[:100]) + "…"
	}
	return s
}

// Purge deletes an agent with its login, conversations and clone. check comes
// from Doomed: if there is new work since the owner looked, nothing is deleted.
func (d *Daemon) Purge(ctx context.Context, name, check string) error {
	defer d.lock(name)()
	r, ok := d.store.get(name)
	if !ok {
		return badf("no agent called %q", name)
	}
	// Turn it off first, so that it cannot add work from here on.
	r.On, r.Failed = false, false
	if err := d.store.put(r); err != nil {
		return err
	}
	if err := d.stop(ctx, name); err != nil {
		return err
	}
	now, err := d.doomed(ctx, r)
	if err != nil {
		return err
	}
	if now.Check != check {
		return badf("%s has changed since you were asked, so nothing was deleted; it is now off. Run the command again to see what is new", name)
	}
	if _, err := docker(ctx, "rm", d.cname(name)); err != nil && !strings.Contains(err.Error(), "No such container") {
		return err
	}
	// From here on it counts as removed, so a purge that fails can be repeated.
	r.Removed = true
	if err := d.store.put(r); err != nil {
		return err
	}
	if _, err := docker(ctx, "volume", "rm", d.volume(name)); err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such volume") {
		return err
	}
	if now.DeletesDir {
		if err := deleteTree(r.Dir); err != nil {
			return err
		}
	}
	if err := deleteTree(d.activityDir(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return d.store.drop(name)
}

// deleteTree deletes a folder, including folders that are read-only, such as
// Go's module cache. It does not follow symbolic links.
func deleteTree(dir string) error {
	if err := os.RemoveAll(dir); err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if e != nil && e.IsDir() && err == nil {
			os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}
