package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/reyale/remote-command/internal/api"
)

// Linked hosts keep the same recipes: Dockerfiles that add to the standard image.
// Each host has them all, in files that the owner can also edit directly. Built
// images are not shared.

const (
	maxRecipe  = 64 << 10
	maxRecipes = 200 // with deleted ones
	maxPast    = 30
)

// recipeHead is what hosts compare. The hash tells whether two copies differ, and
// the version which one is newer. Clocks are not used, since they can be wrong.
type recipeHead struct {
	Name    string `json:"name"`
	Version int64  `json:"version"`
	Hash    string `json:"hash"` // of the text; empty for a deleted recipe
}

type recipeMeta struct {
	recipeHead
	Past []string `json:"past,omitempty"` // hashes of earlier texts, the latest last
	By   string   `json:"by"`             // host where it was last changed
}

// recipe is what one host sends another.
type recipe struct {
	recipeMeta
	Text string `json:"text"`
}

type recipes struct {
	host string
	dir  string
	gone func(name string) // called when another host's deletion arrives

	mu   sync.Mutex
	meta map[string]recipeMeta
}

func hashText(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func openRecipes(home, host string) (*recipes, error) {
	r := &recipes{host: host, dir: filepath.Join(home, "images"), meta: map[string]recipeMeta{}, gone: func(string) {}}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(r.index())
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	return r, json.Unmarshal(b, &r.meta)
}

func (r *recipes) index() string           { return filepath.Join(r.dir, "index.json") }
func (r *recipes) file(name string) string { return filepath.Join(r.dir, name+".Dockerfile") }

// recipeNameOK leaves out names of agentctl's own images.
func recipeNameOK(n string) bool { return nameOK(n) && n != "base" && n != "test" }

func checkText(s string) error {
	if strings.TrimSpace(s) == "" || len(s) > maxRecipe || !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return badf("a recipe must be text of at most %d KB", maxRecipe>>10)
	}
	return nil
}

// The functions below need the lock.

