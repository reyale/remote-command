package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/reyale/remote-command/internal/api"
)

// migrate moves an agent to another host or cluster. The daemon does the work, so
// it goes on if this command is interrupted.
func migrate(c *api.Client, name string, args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: agentctl migrate NAME HOST_OR_CLUSTER")
	}
	f := flag.NewFlagSet("migrate", flag.ContinueOnError)
	replace := f.Bool("replace", false, "delete an old copy of the agent there without asking")
	keep := f.Bool("keep", false, "leave the original behind, turned off")
	yes := f.Bool("yes", false, "do not ask, even if the agent is busy")
	if err := parse(f, args[1:]); err != nil {
		return err
	}
	to, err := findHost(c, strings.TrimSuffix(args[0], "/"))
	if err != nil {
		return err
	}
	if to.Target == "" {
		return fmt.Errorf("%s has an older agentctl; update it first", to.Name)
	}
	var a api.Agent
	if err := c.Do("GET", api.AgentPath(name, ""), nil, &a); err != nil {
		return err
	}
	if a.State == "running" && (a.Activity == api.ActivityWorking || a.Activity == api.ActivityWaiting) && !*yes {
		if !interactive() {
			return fmt.Errorf("%s is %s, and moving interrupts it; use --yes to do it anyway", name, a.Activity)
		}
		s, err := ask(bufio.NewReader(os.Stdin), fmt.Sprintf("%s is %s. Moving interrupts that, but keeps the conversation. Go on? [y/N] ", name, a.Activity))
		if err != nil || (s != "y" && s != "yes") {
			return errors.New("nothing was moved")
		}
	}
	q := api.MoveRequest{Target: to.Target, Keep: *keep}
	var r api.MoveReply
	if err := c.Do("POST", api.AgentPath(name, "move"), q, &r); err != nil {
		return err
	}
	if r.Old != nil {
		fmt.Printf("%s has an old copy of this agent, in %s.\n", to.Name, r.Old.Dir)
		if r.Old.Unchecked != "" {
			fmt.Println("  Could not check it for unsaved work:", r.Old.Unchecked)
		}
		if r.Old.Changes > 0 {
			fmt.Printf("  Files with changes that are not committed: %d\n", r.Old.Changes)
		}
		if r.Old.CommitCount > 0 {
			fmt.Printf("  Commits that the agent does not have: %d\n", r.Old.CommitCount)
			for _, s := range r.Old.Commits {
				fmt.Println("   ", s)
			}
		}
		if !*replace {
			if !interactive() {
				return errors.New("nothing was moved; use --replace to delete the old copy once the agent has arrived")
			}
			s, err := ask(bufio.NewReader(os.Stdin), "Delete it once the agent has arrived there? [y/N] ")
			if err != nil || (s != "y" && s != "yes") {
				return errors.New("nothing was moved")
			}
		}
		q.Replace, r = r.Old.Check, api.MoveReply{}
		if err := c.Do("POST", api.AgentPath(name, "move"), q, &r); err != nil {
			return err
		}
		if r.Old != nil {
			return errors.New("nothing was moved: the old copy has just changed; try again")
		}
	}
	last := ""
	for lost := 0; ; time.Sleep(time.Second) {
		var s api.MoveStatus
		if err := c.Do("GET", api.AgentPath(name, "move"), nil, &s); err != nil {
			if lost++; lost < 10 {
				continue
			}
			return fmt.Errorf("lost track of the move, which may still go on; see agentctl ls: %w", err)
		}
		lost = 0
		if s.State == "failed" {
			return errors.New(s.Message)
		}
		line := s.Message
		if s.TotalMB > 0 && strings.HasPrefix(line, "Copying") {
			line += fmt.Sprintf(" (%d MB)", s.TotalMB)
		}
		if line != last {
			fmt.Println(line)
			last = line
		}
		if s.State == "done" {
			break
		}
	}
	short := name[strings.Index(name, "/")+1:]
	if !to.Self {
		short = to.Name + "/" + short
	}
	fmt.Printf("From now on it is %s\n", short)
	return nil
}
