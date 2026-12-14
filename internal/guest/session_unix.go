//go:build linux || darwin

package guest

import (
	"os"
	"syscall"
	"time"
	"unsafe"
)

// openTerminal opens a new terminal of size: the end that the helper reads
// and writes, and the end that the program gets.
func openTerminal(size TermSize) (master, slave *os.File, err error) {
	master, slave, err = openPTY()
	if err != nil {
		return nil, nil, err
	}
	// After the open of the second end: macOS gives no size to a terminal
	// that is open at one end only.
	if err := resizeTerminal(master, size); err != nil {
		master.Close()
		slave.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

// terminalAttr makes the program the leader of a session of its own, with
// its terminal as the terminal of that session, as a login gives it.
func terminalAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
}

// resizeTerminal sets the size of the terminal that t is an end of. The
// program gets SIGWINCH.
func resizeTerminal(t *os.File, size TermSize) error {
	ws := struct{ Row, Col, X, Y uint16 }{Row: size.Rows, Col: size.Cols}
	return control(t, func(fd uintptr) error {
		return ioctl(fd, syscall.TIOCSWINSZ, unsafe.Pointer(&ws))
	})
}

// control runs f on the descriptor of t. It does not take the descriptor
// out of the poller, as Fd does, so a close still ends a read or a write
// that waits on it.
func control(t *os.File, f func(fd uintptr) error) error {
	rc, err := t.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) { ferr = f(fd) }); err != nil {
		return err
	}
	return ferr
}

func ioctl(fd, req uintptr, arg unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

// endTypedInput gives a program that still reads its terminal the end of
// its input, as Linux gives it when the far end of the terminal closes, and
// no byte that the person did not send. The terminal of gVisor ends no read
// when its far end closes, and it has no line kill character.
//
// It sets the terminal to canonical mode and drops what the terminal holds
// for the program in one request, TCSETSF on Linux: a line that the person
// typed and did not send is gone, as a hangup of Linux drops it. Then it
// types the end-of-file character, which a read in canonical mode gives as
// the end, also in a program that set raw mode: no byte reaches it. It
// types the character a second time, for readline, which takes the first
// end on a line that holds characters as Ctrl-D. The two are two writes:
// gVisor does not wake a read for the second of two in one write.
func endTypedInput(master *os.File, replica string) {
	if replica == "" {
		return
	}
	r, err := os.OpenFile(replica, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return
	}
	defer r.Close()
	var tio syscall.Termios
	if control(r, func(fd uintptr) error { return ioctl(fd, getAttr, unsafe.Pointer(&tio)) }) != nil {
		return
	}
	tio.Lflag |= syscall.ICANON
	if tio.Cc[syscall.VEOF] == 0 {
		tio.Cc[syscall.VEOF] = 4
	}
	if control(r, func(fd uintptr) error { return ioctl(fd, setAttrDrop, unsafe.Pointer(&tio)) }) != nil {
		// Nothing is typed into a terminal that still holds what the
		// person did not send.
		return
	}
	eof := []byte{tio.Cc[syscall.VEOF]}
	master.Write(eof)
	time.Sleep(eofGap)
	master.Write(eof)
}

// eofGap is the time between the two end-of-file characters.
const eofGap = 100 * time.Millisecond
