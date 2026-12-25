package daemon

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func openMaster() (*os.File, string, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, "", fmt.Errorf("pty: %w", err)
	}
	var unlock int32
	if err := ioctl(master, syscall.TIOCSPTLCK, unsafe.Pointer(&unlock)); err != nil {
		master.Close()
		return nil, "", fmt.Errorf("pty: %w", err)
	}
	var n uint32
	if err := ioctl(master, syscall.TIOCGPTN, unsafe.Pointer(&n)); err != nil {
		master.Close()
		return nil, "", fmt.Errorf("pty: %w", err)
	}
	return master, "/dev/pts/" + strconv.Itoa(int(n)), nil
}

// openSlave opens the slave side the child's terminal runs on.
func openSlave(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
}

// hangup does nothing: closing the master hangs the terminal up, which
// sends its processes SIGHUP.
func (p *ptyProc) hangup() {}

// PasswordMode reports whether the terminal is in canonical no-echo mode
// (ICANON set and ECHO cleared), as sudo, ssh, and `read -s` use for hidden
// password input.
func (p *ptyProc) PasswordMode() bool {
	if p == nil || p.master == nil {
		return false
	}
	c, err := p.master.SyscallConn()
	if err != nil {
		return false
	}
	pw := false
	_ = c.Control(func(fd uintptr) {
		if t, err := unix.IoctlGetTermios(int(fd), unix.TCGETS); err == nil {
			pw = t.Lflag&unix.ICANON != 0 && t.Lflag&unix.ECHO == 0
		}
	})
	return pw
}
