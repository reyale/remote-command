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
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/reyale/remote-command/internal/api"
)

func clusterCmd(c *api.Client, args []string) error {
	use := errors.New("usage: agentctl cluster ls | add NAME | rm NAME")
	if len(args) == 0 {
		return use
	}
	switch cmd := args[0]; {
	case cmd == "ls" && len(args) == 1:
		var cs []api.Cluster
		if err := c.Do("GET", "/v1/clusters", nil, &cs); err != nil {
			return err
		}
		if len(cs) == 0 {
			fmt.Println("No clusters run on this host. Add one from elsewhere with: agentctl cluster add NAME")
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
		fmt.Fprintln(w, "NAME\tSTATUS\tADDED\tNAMESPACE\tREGISTRY")
		for _, x := range cs {
			added := "by hand"
			if x.Found {
				added = "found here"
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", x.Name, x.Status, added, x.Namespace, cmp.Or(x.Registry, "none; see: agentctl cluster add -h"))
		}
		return w.Flush()
	case cmd == "rm" && len(args) == 2:
		var v api.Cluster
		if err := c.Do("DELETE", "/v1/clusters/"+url.PathEscape(args[1]), nil, &v); err != nil {
			return err
		}
		fmt.Println(args[1], "is off the list. Its namespace and the images in its registry are still there.")
		if v.Found {
			fmt.Printf("It is not looked for any more; to have it back: agentctl cluster add %s\n", args[1])
		}
		return nil
	case cmd == "add" && len(args) >= 2 && !strings.HasPrefix(args[1], "-"):
		return clusterAdd(c, args[1], args[2:])
	}
	return use
}

func clusterAdd(c *api.Client, name string, args []string) error {
	f := flag.NewFlagSet("cluster add", flag.ContinueOnError)
	q := api.ClusterRequest{Name: name}
	f.StringVar(&q.Kubeconfig, "kubeconfig", "", "file that gives access to the cluster (default: the one kubectl uses)")
	f.StringVar(&q.Context, "context", "", "which cluster in that file (default: the current one)")
	f.StringVar(&q.Namespace, "namespace", "agentctl", "namespace for the agents, made if needed")
	f.StringVar(&q.Registry, "registry", "", "where to send images, as in ghcr.io/NAME (default: what the cluster says)")
	f.StringVar(&q.PullRegistry, "pull-registry", "", "the same registry as the cluster's nodes reach it, if that differs")
	f.StringVar(&q.PullSecret, "pull-secret", "", "secret in the namespace that lets the cluster read the registry")
	f.IntVar(&q.StorageGB, "storage", 20, "GB of storage for each agent")
	if err := parse(f, args); err != nil {
		return err
	}
	var known []api.Cluster
	if err := c.Do("GET", "/v1/clusters", nil, &known); err != nil {
		return err
	}
	// A discovered one keeps its own kubeconfig unless told otherwise.
	found := q.Context == "" && slices.ContainsFunc(known, func(k api.Cluster) bool { return k.Found && k.Name == name })
	if q.Kubeconfig == "" && !found {
		q.Kubeconfig = os.Getenv("KUBECONFIG")
		if strings.Contains(q.Kubeconfig, string(filepath.ListSeparator)) {
			return errors.New("KUBECONFIG names several files; choose one with --kubeconfig")
		}
	}
	if q.Kubeconfig != "" { // else the daemon knows what to use
		var err error
		if q.Kubeconfig, err = filepath.Abs(q.Kubeconfig); err != nil {
			return err
		}
	}
	var v api.Cluster
	if err := c.Do("POST", "/v1/clusters", q, &v); err != nil {
		return err
	}
	fmt.Printf("Added %s: namespace %s, images through %s\n", v.Name, v.Namespace, v.Registry)
	fmt.Printf("Next: agentctl add %s/NAME --type claude --repo PATH_OR_URL\n", v.Name)
	return nil
}

// fetch brings an agent's commits from a cluster into the repository in the
// current folder, as branches of a remote with the agent's name.
func fetch(c *api.Client, name string, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected %q", args[0])
	}
	if exec.Command("git", "rev-parse", "--git-dir").Run() != nil {
		return errors.New("run this in your own copy of the repository")
	}
	var cmd api.Command
	if err := c.Do("GET", api.AgentPath(name, "git"), nil, &cmd); err != nil {
		return err
	}
	_, short, _ := strings.Cut(name, "/")
	p := exec.Command("git", "-c", "protocol.ext.allow=always", "fetch", extURL(cmd.Argv), "+refs/heads/*:refs/remotes/"+short+"/*")
	p.Stdout, p.Stderr = os.Stdout, os.Stderr
	if err := p.Run(); err != nil {
		return fmt.Errorf("git could not fetch: %v", err)
	}
	fmt.Printf("Its branches are here as %s/...; to see them: git branch -r --list '%s/*'\n", short, short)
	return nil
}

// extURL makes git run a command to talk to the other side.
func extURL(argv []string) string {
	var out []string
	for _, a := range argv {
		out = append(out, strings.NewReplacer("%", "%%", " ", "% ").Replace(a))
	}
	return "ext::" + strings.Join(out, " ")
}
