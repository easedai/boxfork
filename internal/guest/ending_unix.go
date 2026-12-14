//go:build linux || darwin

package guest

import (
	"os"
	"syscall"
	"time"
)

// takeNow reads f until a read would wait, f ends, max bytes came, or wait
// passed. f is in the poller, so its descriptor does not block.
func takeNow(f *os.File, max int, wait time.Duration) []byte {
	rc, err := f.SyscallConn()
	if err != nil {
		return nil
	}
	var out []byte
	buf := make([]byte, 64<<10)
	start := time.Now()
	rc.Read(func(fd uintptr) bool {
		for len(out) < max && time.Since(start) < wait {
			n, err := syscall.Read(int(fd), buf[:min(len(buf), max-len(out))])
			if n > 0 {
				out = append(out, buf[:n]...)
				continue
			}
			if err == syscall.EINTR {
				continue
			}
			// EAGAIN: nothing now. 0 or EIO: the output ended.
			break
		}
		return true
	})
	return out
}
