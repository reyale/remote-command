package main

import (
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

func ioctlTermios(fd uintptr) (syscall.Termios, error) {
	var t syscall.Termios
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	if e != 0 {
		return t, e
	}
	return t, nil
}

func setTermios(fd uintptr, t syscall.Termios) error {
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TCSETS, uintptr(unsafe.Pointer(&t)))
	if e != 0 {
		return e
	}
	return nil
}

// hideInput stops the terminal showing what is typed until restore is called.
// Ctrl-C restores it too.
func hideInput(fd uintptr) (restore func(), err error) {
	old, err := ioctlTermios(fd)
	if err != nil {
		return nil, err
	}
	hidden := old
	hidden.Lflag &^= syscall.ECHO
	if err := setTermios(fd, hidden); err != nil {
		return nil, err
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		if _, ok := <-sig; ok {
			setTermios(fd, old)
			os.Exit(130)
		}
	}()
	return func() {
		signal.Stop(sig)
		close(sig)
		setTermios(fd, old)
	}, nil
}

// raw is t with every key passed on as it is, Ctrl-C too.
func raw(t syscall.Termios) syscall.Termios {
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON
	t.Oflag &^= syscall.OPOST
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	t.Cflag = t.Cflag&^(syscall.CSIZE|syscall.PARENB) | syscall.CS8
	t.Cc[syscall.VMIN], t.Cc[syscall.VTIME] = 1, 0
	return t
}

func windowSize(fd uintptr) (cols, rows uint16, err error) {
	var s [4]uint16
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&s))); e != 0 {
		return 0, 0, e
	}
	return s[1], s[0], nil
}
