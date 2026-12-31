package daemon

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// tokenCalls is what a program with a token may do: watch agents, turn them on
// and off, and give them work. It cannot answer an agent's prompts, read its
// screen, or add, move or delete anything.
var tokenCalls = []string{
	"GET /v1/all",
	"GET /v1/hosts/{host}/events",
	"GET /v1/hosts/{host}/agents/{name}",
	"PUT /v1/hosts/{host}/agents/{name}/state",
	"POST /v1/hosts/{host}/agents/{name}/restart",
	"GET /v1/hosts/{host}/agents/{name}/job",
	"POST /v1/hosts/{host}/agents/{name}/job",
}

const tokenPrefix = "agentctl_"

type savedToken struct {
	Hash string    `json:"hash"`
	Made time.Time `json:"made"`
}

// tokens are for programs that use this host's REST API over HTTPS. Only their
// hashes are kept.
type tokens struct {
	path string
	mu   sync.Mutex
	all  map[string]savedToken // by name
}

func openTokens(home string) (*tokens, error) {
	t := &tokens{path: filepath.Join(home, "tokens.json"), all: map[string]savedToken{}}
	b, err := os.ReadFile(t.path)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return nil, err
	}
	return t, json.Unmarshal(b, &t.all)
}

// change saves what f makes of the tokens.
func (t *tokens) change(f func(map[string]savedToken) error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	next := map[string]savedToken{}
	maps.Copy(next, t.all)
	if err := f(next); err != nil {
		return err
	}
	b, err := json.Marshal(next)
	if err == nil {
		err = writeFile(t.path, b)
	}
	if err == nil {
		t.all = next
	}
	return err
}

func (t *tokens) add(name string) (api.NewToken, error) {
	if !nameOK(name) {
		return api.NewToken{}, badf("a token's name can have a-z, 0-9 and dashes")
	}
	tok := tokenPrefix + strings.ToLower(rand.Text()+rand.Text())
	return api.NewToken{Token: tok}, t.change(func(all map[string]savedToken) error {
		if _, ok := all[name]; ok {
			return badf("there is already a token called %s; delete it first with: agentctl token rm %s", name, name)
		}
		all[name] = savedToken{tokenHash(tok), time.Now()}
		return nil
	})
}

func (t *tokens) remove(name string) error {
	return t.change(func(all map[string]savedToken) error {
		if _, ok := all[name]; !ok {
			return badf("no token called %q", name)
		}
		delete(all, name)
		return nil
	})
}

func (t *tokens) list() []api.Token {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := []api.Token{}
	for name, x := range t.all {
		out = append(out, api.Token{Name: name, Made: x.Made})
	}
	slices.SortFunc(out, func(a, b api.Token) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// valid compares hashes, so timing says nothing useful about a token.
func (t *tokens) valid(tok string) bool {
	if !strings.HasPrefix(tok, tokenPrefix) {
		return false
	}
	h := tokenHash(tok)
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, x := range t.all {
		if x.Hash == h {
			return true
		}
	}
	return false
}

// handler serves requests that carry a token.
func (t *tokens) handler(calls http.Handler) http.Handler {
	m := http.NewServeMux()
	for _, p := range tokenCalls {
		m.Handle(p, calls)
	}
	m.HandleFunc("POST /v1/hosts/{host}/agents/{name}/input", func(w http.ResponseWriter, r *http.Request) {
		q, err := decode[api.InputRequest](r)
		if err == nil && q.Key != "" {
			err = badf("a token can send text, but not press keys")
		}
		if err != nil {
			reply(w, nil, err)
			return
		}
		q.Unattended = true
		b, _ := json.Marshal(q)
		r = r.Clone(r.Context())
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
		calls.ServeHTTP(w, r)
	})
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		status(w, http.StatusForbidden, errors.New("A token cannot do that. See the README for what it can do."))
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !t.valid(tok) {
			status(w, http.StatusUnauthorized, errors.New("That token is not valid on this host."))
			return
		}
		m.ServeHTTP(w, r)
	})
}
