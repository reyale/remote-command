package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

func newDaemon(t *testing.T) *Daemon {
	t.Helper()
	home := t.TempDir()
	d, err := New(Config{Discovery: "off", Home: home, CloneDir: filepath.Join(home, "clones"), Prefix: "agentctl-unit-", Images: "agentctl-unit/", Owner: "unit"})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestStoreSurvivesReopen(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agents.json")
	s, err := openStore(p)
	if err != nil {
		t.Fatal(err)
	}
	want := record{Name: "blog", Type: "claude", Auth: "account", On: true, MemoryMB: 512, CPUs: 1.5}
	if err := s.put(want); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(p)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.get("blog"); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestStoreRefusesDamagedFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agents.json")
	os.WriteFile(p, []byte(`{"blog":`), 0o600)
	if _, err := openStore(p); err == nil {
		t.Fatal("a damaged file was treated as an empty list")
	}
}

func TestState(t *testing.T) {
	c := func(s string) container { var c container; c.State.Status = s; return c }
	ready := record{Auth: "account"}
	on := record{Auth: "account", On: true}
	failed := record{Auth: "account", On: true, Failed: true}
	for _, x := range []struct {
		r      record
		c      container
		exists bool
		want   string
	}{
		{record{}, container{}, false, "needs setup"},
		{ready, container{}, false, "off"},
		{ready, c("exited"), true, "off"},
		{ready, c("running"), true, "started outside agentctl"},
		{on, c("running"), true, "running"},
		{on, c("restarting"), true, "restarting"},
		{on, c("exited"), true, "stopped outside agentctl"},
		{failed, c("exited"), true, "failed"},
	} {
		if got := state(x.r, x.c, x.exists); got != x.want {
			t.Errorf("%+v %q: got %q, want %q", x.r, x.c.State.Status, got, x.want)
		}
	}
}

func TestSharedFolders(t *testing.T) {
	d := newDaemon(t)
	home, _ := os.UserHomeDir()
	ok := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(home, link)
	if err := d.checkShared(ok); err != nil {
		t.Errorf("project folder refused: %v", err)
	}
	for _, bad := range []string{"/", home, filepath.Dir(home), d.cfg.Home, filepath.Join(home, ".ssh"), link, "relative", ok + "/missing"} {
		if d.checkShared(bad) == nil {
			t.Errorf("%s was allowed", bad)
		}
	}
}

func TestAddRejectsBadInput(t *testing.T) {
	d := newDaemon(t)
	dir := t.TempDir()
	for _, q := range []api.AddRequest{
		{Name: "../x", Type: "claude", Dir: dir},
		{Name: "-x", Type: "claude", Dir: dir},
		{Name: "x", Type: "other", Dir: dir},
		{Name: "x", Type: "claude"},
		{Name: "x", Type: "claude", Dir: dir, Repo: dir},
		{Name: "x", Type: "claude", Repo: "--upload-pack=evil"},
		{Name: "x", Type: "claude", Dir: dir, MemoryMB: 1 << 40},
		{Name: "x", Type: "claude", Dir: dir, CPUs: -1},
	} {
		if d.Add(t.Context(), q) == nil {
			t.Errorf("accepted %+v", q)
		}
	}
	if n := len(d.store.all()); n != 0 {
		t.Errorf("%d agents were saved", n)
	}
}

func TestDefaultsAreHalfTheHost(t *testing.T) {
	d := newDaemon(t)
	if err := d.Add(t.Context(), api.AddRequest{Name: "x", Type: "claude", Dir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	r, _ := d.store.get("x")
	if r.MemoryMB != d.hostMB/2 || r.CPUs != max(1, float64(d.hostCPUs)/2) {
		t.Errorf("got %d MB and %g CPUs", r.MemoryMB, r.CPUs)
	}
}

func TestCrashTracker(t *testing.T) {
	now := time.Now()
	t.Run("old restarts are not held against an agent", func(t *testing.T) {
		tr := tracker{seen: map[string][]sample{}}
		if tr.observe("a", 50, now) {
			t.Error("failed on the first look")
		}
		tr.primed = true
		if tr.observe("a", 51, now.Add(5*time.Second)) {
			t.Error("failed after one more restart")
		}
		if !tr.observe("a", 55, now.Add(time.Minute)) {
			t.Error("missed five quick restarts")
		}
	})
	t.Run("a new agent that crashes at once", func(t *testing.T) {
		tr := tracker{seen: map[string][]sample{}, primed: true}
		if !tr.observe("a", 6, now) {
			t.Error("missed a crash loop between two looks")
		}
	})
	t.Run("rare restarts", func(t *testing.T) {
		tr := tracker{seen: map[string][]sample{}, primed: true}
		for i := range 40 {
			if tr.observe("a", i, now.Add(time.Duration(i)*5*time.Minute)) {
				t.Fatal("failed an agent that restarts every five minutes")
			}
		}
	})
}
