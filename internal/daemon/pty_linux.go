package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"unsafe"
)

// startInPty runs cmd in a new terminal of its own and returns the side to read
// its screen from and type to. Reading fails once cmd has ended.
func startInPty(cmd *exec.Cmd, cols, rows uint16) (*os.File, error) {
	m, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	var n, locked int32
	if err = ioctl(m, syscall.TIOCSPTLCK, unsafe.Pointer(&locked)); err == nil {
		err = ioctl(m, syscall.TIOCGPTN, unsafe.Pointer(&n))
	}
	if err == nil {
		err = resize(m, cols, rows)
	}
	if err != nil {
		m.Close()
		return nil, err
	}
	s, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		m.Close()
		return nil, err
	}
	defer s.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s, s, s
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		m.Close()
		return nil, err
	}
	return m, nil
}

func resize(f *os.File, cols, rows uint16) error {
	size := [4]uint16{rows, cols}
	return ioctl(f, syscall.TIOCSWINSZ, unsafe.Pointer(&size))
}

// ioctl leaves f as it is, unlike f.Fd, after which closing would not end a read.
func ioctl(f *os.File, call uintptr, arg unsafe.Pointer) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var e syscall.Errno
	if err := c.Control(func(fd uintptr) { _, _, e = syscall.Syscall(syscall.SYS_IOCTL, fd, call, uintptr(arg)) }); err != nil {
		return err
	}
	if e != 0 {
		return e
	}
	return nil
}
