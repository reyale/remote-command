package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// job gives an agent one piece of work, or shows its latest. The daemon runs it,
// so it goes on if this command is interrupted.
func job(c *api.Client, name string, args []string) error {
	path := api.AgentPath(name, "job")
	var j api.Job
	if len(args) == 0 {
		if err := c.Do("GET", path, nil, &j); err != nil {
			return err
		}
		fmt.Printf("%s, started %s", j.State, j.Started.Local().Format("2006-01-02 15:04"))
		if !j.Ended.IsZero() {
			fmt.Printf(", took %s", j.Ended.Sub(j.Started).Round(time.Second))
		}
		fmt.Printf("\n%s\n", j.Text)
		return ended(j, false)
	}
	if strings.HasPrefix(args[0], "-") && args[0] != "-" {
		return errors.New(`usage: agentctl job NAME "WHAT TO DO" [--new] [--wait] [--hours 12]`)
	}
	text := args[0]
	if text == "-" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		if err != nil {
			return err
		}
		text = string(b)
	}
	f := flag.NewFlagSet("job", flag.ContinueOnError)
	fresh := f.Bool("new", false, "start a fresh conversation for it")
	wait := f.Bool("wait", false, "wait for the end and print the agent's last message")
	hours := f.Float64("hours", 0, "give up after this long (default 12)")
	if err := parse(f, args[1:]); err != nil {
		return err
	}
	if err := c.Do("POST", path, api.JobRequest{Text: text, Fresh: *fresh, Hours: *hours}, &j); err != nil {
		return err
	}
	if !*wait {
		fmt.Printf("Started. See how it goes with: agentctl job %s\n", name)
		return nil
	}
	mine, was, misses := j.Started, "", 0
	for {
		if j.State != was {
			fmt.Fprintln(os.Stderr, j.State)
			was = j.State
		}
		if !j.Ended.IsZero() {
			return ended(j, true)
		}
		time.Sleep(2 * time.Second)
		var now api.Job
		if err := c.Do("GET", path, nil, &now); err != nil {
			if misses++; misses > 30 {
				return err
			}
			continue // the daemon may be restarting
		}
		misses = 0
		if !now.Started.Equal(mine) {
			return errors.New("the agent has another job by now")
		}
		j = now
	}
}

func ended(j api.Job, fail bool) error {
	if j.Result != "" {
		fmt.Printf("\n%s\n", j.Result)
	}
	if j.Note == "" {
		return nil
	}
	if fail && j.State == api.JobFailed {
		return errors.New(j.Note)
	}
	fmt.Println("\nNote:", j.Note)
	return nil
}