func (r *recipes) save() error {
	b, err := json.MarshalIndent(r.meta, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(r.index(), b)
}

func (r *recipes) text(name string) (string, error) {
	b, err := os.ReadFile(r.file(name))
	return string(b), err
}

func after(m recipeMeta, hash, host string) recipeMeta {
	past := append(slices.Clone(m.Past), m.Hash)
	if m.Version == 0 {
		past = nil
	}
	return recipeMeta{recipeHead{m.Name, m.Version + 1, hash}, past[max(0, len(past)-maxPast):], host}
}

// put writes a recipe's text and then its entry. If it stops in between, the
// next scan takes the text for an edit by hand, so nothing is lost.
func (r *recipes) put(m recipeMeta, text string) error {
	if _, known := r.meta[m.Name]; !known && len(r.meta) >= maxRecipes {
		return badf("there are too many recipes")
	}
	if m.Hash == "" {
		if err := os.Remove(r.file(m.Name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else if old, err := r.text(m.Name); err != nil || old != text {
		if err := writeFile(r.file(m.Name), []byte(text)); err != nil {
			return err
		}
	}
	old, known := r.meta[m.Name]
	r.meta[m.Name] = m
	if err := r.save(); err != nil {
		if delete(r.meta, m.Name); known {
			r.meta[m.Name] = old
		}
		return err
	}
	return nil
}

// scan takes in files that were edited, added or lost outside agentctl.
func (r *recipes) scan() {
	files, err := os.ReadDir(r.dir)
	if err != nil {
		return
	}
	there := map[string]bool{}
	for _, f := range files {
		name, ok := strings.CutSuffix(f.Name(), ".Dockerfile")
		if !ok || !recipeNameOK(name) || !f.Type().IsRegular() {
			continue
		}
		there[name] = true
		text, err := r.text(name)
		if err != nil || checkText(text) != nil {
			continue // perhaps in the middle of being written
		}
		m := r.meta[name]
		m.Name = name
		if h := hashText(text); h != m.Hash {
			if err := r.put(after(m, h, r.host), text); err != nil {
				log.Printf("recipe %s: %v", name, err)
			}
		}
	}
	changed := false
	for name, m := range r.meta {
		// A lost file is not a wish to delete the recipe everywhere: forget it
		// here, and it comes back from a linked host if there is one.
		if m.Hash != "" && !there[name] {
			delete(r.meta, name)
			changed = true
		}
	}
	if changed {
		if err := r.save(); err != nil {
			log.Printf("recipes: %v", err)
		}
	}
}

// ---- For the rest of the daemon

func (r *recipes) heads() []recipeHead {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scan()
	out := []recipeHead{}
	for _, m := range r.meta {
		out = append(out, m.recipeHead)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (r *recipes) get(name string) (recipe, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scan()
	m, ok := r.meta[name]
	if !ok || m.Hash == "" {
		return recipe{recipeMeta: m}, false
	}
	text, err := r.text(name)
	return recipe{m, text}, err == nil
}

// edit saves a new text. was is the hash of the one it is based on, so that an
// edit made meanwhile, perhaps on another host, is not overwritten.
func (r *recipes) edit(name, text, was string) error {
	if !recipeNameOK(name) {
		return badf("an image's name uses a-z, 0-9 and dashes, up to 31 characters, and cannot be base or test")
	}
	if err := checkText(text); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scan()
	m := r.meta[name]
	m.Name = name
	h := hashText(text)
	switch {
	case m.Hash == h:
		return nil
	case m.Hash != was:
		return badf("%s was changed meanwhile; open it again", name)
	}
	return r.put(after(m, h, r.host), text)
}

func (r *recipes) remove(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scan()
	m, ok := r.meta[name]
	if !ok || m.Hash == "" {
		return badf("no image called %q", name)
	}
	return r.put(after(m, "", r.host), "")
}

// newer reports whether another host's copy replaces ours. All hosts must come to
// the same answer. A deletion loses against an edit made at the same time.
func newer(theirs, ours recipeHead) bool {
	return theirs.Version > ours.Version || theirs.Version == ours.Version && theirs.Hash > ours.Hash
}

// wanted returns the recipes to fetch from a host that has these.
func (r *recipes) wanted(theirs []recipeHead) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, h := range theirs {
		if recipeNameOK(h.Name) && h.Version > 0 && newer(h, r.meta[h.Name].recipeHead) {
			out = append(out, h.Name)
		}
	}
	return out
}

// adopt takes over a recipe from a linked host if it is newer. If ours was edited
// without knowing of theirs, ours is kept under another name.
func (r *recipes) adopt(x recipe) error {
	if !recipeNameOK(x.Name) || x.Version < 1 || len(x.Past) > maxPast || !hostName.MatchString(x.By) {
		return errors.New("damaged recipe")
	}
	if x.Hash != "" && (checkText(x.Text) != nil || hashText(x.Text) != x.Hash) {
		return errors.New("the recipe's text does not match its hash")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scan()
	ours, known := r.meta[x.Name]
	if known && !newer(x.recipeHead, ours.recipeHead) {
		return nil
	}
	if known && ours.Hash != "" && ours.Hash != x.Hash && !slices.Contains(x.Past, ours.Hash) {
		if err := r.keepCopy(ours); err != nil {
			return fmt.Errorf("keeping our own edit: %w", err)
		}
	}
	if err := r.put(x.recipeMeta, x.Text); err != nil {
		return err
	}
	if known && ours.Hash != "" && x.Hash == "" {
		go r.gone(x.Name)
	}
	return nil
}

// keepCopy saves an edit that lost under a name made from the host it came from.
// Every host that has this edit makes the same copy.
func (r *recipes) keepCopy(m recipeMeta) error {
	text, err := r.text(m.Name)
	if err != nil {
		return err
	}
	by := strings.Trim(strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			return c
		}
		return '-'
	}, strings.ToLower(m.By)), "-")
	by = by[:min(len(by), 12)]
	for i := 1; i < 100; i++ {
		end := "-" + by
		if i > 1 {
			end += fmt.Sprintf("-%d", i)
		}
		name := strings.TrimRight(m.Name[:min(len(m.Name), 31-len(end))], "-") + end
		old, taken := r.meta[name]
		if taken && old.Hash == m.Hash {
			return nil
		}
		if !taken {
			log.Printf("recipe %s was edited on two hosts at once; the edit from %s is now %s", m.Name, m.By, name)
			return r.put(recipeMeta{recipeHead{name, 1, m.Hash}, nil, m.By}, text)
		}
	}
	return errors.New("no free name")
}

// Recipe returns a recipe's text, for showing and editing.
func (d *Daemon) Recipe(name string) (api.Recipe, error) {
	x, ok := d.recipes.get(name)
	if !ok {
		return api.Recipe{}, badf("no image called %q; make it with: agentctl image edit %s", name, name)
	}
	return api.Recipe{Text: x.Text, Hash: x.Hash, Version: x.Version, By: x.By}, nil
}
