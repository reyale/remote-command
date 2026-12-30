package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

func TestReposAreFound(t *testing.T) {
	d := newDaemon(t)
	home := t.TempDir()
	d.cfg.Repos, d.cfg.CloneDir = home, filepath.Join(home, "agents")
	outside := t.TempDir()
	os.MkdirAll(filepath.Join(outside, "x", ".git"), 0o700)
	os.Symlink(outside, filepath.Join(home, "link"))
	for i, p := range []string{"old", "dev/new", "agents/a", ".hidden/r", "a/b/c/d/deep", "dev/new/sub"} {
		g := filepath.Join(home, p, ".git")
		if err := os.MkdirAll(g, 0o700); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(g, time.Now(), time.Unix(int64(1000+i), 0))
	}
	want := []string{filepath.Join(home, "dev/new"), filepath.Join(home, "old")}
	if got := d.Repos(); !slices.Equal(got, want) {
		t.Errorf("%v", got)
	}
}

func TestCreateOnlyClonesOrdinaryRepos(t *testing.T) {
	d := newDaemon(t)
	d.cfg.Repos = t.TempDir()
	secret := t.TempDir()
	os.MkdirAll(filepath.Join(secret, ".git"), 0o700)
	for _, repo := range []string{
		"", "-uevil", secret, "file://" + secret, "ext::sh -c id", "http://example.com/x", "git://example.com/x", "/etc", "../x",
		"ssh://-oProxyCommand=id/x", "git@-oProxyCommand=id:x", "a@b:-x", "a@b::x", "https://", "git@host:x y",
	} {
		_, err := d.Create(t.Context(), "a", api.CreateRequest{Type: "claude", Repo: repo})
		if err == nil || !strings.Contains(err.Error(), "choose a repository") {
			t.Errorf("%q: %v", repo, err)
		}
	}
	if _, err := d.Create(t.Context(), "a", api.CreateRequest{Type: "agy", Repo: "https://example.com/x"}); err == nil {
		t.Error("created an agy agent")
	}
	for _, repo := range []string{"git@github.com:me/x.git", "a.b@host:~/x"} {
		if !scpRepo.MatchString(repo) {
			t.Errorf("refused %q", repo)
		}
	}
}

func TestSignInScreen(t *testing.T) {
	const url = "https://claude.ai/oauth/authorize?code=true&state=x"
	first := "Opening browser to sign in…\nIf the browser didn't open, visit:\n" + url + "  \nPaste code here if prompted >"
	if got := signInURL.FindString(first); got != url {
		t.Errorf("%q", got)
	}
	if got := saidLast(first); got != "" {
		t.Errorf("%q", got)
	}
	if got := saidLast(first + " my-secret-code\nThat is wrong.\nPaste code here if prompted > my-secret-code"); got != "That is wrong." {
		t.Errorf("%q", got)
	}
	if got := signInURL.FindString("https://evil.example/claude.ai/"); got != "" {
		t.Errorf("%q", got)
	}
}
