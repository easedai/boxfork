package guest

import (
	"os/exec"
	"syscall"
	"unsafe"
)

// The values of waitid(2), the same on amd64 and arm64.
const (
	pPID      = 1
	wStopped  = 0x2
	wExited   = 0x4
	wNoWait   = 0x1000000
	cldExited = 1
	cldKilled = 2
	cldDumped = 3
	cldStop   = 5
)

// waitProgram waits for the program of a terminal to end. It learns of the
// end without collecting the program, so that the number of the program and
// of its group stay its own while gone runs, and only then collects it
// with cmd.Wait. A stop of the program by a stop signal of the terminal
// calls stopped with that signal.
//
// Where the kernel refuses such a wait, it waits with cmd.Wait and calls
// gone after it.
func waitProgram(cmd *exec.Cmd, stopped func(syscall.Signal), gone func()) error {
	pid := cmd.Process.Pid
	for {
		code, status, err := waitid(pid, wExited|wStopped|wNoWait)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			break
		}
		switch code {
		case cldExited, cldKilled, cldDumped:
			gone()
			return cmd.Wait()
		case cldStop:
			// The stop is taken here, or the next wait gives it again. A
			// program that went on meanwhile has nothing to take.
			taken, _, err := waitid(pid, wStopped|syscall.WNOHANG)
			if err != nil || taken != cldStop {
				continue
			}
			switch sig := syscall.Signal(status); sig {
			case syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU:
				stopped(sig)
			}
		}
	}
	err := cmd.Wait()
	gone()
	return err
}

// waitid waits for a state change of pid and gives its code and status,
// as the fields si_code and si_status of the siginfo_t of the kernel.
func waitid(pid, options int) (code, status int, err error) {
	var info [128]byte
	_, _, e := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&info[0])), uintptr(options), 0, 0)
	if e != 0 {
		return 0, 0, e
	}
	return int(*(*int32)(unsafe.Pointer(&info[8]))), int(*(*int32)(unsafe.Pointer(&info[24]))), nil
}
