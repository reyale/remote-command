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
	if err := c.Do("POST", api.AgentPath(name, "move"), api.MoveRequest{Target: to.Target}, nil); err != nil {
		return err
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
	fmt.Printf("The old copy is kept, turned off. Once you are happy with the new one: agentctl remove %s --purge\n", name)
	return nil
}
