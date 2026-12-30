package daemon

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// record is what the daemon must remember. Whether an agent is actually running
// is always asked of Docker, and its session ID lives in the agent's own volume.
type record struct {
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Auth     string  `json:"auth,omitempty"`
	Dir      string  `json:"dir"`
	Image    string  `json:"image"`
	MemoryMB int64   `json:"memory_mb"`
	CPUs     float64 `json:"cpus"`
	On       bool    `json:"on"`
	Failed   bool    `json:"failed,omitempty"`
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
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]record, 0, len(s.agents))
	for _, r := range s.agents {
		if !r.Removed {
			out = append(out, r)
		}
	}
	return out
}

// put saves r. Memory only changes once the disk has.
func (s *store) put(r record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]record, len(s.agents)+1)
	for k, v := range s.agents {
		next[k] = v
	}
	next[r.Name] = r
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
