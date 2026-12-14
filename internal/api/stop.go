package api

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"
)

// What a request that still runs gets when the daemon stops.
//
// The stop of the daemon waits for the requests that run, for as long as its
// grace lasts. A request that lasts longer, such as a long command, would
// then lose its connection with no word: its client could only say that the
// daemon was not reached, or that nobody knows if the command finished. So
// the daemon ends the work of each such request first, and answers it: 503
// daemon_stopping for a request whose answer has not started, and an error
// event of that code for a streamed command. A client of 0.4.1 shows the
// message of both, as it does for any error of the API.

// errStopped is the cause with which the stop ends a request that still runs.
var errStopped = errors.New("the daemon stopped before the request ended, and it ended the work of the request: " +
	"a command was ended with all that it started. What the request did before that is not known. " +
	"The sandboxes keep running: send the request again once the daemon runs, if it is still needed")

// commandStopped is what a streamed command that the stop ended says.
const commandStopped = "the daemon stopped while the command ran, and it ended the command with all that it started; " +
	"the sandbox keeps running. Run the command again once the daemon runs"

// toolStopped is the result of a tool call that the stop ended. It is a
// result and not an error answer, as each failed tool call is: a model
// reads it.
const toolStopped = "The boxfork daemon stopped before the call ended, and it ended the work of the call: " +
	"a command was ended with all that it started. What the call did before that is not known. " +
	"The sandboxes keep running: call the tool again once the daemon runs, if it is still needed."

// lastWords bounds how long the stop waits for the requests that it ended
// to send their answers.
const lastWords = 2 * time.Second

// stop ends the requests that still run when the grace of a stop is over.
type stop struct {
	once sync.Once
	ctx  context.Context
	end  context.CancelCauseFunc
}

// stopping is done once the stop ends the requests that still run.
func (s *Server) stopping() context.Context {
	s.stop.once.Do(func() { s.stop.ctx, s.stop.end = context.WithCancelCause(context.Background()) })
	return s.stop.ctx
}

// Shutdown stops hs as hs.Shutdown does: hs takes no new connection, and
// the requests that run get until ctx ends. Then each request that still
// runs is ended and answered, and gets lastWords to send its answer.
//
// It does not wait for a terminal session or a port bridge, whose
// connections are no longer requests of hs: the manager ends those first.
func (s *Server) Shutdown(ctx context.Context, hs *http.Server) error {
	err := hs.Shutdown(ctx)
	if err == nil {
		return nil
	}
	s.stopping()
	s.stop.end(errStopped)
	last, cancel := context.WithTimeout(context.Background(), lastWords)
	defer cancel()
	return hs.Shutdown(last)
}

// BaseContext is the context of the requests of the server that serves the
// API, as http.Server.BaseContext takes it: the stop ends it once its grace
// is over, and with it each request that still runs.
func (s *Server) BaseContext(net.Listener) context.Context { return s.stopping() }

// stoppedBy reports whether the stop of the daemon ended the request. Its
// client is then still there to read the answer.
func stoppedBy(r *http.Request) bool { return errors.Is(context.Cause(r.Context()), errStopped) }
