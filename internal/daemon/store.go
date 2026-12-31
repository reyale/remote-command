package daemon

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// record is what the daemon must remember. Whether an agent is actually running
// is always asked of Docker, and its session ID lives in the agent's own volume.
type record struct {
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Auth     string  `json:"auth,omitempty"`
	Dir      string  `json:"dir"`
	Shared   bool    `json:"shared,omitempty"` // the owner's folder, not a clone
	Source   string  `json:"source,omitempty"` // what Dir was cloned from
	Image    string  `json:"image"`
	MemoryMB int64   `json:"memory_mb"`
	CPUs     float64 `json:"cpus"`
	On       bool    `json:"on"`
	Failed   bool    `json:"failed,omitempty"`
	Moving   bool    `json:"moving,omitempty"` // being copied elsewhere, so it must stay off
	// Removed agents keep their record so that adding them again finds
	// their login, conversations and files.
	Removed bool `json:"removed,omitempty"`
}

type store struct {
	mu     sync.Mutex
	path   string
	agents map[string]record
}

func openStore(path string) (*store, error) {
	s := &store{path: path, agents: map[string]record{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	return s, json.Unmarshal(b, &s.agents)
}

func (s *store) get(name string) (record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.agents[name]
	return r, ok
}

func (s *store) all() []record {
	return slices.DeleteFunc(s.everything(), func(r record) bool { return r.Removed })
}

// everything includes removed agents. It is sorted by name.
func (s *store) everything() []record {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.SortedFunc(maps.Values(s.agents), func(a, b record) int { return strings.Compare(a.Name, b.Name) })
}

// put saves r. Memory only changes once the disk has.
func (s *store) put(r record) error {
	return s.change(func(m map[string]record) { m[r.Name] = r })
}

func (s *store) drop(name string) error {
	return s.change(func(m map[string]record) { delete(m, name) })
}

func (s *store) change(f func(map[string]record)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.agents)
	f(next)
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFile(s.path, b); err != nil {
		return err
	}
	s.agents = next
	return nil
}

// writeFile replaces a file in one step. Only the owner can read it.
func writeFile(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
