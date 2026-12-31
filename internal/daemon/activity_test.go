package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

func TestWhenToNotify(t *testing.T) {
	type step struct {
		after time.Duration
		word  string
		want  string
	}
	for name, steps := range map[string][]step{
		"long task":          {{0, "ready", ""}, {0, "working", ""}, {time.Hour, "done", "done"}},
		"quick reply":        {{0, "working", ""}, {5 * time.Second, "done", ""}},
		"quick after long":   {{0, "working", ""}, {time.Hour, "done", "done"}, {time.Hour, "working", ""}, {time.Second, "done", ""}},
		"answered at once":   {{0, "working", ""}, {0, "waiting", ""}, {time.Second, "working", ""}},
		"unanswered prompt":  {{0, "working", ""}, {0, "waiting", ""}, {6 * time.Second, "unanswered", "waiting"}, {0, "unanswered", ""}},
		"waiting then done":  {{0, "working", ""}, {0, "unanswered", "waiting"}, {2 * time.Minute, "working", ""}, {time.Second, "done", "done"}},
		"error":              {{0, "working", ""}, {time.Second, "error", "error"}},
		"interrupted":        {{0, "working", ""}, {time.Hour, "ready", ""}},
		"turned off":         {{0, "working", ""}, {time.Hour, "", ""}, {time.Hour, "ready", ""}},
		"done without start": {{0, "done", ""}},
	} {
		now, tn := time.Now(), turn{}
		for i, s := range steps {
			now = now.Add(s.after)
			if got := tn.next(s.word, now); got != s.want {
				t.Errorf("%s, step %d: %q, not %q", name, i, got, s.want)
			}
		}
	}
}

