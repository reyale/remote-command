package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

func TestPreflight(t *testing.T) {
	const docker = "27.0|true|true|/var/lib/docker|Debian|[name=seccomp]"
	info, infoErr, image := docker, "", true
	var m machine
	reset := func() {
		info, infoErr, image = docker, "", true
		m = machine{
			uid: 1000, home: "/home/x", path: "/usr/bin:/home/x/.local/bin",
			run: func(name string, args ...string) (string, string, error) {
				switch {
				case name == "docker" && args[0] == "info" && infoErr != "":
					return "", infoErr, errors.New("exit status 1")
				case name == "docker" && args[0] == "info":
					return info, "", nil
				case name == "docker" && !image:
					return "", "", errors.New("exit status 1")
				}
				return "", "", nil
			},
			has:     func(string) bool { return true },
			free:    func(string) (float64, bool) { return 100, true },
			reach:   func(string) error { return nil },
			listens: func(string) bool { return false },
			work:    func() ([]api.Work, bool) { return nil, false },
		}
	}
	for _, x := range []struct {
		name  string
		f     func()
		stops int
		want  string // in the text or fix of one that is not fine
	}{
		{"all well", func() {}, 0, ""},
		{"first time", func() { image = false }, 0, ""},
		{"root", func() { m.uid = 0 }, 1, "without sudo"},
		{"nothing there", func() { m.has = func(string) bool { return false }; image = false }, 3, "Docker is missing"},
		{"not in the docker group", func() { infoErr = "Permission denied while trying to connect" }, 1, "usermod"},
		{"docker is off", func() { infoErr = "Cannot connect to the Docker daemon" }, 1, "enable --now docker"},
		{"full, first time", func() { image = false; m.free = func(string) (float64, bool) { return 2, true } }, 1, "Only 2 GB"},
		{"full, but built", func() { m.free = func(string) (float64, bool) { return 2, true } }, 0, "Only 2 GB"},
		{"offline, first time", func() { image = false; m.reach = func(string) error { return errors.New("no route") } }, len(sources), "no route"},
		{"offline, but built", func() { m.reach = func(string) error { return errors.New("no route") } }, 0, ""},
		{"rootless", func() { info = strings.Replace(docker, "seccomp", "rootless", 1) }, 0, "other user IDs"},
		{"no limits", func() { info = strings.Replace(docker, "true", "false", 1) }, 0, "limit memory"},
		{"not in PATH", func() { m.path = "/usr/bin" }, 0, ".profile"},
		{"port in use", func() { m.listens = func(string) bool { return true } }, 0, "7443"},
		{"update", func() {
			m.listens = func(string) bool { return true } // by agentctl itself
			m.work = func() ([]api.Work, bool) { return []api.Work{{Kind: "job", Ended: time.Now()}}, true }
		}, 0, ""},
		{"update in mid-work", func() {
			m.work = func() ([]api.Work, bool) { return []api.Work{{Kind: "move", Name: "blog"}}, true }
		}, 1, "a move: blog"},
	} {
		reset()
		x.f()
		cs, need := m.preflight()
		if n := show(io.Discard, cs); n != x.stops {
			t.Errorf("%s: %d stop it, not %d: %+v", x.name, n, x.stops, cs)
		}
		if need != (!image || infoErr != "") { // it cannot be known without Docker
			t.Errorf("%s: needs the image: %v", x.name, need)
		}
		said := ""
		for _, c := range cs {
			if c.severity != fine {
				said += c.text + " " + c.fix + "\n"
			}
		}
		if x.want == "" && said != "" || !strings.Contains(said, x.want) {
			t.Errorf("%s: said %q", x.name, said)
		}
	}
}

func TestPutProgram(t *testing.T) {
	target := filepath.Join(t.TempDir(), "bin", "agentctl")
	if _, err := putProgram(target); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatal(fi, err)
	}
	os.WriteFile(target, []byte("old"), 0o755)
	back, err := putProgram(target)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target + ".previous"); string(b) != "old" {
		t.Error("the old one is not kept")
	}
	if b, _ := os.ReadFile(target); string(b) == "old" {
		t.Error("not replaced")
	}
	if err := back(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "old" {
		t.Error("not put back")
	}
}
