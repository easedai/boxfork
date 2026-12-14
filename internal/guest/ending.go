package guest

import (
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// EndingReader reads an output of a program: a pipe, or the far end of a
// terminal. Until the program ends it reads the output as it comes. At the
// end it takes what the output holds into memory, and gives that to its
// reader at the speed of the reader, and then io.EOF (decision 45).
//
// A job that the program left in the background can hold the output and
// write to it for good, so the output need not end when the program ends.
// What the program wrote before it ended is all in the output at that end:
// a reader of any speed gets it all. Only what a job writes after the end is
// cut, by EndCap and EndWait. No count of the kernel says how much the
// output holds: TIOCINQ on the far end of a terminal of Linux gives 4095 at
// most, and the terminal holds 20480 bytes, 135167 under gVisor.
type EndingReader struct {
	f *os.File
	// mu is held by each read of f, so that the take of the end comes after
	// a read that came first, and the bytes keep their order.
	mu      sync.Mutex
	ended   atomic.Bool
	taken   chan struct{}
	rest    []byte
	endOnce sync.Once
}

// EndCap is the most that End takes into memory: more than a terminal or a
// pipe can hold. EndWait is the most time it takes for that.
const (
	EndCap  = 4 << 20
	EndWait = 300 * time.Millisecond
)

// NewEndingReader reads f, which must be in the poller of Go, as a pipe of
// os.Pipe and a terminal of os.OpenFile are on Linux.
func NewEndingReader(f *os.File) *EndingReader {
	return &EndingReader{f: f, taken: make(chan struct{})}
}

// Read gives what f gives until End, and then what f held at the end.
func (r *EndingReader) Read(p []byte) (int, error) {
	for {
		if r.ended.Load() {
			<-r.taken
			r.mu.Lock()
			defer r.mu.Unlock()
			if len(r.rest) == 0 {
				return 0, io.EOF
			}
			n := copy(p, r.rest)
			r.rest = r.rest[n:]
			return n, nil
		}
		r.mu.Lock()
		if r.ended.Load() {
			r.mu.Unlock()
			continue
		}
		n, err := r.f.Read(p)
		r.mu.Unlock()
		if n > 0 {
			return n, nil
		}
		if errors.Is(err, os.ErrDeadlineExceeded) && r.ended.Load() {
			// End woke this read: the rest comes from memory.
			continue
		}
		return 0, err
	}
}

// End notes that the program ended, and takes what f holds now: each read
// that does not wait, up to EndCap bytes and for EndWait at most. A read
// that waits on f gives way to it first. A second call does nothing.
func (r *EndingReader) End() {
	r.endOnce.Do(func() {
		r.ended.Store(true)
		r.f.SetReadDeadline(time.Now())
		r.mu.Lock()
		r.f.SetReadDeadline(time.Time{})
		r.rest = takeNow(r.f, EndCap, EndWait)
		r.mu.Unlock()
		close(r.taken)
	})
}
