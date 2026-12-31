package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const from = "FROM agentctl/base:latest\n"

func registry(t *testing.T, host string) *recipes {
	t.Helper()
	r, err := openRecipes(t.TempDir(), host)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// pull does what a check between two hosts does.
func pull(t *testing.T, to, from *recipes) {
	t.Helper()
	for _, n := range to.wanted(from.heads()) {
		x, _ := from.get(n)
		if err := to.adopt(x); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
}

func change(t *testing.T, r *recipes, name, text string) {
	t.Helper()
	x, _ := r.get(name)
	if err := r.edit(name, text, x.Hash); err != nil {
		t.Fatal(err)
	}
}

func texts(r *recipes) string {
	var out []string
	for _, h := range r.heads() {
		if x, ok := r.get(h.Name); ok {
			out = append(out, h.Name+"="+strings.TrimSpace(strings.TrimPrefix(x.Text, from)))
		}
	}
	return strings.Join(out, " ")
}

func same(t *testing.T, a, b *recipes, want string) {
	t.Helper()
	for range 3 {
		pull(t, a, b)
		pull(t, b, a)
	}
	if x, y := texts(a), texts(b); x != want || y != want {
		t.Errorf("got %q and %q, want %q", x, y, want)
	}
	if len(a.wanted(b.heads()))+len(b.wanted(a.heads())) > 0 {
		t.Error("they do not settle")
	}
}

func TestRecipesSpread(t *testing.T) {
	a, b := registry(t, "one"), registry(t, "two")
	change(t, a, "node", from+"A")
	same(t, a, b, "node=A")
	change(t, b, "node", from+"B")
	same(t, a, b, "node=B")
	change(t, a, "node", from+"A") // back to an earlier text
	same(t, a, b, "node=A")
	if err := a.remove("node"); err != nil {
		t.Fatal(err)
	}
	same(t, a, b, "") // the older copy does not bring it back
	change(t, b, "node", from+"C")
	same(t, a, b, "node=C")

	again, err := openRecipes(filepath.Dir(a.dir), "one")
	if err != nil || texts(again) != "node=C" {
		t.Errorf("after a restart: %q %v", texts(again), err)
	}
}

func TestRecipeEditsMadeApartAreBothKept(t *testing.T) {
	a, b, c := registry(t, "one"), registry(t, "Two.lan"), registry(t, "three")
	change(t, a, "node", from+"A")
	same(t, a, b, "node=A")
	same(t, a, c, "node=A")
	change(t, a, "node", from+"A2")
	change(t, a, "node", from+"A3") // two edits here, one there
	change(t, b, "node", from+"B2")
	same(t, a, b, "node=A3 node-two-lan=B2")
	same(t, b, c, "node=A3 node-two-lan=B2")

	// The same number of edits: both must pick the same one.
	change(t, a, "node", from+"X")
	change(t, b, "node", from+"Y")
	for range 3 {
		pull(t, a, b)
		pull(t, b, a)
	}
	if x := texts(a); x != texts(b) || !strings.Contains(x, "=X") || !strings.Contains(x, "=Y") {
		t.Errorf("%q and %q", x, texts(b))
	}

	// Deleting does not lose an edit that the other host had not sent yet.
	d, e := registry(t, "one"), registry(t, "two")
	change(t, d, "go", from+"1")
	same(t, d, e, "go=1")
	change(t, e, "go", from+"2")
	if err := d.remove("go"); err != nil {
		t.Fatal(err)
	}
	same(t, d, e, "go=2")
}

func TestRecipeFilesEditedByHand(t *testing.T) {
	a, b := registry(t, "one"), registry(t, "two")
	write := func(r *recipes, name, text string) {
		if err := os.WriteFile(filepath.Join(r.dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(a, "node.Dockerfile", from+"A")
	write(a, "Bad Name.Dockerfile", from)
	write(a, "base.Dockerfile", from)
	write(a, "notes.txt", "x")
	same(t, a, b, "node=A")
	write(b, "node.Dockerfile", from+"B")
	same(t, a, b, "node=B")
	write(b, "node.Dockerfile", "") // half written
	if got := b.heads(); len(got) != 1 || got[0].Version != 2 {
		t.Errorf("%+v", got)
	}
	os.Remove(b.file("node")) // lost, not deleted
	same(t, a, b, "node=B")
}

func TestBadRecipesAreRefused(t *testing.T) {
	a := registry(t, "one")
	for _, n := range []string{"", "base", "test", "../x", "a/b", "A", strings.Repeat("a", 32)} {
		if a.edit(n, from, "") == nil {
			t.Errorf("name %q", n)
		}
		if a.adopt(recipe{recipeMeta{recipeHead{n, 1, hashText(from)}, nil, "two"}, from}) == nil {
			t.Errorf("name %q from another host", n)
		}
	}
	for _, s := range []string{"", " \n", "a\x00b", "\xff", strings.Repeat("a", maxRecipe+1)} {
		if a.edit("x", s, "") == nil || a.adopt(recipe{recipeMeta{recipeHead{"x", 1, hashText(s)}, nil, "two"}, s}) == nil {
			t.Errorf("text %.10q", s)
		}
	}
	if a.adopt(recipe{recipeMeta{recipeHead{"x", 1, hashText("other")}, nil, "two"}, from}) == nil {
		t.Error("text that does not match its hash")
	}
	change(t, a, "x", from+"1")
	if a.edit("x", from+"2", "") == nil {
		t.Error("overwrote an edit made meanwhile")
	}
}

func TestRecipesGoOverTheLink(t *testing.T) {
	a, b := member(t, "one"), member(t, "two")
	link(t, a, b)
	if code, body := local(a, "PUT", "/v1/images/node", `{"text":"FROM agentctl/base:latest\n"}`); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	b.links.checkAll(t.Context())
	if got := texts(b.recipes); got != "node=" {
		t.Errorf("%q", got)
	}
	if code, body := local(a, "GET", "/v1/nodes/two/images/node", ""); code != 200 || !strings.Contains(body, `"version":1`) {
		t.Errorf("%d %s", code, body)
	}
	// Recipes change only on the host itself, never by a command from another.
	if code, _ := local(a, "PUT", "/v1/nodes/two/images/node", `{"text":"x"}`); code == 200 {
		t.Error("changed a recipe through a link")
	}
	if code, body := local(a, "PUT", "/v1/nodes/two/agents/blog/image", `{"image":"node"}`); code != 200 {
		t.Errorf("%d %s", code, body)
	}
	if r, _ := b.agent("blog"); r.Image != "agentctl-unit/node:latest" {
		t.Errorf("%+v", r)
	}
	if code, body := local(a, "PUT", "/v1/nodes/two/agents/blog/image", `{"image":"ubuntu"}`); code != 400 {
		t.Errorf("an image that is not from a recipe: %d %s", code, body)
	}
	a.links.checkAll(t.Context())
	if code, body := local(a, "DELETE", "/v1/images/node", ""); code != 400 || !strings.Contains(body, "used by two/blog") {
		t.Errorf("deleted one in use: %d %s", code, body)
	}
}

func TestWhenImagesAreStale(t *testing.T) {
	base := imageInfo{ID: "b1"}
	i := imageInfo{ID: "x"}
	i.Config.Labels = map[string]string{labelRecipe: "h", labelBase: "b1"}
	if s := stale(i, base, "h"); s != "" {
		t.Error(s)
	}
	if stale(i, base, "h2") == "" || stale(i, imageInfo{ID: "b2"}, "h") == "" || stale(imageInfo{}, base, "h") == "" {
		t.Error("a stale one was not noticed")
	}
}