func TestActivityFileIsNotTrusted(t *testing.T) {
	d := newDaemon(t)
	r := record{Name: "a", Type: "claude"}
	dir := d.activityDir("a")
	os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "activity")
	secret := filepath.Join(t.TempDir(), "elsewhere")
	os.WriteFile(secret, []byte("done\n"), 0o600)
	for name, c := range map[string]struct {
		set  func() error
		want string
	}{
		"good":   {func() error { return os.WriteFile(p, []byte("working\n"), 0o600) }, "working"},
		"other":  {func() error { return os.WriteFile(p, []byte("hacked\n"), 0o600) }, ""},
		"long":   {func() error { return os.WriteFile(p, []byte("done"+strings.Repeat(" x", 1<<20)), 0o600) }, ""},
		"none":   {func() error { return nil }, ""},
		"link":   {func() error { return os.Symlink(secret, p) }, ""},
		"pipe":   {func() error { return syscall.Mkfifo(p, 0o600) }, ""}, // must not hang
		"folder": {func() error { return os.Mkdir(p, 0o700) }, ""},
	} {
		os.Remove(p)
		if err := c.set(); err != nil {
			t.Fatal(err)
		}
		if got := d.activity(r); got != c.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

type ntfyServer struct {
	*httptest.Server
	got  chan map[string]any
	auth chan string
}

func fakeNtfy(t *testing.T, code int) ntfyServer {
	s := ntfyServer{got: make(chan map[string]any, 100), auth: make(chan string, 100)}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		json.NewDecoder(r.Body).Decode(&m)
		if r.Method != "POST" || r.URL.Path != "/" { // JSON goes to the root, not the topic
			t.Errorf("%s %s", r.Method, r.URL)
		}
		s.got <- m
		s.auth <- r.Header.Get("Authorization")
		w.WriteHeader(code)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestNotifications(t *testing.T) {
	d, s := newDaemon(t), fakeNtfy(t, 200)
	if err := d.notify.test(t.Context()); err == nil {
		t.Error("tested while off")
	}
	d.notify.send(d, "blog", "done") // is only listed while off
	if err := d.notify.set(api.NotifySettings{URL: s.URL + "/mine", Token: "tk_x"}); err != nil {
		t.Fatal(err)
	}
	go d.notify.run(t.Context())
	d.notify.send(d, "blog", "waiting")
	m := <-s.got
	if m["topic"] != "mine" || m["title"] != d.node+"/blog is waiting for you" || m["priority"] != 4.0 || <-s.auth != "Bearer tk_x" {
		t.Errorf("%v", m)
	}
	if fi, err := os.Stat(d.notify.path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Error("the topic and token can be read by others")
	}
	for range 3 * maxNotes {
		d.notify.send(d, "blog", "done")
	}
	d.notify.send(d, "other", "crash") // one noisy agent does not silence the rest
	n := 0
	for m = <-s.got; m["title"] != d.node+"/other was turned off"; m = <-s.got {
		n++
	}
	if n != maxNotes-2 {
		t.Errorf("sent %d", n)
	}
	// All of it is listed, the last one first, and still is after a restart.
	again, err := openNotifier(d)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range [][]api.Event{d.notify.recent(), again.recent()} {
		if len(l) != maxNotes+1 || l[0].Agent != "other" || l[0].Kind != "crash" || l[0].Target != d.links.id() || l[0].Node != d.node || l[maxNotes].Kind != "done" {
			t.Errorf("%d events: %+v", len(l), l)
		}
	}
	if d.notify.skip([]string{"nonsense"}) == nil {
		t.Error("took a kind that does not exist")
	}
	if err := d.notify.skip([]string{"done"}); err != nil {
		t.Fatal(err)
	}
	d.notify.send(d, "third", "done")
	d.notify.send(d, "third", "error")
	if m := <-s.got; m["title"] != d.node+"/third stopped" {
		t.Errorf("sent what was to be skipped: %v", m)
	}
	if l := d.notify.recent(); l[1].Kind != "done" {
		t.Errorf("not listed: %+v", l[1])
	}
	if err := d.notify.set(api.NotifySettings{}); err != nil || d.notify.target().Token != "" {
		t.Error("turning it off kept the token")
	}
}

func TestNotifyTestReportsProblems(t *testing.T) {
	for _, code := range []int{403, 302} {
		d, s := newDaemon(t), fakeNtfy(t, code)
		d.notify.set(api.NotifySettings{URL: s.URL + "/mine"})
		if err := d.notify.test(t.Context()); err == nil {
			t.Errorf("%d counted as sent", code)
		}
	}
}

func TestNotifyAddresses(t *testing.T) {
	d := newDaemon(t)
	for u, ok := range map[string]bool{
		"https://ntfy.sh/topic": true, "https://ntfy.sh/topic/": true, "http://192.168.1.5:8080/t": true, "http://nas.local/t": true,
		"http://ntfy.sh/topic": false, "ftp://ntfy.sh/t": false, "https://ntfy.sh/a/b": false, "https://u:p@ntfy.sh/t": false,
		"https://ntfy.sh/a?b=c": false, "https://": false, "https://ntfy.sh/a b": false,
	} {
		if err := d.notify.set(api.NotifySettings{URL: u}); (err == nil) != ok {
			t.Errorf("%s: %v", u, err)
		}
	}
	made := map[string]bool{}
	for range 2 {
		if err := d.notify.set(api.NotifySettings{URL: "https://ntfy.sh"}); err != nil {
			t.Fatal(err)
		}
		made[d.notify.target().URL] = true
	}
	for u := range made {
		if len(made) != 2 || len(u) != len("https://ntfy.sh/agentctl-")+20 {
			t.Errorf("%v", made)
		}
	}
}

func TestNotifySettingsAreShared(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	if err := b.notify.set(api.NotifySettings{URL: "https://ntfy.sh/two"}); err != nil {
		t.Fatal(err)
	}
	link(t, a, b)
	if a.notify.target().URL != "https://ntfy.sh/two" {
		t.Fatal("joining did not bring the settings")
	}
	a.notify.set(api.NotifySettings{URL: "https://ntfy.sh/new", Token: "tk_y"})
	a.links.checkAll(t.Context())
	if !reflect.DeepEqual(a.notify.target(), b.notify.target()) {
		t.Error("a change did not spread")
	}
	b.notify.set(api.NotifySettings{})
	b.links.checkAll(t.Context())
	if a.notify.target().URL != "" {
		t.Error("turning it off did not spread")
	}
	if a.notify.adopt(notifyTarget{URL: "http://example.com/x", Version: 99}, false) == nil {
		t.Error("took over a bad address")
	}
}
