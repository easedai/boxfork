package client

import (
	"bufio"
	"io"
	"time"
)

// ShellOn is a session that reads its frames from r, for a test of what
// the client makes of the end of its connection.
func ShellOn(r io.ReadWriteCloser) *Shell { return &Shell{conn: r, br: bufio.NewReader(r)} }

// BridgeOn is a bridge over rw, for the same.
func BridgeOn(rw io.ReadWriteCloser) *Bridge { return &Bridge{body: rw} }

// SetRestartWait sets how long a client waits for a restart of the daemon,
// and gives the function that sets it back.
func SetRestartWait(d time.Duration) func() {
	was := restartWait
	restartWait = d
	return func() { restartWait = was }
}
