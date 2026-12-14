package client_test

import (
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"boxfork/internal/apitest"
	"boxfork/internal/client"
)

// restarting serves a test daemon at one address, and stops and starts it
// there again, as systemctl restart does: in between, the address refuses
// connections.
type restarting struct {
	t    *testing.T
	addr string
	h    http.Handler
	srv  *http.Server
}

func newRestarting(t *testing.T, h http.Handler) *restarting {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &restarting{t: t, addr: ln.Addr().String(), h: h}
	r.serve(ln)
	t.Cleanup(func() { r.srv.Close() })
	return r
}

func (r *restarting) serve(ln net.Listener) {
	srv := &http.Server{Handler: r.h}
	r.srv = srv
	go srv.Serve(ln)
}

func (r *restarting) stop() { r.srv.Close() }

// startAfter starts the daemon again at its address once d is over.
func (r *restarting) startAfter(d time.Duration) {
	time.Sleep(d)
	ln, err := net.Listen("tcp", r.addr)
	if err != nil {
		r.t.Errorf("the daemon could not listen at %s again: %v", r.addr, err)
		return
	}
	r.serve(ln)
}

func (r *restarting) url() string { return "http://" + r.addr }

// A client that the daemon answered before reads a refused connection as a
// restart, and sends a request that changes nothing again until the new
// daemon answers it. A request that changes something is not sent again:
// the client says at once that the daemon restarts, and that nothing of the
// request was done.
func TestAClientWaitsForARestartOfTheDaemonOnlyWithARequestThatChangesNothing(t *testing.T) {
	d, err := apitest.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	r := newRestarting(t, d.Server.Handler())
	c, err := client.New(r.url(), apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(ctx); err != nil {
		t.Fatal(err)
	}

	r.stop()
	// The stop closes the kept connection of the list above, and the
	// client finds that out on its own time: a create that takes that
	// connection first gets its end, not a refusal. This test is about a
	// new connection to a stopped daemon, so the client lets the old one
	// go now.
	c.HTTP.CloseIdleConnections()
	begin := time.Now()
	_, err = c.Create(ctx, client.CreateOptions{})
	if err == nil || !strings.Contains(err.Error(), "it restarts") || !strings.Contains(err.Error(), "nothing was done") || time.Since(begin) > time.Second {
		t.Fatalf("a create while the daemon restarts gave %v after %v, want at once an error that says that the daemon restarts and that nothing was done", err, time.Since(begin))
	}

	go r.startAfter(time.Second)
	begin = time.Now()
	list, err := c.List(ctx)
	if err != nil || time.Since(begin) < time.Second {
		t.Fatalf("a list while the daemon restarts gave %v after %v, want the list of the daemon that started after 1s", err, time.Since(begin))
	}
	if len(list) != 0 {
		t.Fatalf("the create that was refused left %d sandboxes", len(list))
	}
}

// A client that the daemon never answered does not wait: a daemon that was
// never started, or an address that is wrong, is not a restart.
func TestAClientThatTheDaemonNeverAnsweredDoesNotWait(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	c, err := client.New("http://"+addr, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	if _, err := c.List(ctx); err == nil || !strings.Contains(err.Error(), "could not be reached") || time.Since(begin) > time.Second {
		t.Fatalf("a list with no daemon gave %v after %v, want at once an error that says the daemon could not be reached", err, time.Since(begin))
	}
}

// A restart that takes longer than the client waits ends in an error that
// says how long the client tried.
func TestAClientWaitsForARestartForABoundedTime(t *testing.T) {
	defer client.SetRestartWait(500 * time.Millisecond)()
	d, err := apitest.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	r := newRestarting(t, d.Server.Handler())
	c, err := client.New(r.url(), apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(ctx); err != nil {
		t.Fatal(err)
	}
	r.stop()
	begin := time.Now()
	_, err = c.List(ctx)
	took := time.Since(begin)
	if err == nil || !strings.Contains(err.Error(), "also after") || took < 400*time.Millisecond || took > 5*time.Second {
		t.Fatalf("a list while no daemon came back gave %v after %v, want an error after some 500ms that says how long the client tried", err, took)
	}
}

// A request that the stop of the old daemon ended gets 503 daemon_stopping.
// A request that changes nothing then goes again; one that changes
// something gets the words of the daemon.
func TestAClientSendsARequestThatChangesNothingAgainAfterDaemonStopping(t *testing.T) {
	var stopping atomic.Int32
	stopping.Store(2)
	ts := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/info" && (r.Method != http.MethodGet || stopping.Add(-1) >= 0) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			w.Write([]byte(`{"error":{"code":"daemon_stopping","message":"the daemon stopped before the request ended"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/info" {
			w.Write([]byte(`{}`))
			return
		}
		w.Write([]byte(`{"sandboxes":[]}`))
	})
	r := newRestarting(t, ts)
	c, err := client.New(r.url(), apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Info(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(ctx); err != nil {
		t.Fatalf("a list that got daemon_stopping two times gave %v, want the list of the third answer", err)
	}
	var apiErr *client.Error
	if _, err := c.Create(ctx, client.CreateOptions{}); !errors.As(err, &apiErr) || apiErr.Code != "daemon_stopping" || !strings.Contains(apiErr.Message, "daemon stopped") {
		t.Fatalf("a create that got daemon_stopping gave %v, want the error of the daemon", err)
	}
}
