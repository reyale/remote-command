package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

const idA, idB = "11111111-2222-4333-8444-555555555555", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

func TestCheckMail(t *testing.T) {
	ok := api.Message{ID: idA, From: "magus/blog", Re: idB, Text: "hi"}
	if err := checkMail(ok); err != nil {
		t.Error(err)
	}
	for what, change := range map[string]func(*api.Message){
		"id":     func(m *api.Message) { m.ID = "../x" },
		"re":     func(m *api.Message) { m.Re = "x" },
		"from":   func(m *api.Message) { m.From = "magus/blog\nrm -rf" },
		"empty":  func(m *api.Message) { m.Text = " \n" },
		"length": func(m *api.Message) { m.Text = strings.Repeat("x", maxMessage+1) },
	} {
		m := ok
		change(&m)
		if checkMail(m) == nil {
			t.Errorf("took a wrong %s", what)
		}
	}
}

func TestNotice(t *testing.T) {
	if got := notice([]api.Message{{ID: idA, From: "magus/blog", Re: idB}}); got != "[agentctl] There is a message for you from agent magus/blog, which answers "+idB+". Read it with: agent-msg read "+idA {
		t.Error(got)
	}
	// The mailbox is the agent's to write to, and what is typed counts as the owner's.
	for _, m := range []api.Message{{ID: "x\nevil", From: "evil"}, {ID: idA, From: "evil\n", Re: "evil"}} {
		if got := notice([]api.Message{m}); strings.Contains(got, "evil") || strings.Contains(got, "\n") {
			t.Error(got)
		}
	}
}

func TestMessageLimit(t *testing.T) {
	var m mail
	now := time.Now()
	for range messagesHour {
		if !m.may("magus/a", now) {
			t.Fatal("refused too early")
		}
	}
	if m.may("magus/a", now) || !m.may("magus/b", now) || !m.may("magus/a", now.Add(time.Hour)) {
		t.Error("the limit is wrong")
	}
}

func TestCallsStayInTheirFolder(t *testing.T) {
	d := newDaemon(t)
	dir, away := d.activityDir("a"), t.TempDir()
	if d.calls("a") {
		t.Error("calls without a folder")
	}
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(away, "x"), nil, 0o600)
	os.Symlink(away, filepath.Join(dir, "out"))
	if d.calls("a") {
		t.Error("followed a link out of the folder")
	}
	os.Remove(filepath.Join(dir, "out"))
	os.MkdirAll(filepath.Join(dir, "out"), 0o700)
	if d.calls("a") {
		t.Error("calls in an empty folder")
	}
	os.WriteFile(filepath.Join(dir, "out", "x"), nil, 0o600)
	if !d.calls("a") {
		t.Error("missed a call")
	}
}
