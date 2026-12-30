package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/reyale/remote-command/internal/api"
	"github.com/reyale/remote-command/internal/daemon"
)

const newRecipe = `# Adds to the standard image. Linked hosts get this file too, so keep
# passwords and keys out of it. It cannot copy files from your machine.
FROM ` + daemon.DefaultImage + `
USER root

# For example:
# RUN apt-get update && apt-get install -y --no-install-recommends golang && rm -rf /var/lib/apt/lists/*

# Agents do not run as root, so keep this last line.
USER agent
`

func image(c *api.Client, args []string) error {
	use := errors.New("usage: agentctl image ls | update | edit | show | build | log | rm NAME")
	if len(args) == 0 {
		return use
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "update", "ls":
		if len(rest) > 0 {
			return fmt.Errorf("unexpected %q", rest[0])
		}
		if cmd == "ls" {
			return imageList(c)
		}
		return imageUpdate()
	case "edit", "show", "build", "log", "rm":
	default:
		return use
	}
	if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
		return fmt.Errorf("usage: agentctl image %s NAME", cmd)
	}
	host, name, ok := strings.Cut(rest[0], "/")
	if !ok {
		host, name = "", rest[0]
	} else if cmd != "build" && cmd != "log" {
		return errors.New("recipes are the same on all linked hosts, so leave the host out")
	}
	f := flag.NewFlagSet("image "+cmd, flag.ContinueOnError)
	var file string
	var force bool
	if cmd == "edit" {
		f.StringVar(&file, "file", "", "take the recipe from this file")
	}
	if cmd == "build" {
		f.BoolVar(&force, "force", false, "build even if it is up to date")
	}
	if err := parse(f, rest[1:]); err != nil {
		return err
	}
	switch cmd {
	case "edit":
		return imageEdit(c, name, file)
	case "show":
		var r api.Recipe
		if err := c.Do("GET", imagePath("", name, ""), nil, &r); err != nil {
			return err
		}
		fmt.Print(r.Text)
		return nil
	case "build":
		return buildImage(c, host, name, force)
	case "log":
		var s string
		if err := c.Do("GET", imagePath(host, name, "/log"), nil, &s); err != nil {
			return err
		}
		fmt.Print(s)
		return nil
	}
	if err := c.Do("DELETE", imagePath("", name, ""), nil, nil); err != nil {
		return err
	}
	fmt.Println(name, "deleted, on all linked hosts")
	return nil
}

func imagePath(host, name, sub string) string {
	p := "/v1/images/"
	if host != "" {
		p = "/v1/hosts/" + url.PathEscape(host) + "/images/"
	}
	return p + url.PathEscape(name) + sub
}

func imageEdit(c *api.Client, name, file string) error {
	var old api.Recipe
	text := newRecipe
	// An unknown name is a new recipe. A bad name is refused when saving.
	if err := c.Do("GET", imagePath("", name, ""), nil, &old); err == nil {
		text = old.Text
	} else if !strings.HasPrefix(err.Error(), "no image called") {
		return err
	}
	save := func(b []byte) error {
		return c.Do("PUT", imagePath("", name, ""), api.RecipeRequest{Text: string(b), Was: old.Hash}, nil)
	}
	done := func() {
		fmt.Printf("%s saved. It is built when an agent needs it, or now with: agentctl image build %s\n", name, name)
	}
	if file != "" {
		b, err := os.ReadFile(file)
		if err == nil {
			err = save(b)
		}
		if err == nil {
			done()
		}
		return err
	}
	dir, err := os.MkdirTemp("", "agentctl-edit-")
	if err != nil {
		return err
	}
	p := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		return err
	}
	editor := cmp.Or(os.Getenv("VISUAL"), os.Getenv("EDITOR"), "vi")
	e := exec.Command("sh", "-c", editor+` "$1"`, "sh", p) // it may have arguments
	e.Stdin, e.Stdout, e.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := e.Run(); err != nil {
		return fmt.Errorf("%s: %v; your text is in %s", editor, err, p)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	if string(b) == text {
		os.RemoveAll(dir)
		fmt.Println("Nothing changed.")
		return nil
	}
	if err := save(b); err != nil {
		return fmt.Errorf("%w\nyour text is in %s", err, p)
	}
	os.RemoveAll(dir)
	done()
	return nil
}

// buildImage builds an image if needed, or joins a build, and shows its output.
func buildImage(c *api.Client, host, name string, force bool) error {
	var r api.BuildReply
	if err := c.Do("POST", imagePath(host, name, "/build"), api.BuildRequest{Force: force}, &r); err != nil {
		return err
	}
	if !r.Started {
		fmt.Println(name, "is up to date")
		return nil
	}
	list := "/v1/images"
	if host != "" {
		list = "/v1/hosts/" + url.PathEscape(host) + "/images"
	}
	shown := ""
	for {
		// The state comes first, so that the log is complete once it says done.
		var is []api.Image
		if err := c.Do("GET", list, nil, &is); err != nil {
			return err
		}
		var log string
		if err := c.Do("GET", imagePath(host, name, "/log"), nil, &log); err != nil {
			return err
		}
		fmt.Print(unseen(shown, log))
		shown = log
		for _, i := range is {
			if i.Name != name || i.State == api.ImageBuilding {
				continue
			}
			if i.Failed {
				return errors.New(i.Note)
			}
			fmt.Println(name, "is built")
			return nil
		}
		time.Sleep(time.Second)
	}
}

// unseen returns what was added to a log of which only the end is kept.
func unseen(old, now string) string {
	if rest, ok := strings.CutPrefix(now, old); ok {
		return rest
	}
	end := old[max(0, len(old)-500):]
	if i := strings.LastIndex(now, end); i >= 0 {
		return now[i+len(end):]
	}
	return now
}

func imageList(c *api.Client) error {
	var hs []api.Host
	if err := c.Do("GET", "/v1/hosts", nil, &hs); err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "HOST\tIMAGE\tSTATE\tBUILT\tSIZE\tAGENTS")
	for _, h := range hs {
		if !h.Self && !h.Linked {
			continue
		}
		var is []api.Image
		if !h.Self && h.Status != "online" {
			fmt.Fprintf(w, "%s\t-\t%s\t-\t-\t-\n", h.Name, h.Status)
			continue
		}
		if err := c.Do("GET", "/v1/hosts/"+url.PathEscape(h.ID)+"/images", nil, &is); err != nil {
			fmt.Fprintf(w, "%s\t-\t%v\t-\t-\t-\n", h.Name, err)
			continue
		}
		for _, i := range is {
			built, size := "-", "-"
			if i.Built != nil {
				built, size = i.Built.Local().Format("2006-01-02"), fmt.Sprintf("%.1f GB", float64(i.SizeMB)/1000)
			}
			st := i.State
			if i.Note != "" {
				st += ": " + i.Note
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", h.Name, i.Name, st, built, size, cmp.Or(strings.Join(i.Agents, ", "), "-"))
		}
	}
	return w.Flush()
}
