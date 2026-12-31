package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/reyale/remote-command/internal/api"
)

// plainScreen undoes what tmux set up in this terminal, for when it was cut off
// and could not do so: the second screen, mouse and paste reports, hidden cursor.
const plainScreen = "\x1b[?1049l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1006l\x1b[?2004l\x1b[?1l\x1b>\x1b[?25h\x1b[0m\r\n"

// attachFar shows an agent on another node in this terminal, through the daemons.
func attachFar(c *api.Client, name string, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected %q", args[0])
	}
	if !interactive() {
		return errors.New("attach needs a terminal")
	}
	f, err := c.Terminal(name)
	if err != nil {
		return err
	}
	defer f.Close()
	fd := os.Stdin.Fd()
	old, err := ioctlTermios(fd)
	if err != nil {
		return err
	}
	size := func() error {
		cols, rows, err := windowSize(os.Stdout.Fd())
		if err != nil || cols == 0 || rows == 0 {
			cols, rows = 80, 24
		}
		return f.Send(api.FrameSize, api.Size(cols, rows))
	}
	if err := size(); err != nil {
		return err
	}
	if err := setTermios(fd, raw(old)); err != nil {
		return err
	}
	defer setTermios(fd, old)

	sig := make(chan os.Signal, 4)
	signal.Notify(sig, syscall.SIGWINCH, syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	go func() {
		for s := range sig {
			if s != syscall.SIGWINCH {
				f.Close() // which ends the loop below
				return
			}
			size()
		}
	}()
	go func() {
		b := make([]byte, 16<<10)
		for {
			n, err := os.Stdin.Read(b)
			if n > 0 && f.Send(api.FrameData, b[:n]) != nil {
				return
			}
			if err != nil {
				f.Close()
				return
			}
		}
	}()
	for {
		kind, b, err := f.Receive()
		if err != nil {
			os.Stdout.WriteString(plainScreen)
			return fmt.Errorf("lost contact with %s; it carries on, so you can attach again", name)
		}
		switch kind {
		case api.FrameData:
			if _, err := os.Stdout.Write(b); err != nil {
				return err
			}
		case api.FrameEnd:
			if len(b) == 1 && b[0] == 0 {
				return nil
			}
			return fmt.Errorf("the terminal of %s closed", name)
		}
	}
}
