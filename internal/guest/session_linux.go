package guest

import (
	"os"
	"strconv"
	"syscall"
	"unsafe"
)

// openPTY opens the two ends of a new terminal.
func openPTY() (master, slave *os.File, err error) {
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	var n uint32
	err = control(master, func(fd uintptr) error {
		var unlock int32
		if err := ioctl(fd, syscall.TIOCSPTLCK, unsafe.Pointer(&unlock)); err != nil {
			return err
		}
		return ioctl(fd, syscall.TIOCGPTN, unsafe.Pointer(&n))
	})
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	slave, err = os.OpenFile("/dev/pts/"+strconv.Itoa(int(n)), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

// The requests of Linux for the attributes of a terminal: get them, and set
// them once the terminal dropped what it holds for its reader. They are the
// same on amd64 and arm64.
const (
	getAttr     = 0x5401 // TCGETS
	setAttrDrop = 0x5404 // TCSETSF
)
