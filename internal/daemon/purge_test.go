package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOnlyClonesAreDeleted(t *testing.T) {
	d := newDaemon(t)
	at := func(p string) string { return filepath.Join(d.cfg.CloneDir, p) }
	for _, n := range []string{"clone", "shared", "other"} {
		os.MkdirAll(at(n), 0o755)
	}
	outside := t.TempDir()
	os.Symlink(outside, at("link"))
	for _, x := range []struct {
		r    record
		want bool
	}{
		{record{Name: "clone", Dir: at("clone")}, true},
		{record{Name: "shared", Dir: at("shared"), Shared: true}, false},
		{record{Name: "clone", Dir: at("other")}, false},
		{record{Name: "clone", Dir: outside}, false},
		{record{Name: "link", Dir: at("link")}, false},
		{record{Name: "missing", Dir: at("missing")}, false},
		{record{Name: "..", Dir: filepath.Dir(d.cfg.CloneDir)}, false},
		{record{Name: "", Dir: d.cfg.CloneDir}, false},
	} {
		if got := d.ownsDir(x.r); got != x.want {
			t.Errorf("%+v: %v", x.r, got)
		}
	}
}

func TestPurgeRefusesAFolderInUse(t *testing.T) {
	d := newDaemon(t)
	dir := filepath.Join(d.cfg.CloneDir, "blog")
	os.MkdirAll(dir, 0o755)
	r := record{Name: "blog", Dir: dir}
	d.store.put(r)
	d.store.put(record{Name: "helper", Dir: dir, Shared: true})
	if _, err := d.doomed(t.Context(), r); err == nil {
		t.Error("another agent works in this folder")
	}
}

func TestDeleteTreeDoesNotFollowLinks(t *testing.T) {
	keep := t.TempDir()
	os.WriteFile(filepath.Join(keep, "f"), nil, 0o600)
	os.Chmod(keep, 0o500)
	defer os.Chmod(keep, 0o700)
	dir := filepath.Join(t.TempDir(), "x")
	os.MkdirAll(filepath.Join(dir, "ro", "deep"), 0o755)
	os.WriteFile(filepath.Join(dir, "ro", "deep", "f"), nil, 0o400)
	os.Symlink(keep, filepath.Join(dir, "ro", "link"))
	os.Chmod(filepath.Join(dir, "ro", "deep"), 0o500)
	os.Chmod(filepath.Join(dir, "ro"), 0o500)
	if err := deleteTree(dir); err != nil || isDir(dir) {
		t.Errorf("delete: %v", err)
	}
	st, err := os.Stat(keep)
	if _, ferr := os.Stat(filepath.Join(keep, "f")); err != nil || ferr != nil || st.Mode().Perm() != 0o500 {
		t.Error("a linked folder was touched")
	}
}

func TestSleepWarning(t *testing.T) {
	d := newDaemon(t)
	with := func(m map[string]string) string {
		return d.sleeps(func(_ string, a ...string) string { return m[a[len(a)-1]] })
	}
	gnome := map[string]string{"sleep-inactive-ac-type": "'suspend'", "sleep-inactive-ac-timeout": "1200"}
	if with(gnome) == "" {
		t.Error("missed a host that sleeps after 20 minutes")
	}
	gnome["sleep.target"] = "masked"
	if with(gnome) != "" {
		t.Error("sleep is masked")
	}
	if with(map[string]string{"sleep-inactive-ac-type": "'nothing'", "sleep-inactive-ac-timeout": "1200"}) != "" || with(nil) != "" {
		t.Error("warned for no reason")
	}
}
