package mcp_test

import (
	"context"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"boxfork/internal/apitest"
	"boxfork/internal/client"
	"boxfork/internal/mcp"
	"boxfork/internal/tools"
)

// listWait is how long tools/list waits for the daemon, as the reference
// gives it; slack is room for a busy test machine on top.
const (
	listWait = 2 * time.Second
	slack    = time.Second
)

// silentDaemon is a client of an address that takes each connection and
// never answers on it.
func silentDaemon(t *testing.T) *client.Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range held {
			conn.Close()
		}
	})
	c, err := client.New("http://"+ln.Addr().String(), apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// offered gives, by tool, the sorted arguments that a reply to tools/list
// offers.
func offered(t *testing.T, reply obj) map[string][]string {
	t.Helper()
	res, _ := reply["result"].(obj)
	if res == nil {
		t.Fatalf("tools/list was answered with %v", reply)
	}
	out := map[string][]string{}
	for _, raw := range res["tools"].([]any) {
		def := raw.(obj)
		out[def["name"].(string)] = slices.Sorted(maps.Keys(def["inputSchema"].(obj)["properties"].(obj)))
	}
	return out
}

// isOwnList fails the test unless a reply to tools/list gives each tool of
// this build with all of its arguments.
func isOwnList(t *testing.T, reply obj) {
	t.Helper()
	got := offered(t, reply)
	if len(got) != len(tools.List()) {
		t.Fatalf("tools/list gave %d tools, want the %d of this build", len(got), len(tools.List()))
	}
	for _, tool := range tools.List() {
		if want := ownArguments(tool.Name); !slices.Equal(got[tool.Name], want) {
			t.Fatalf("%s offers %v, want the arguments of this build %v", tool.Name, got[tool.Name], want)
		}
	}
}

// A daemon that takes the connection and never answers holds up neither
// ping nor tools/list. ping is answered while tools/list still waits, and
// tools/list gives the list of this build once its wait is over.
func TestADaemonThatNeverAnswersHoldsUpNeitherPingNorTheList(t *testing.T) {
	c := silentDaemon(t)
	a := connect(t, func(s *mcp.Session) { s.Backend = c })
	begin := time.Now()
	a.write(obj{"jsonrpc": "2.0", "id": "list", "method": "tools/list"})
	a.write(obj{"jsonrpc": "2.0", "id": "ping", "method": "ping"})
	if a.wait("ping", 10*time.Second) == nil {
		t.Fatal("ping was not answered while tools/list waited for the daemon")
	}
	if a.wait("list", 0) != nil {
		t.Fatal("tools/list was answered before ping, so ping waited for it")
	}
	reply := a.wait("list", 10*time.Second)
	if reply == nil {
		t.Fatal("tools/list was not answered")
	}
	if took := time.Since(begin); took > listWait+slack {
		t.Fatalf("tools/list took %v, want at most %v", took, listWait)
	}
	isOwnList(t, reply)
}

// A daemon that answers after the wait of tools/list is not waited for:
// the agent gets the list of this build, isolation included, which the
// daemon of 0.4.1 would have taken out. The next tools/list asks again, and
// a daemon that answers in time gets its arguments offered.
func TestASlowDaemonIsNotWaitedForAndAskedAgain(t *testing.T) {
	dir := t.TempDir()
	d, err := apitest.New(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	old := apitest.Like041(d.Server.Handler())
	var slow atomic.Bool
	slow.Store(true)
	a := joinVia(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/tools" && slow.Load() {
			select {
			case <-time.After(2 * listWait):
			case <-r.Context().Done():
			}
		}
		old.ServeHTTP(w, r)
	}), d, dir, nil)

	begin := time.Now()
	reply := a.ask("tools/list", nil)
	if took := time.Since(begin); took > listWait+slack {
		t.Fatalf("tools/list took %v, want at most %v", took, listWait)
	}
	isOwnList(t, reply)

	slow.Store(false)
	if got := offered(t, a.ask("tools/list", nil))["sandbox_create"]; slices.Contains(got, "isolation") {
		t.Fatalf("once the daemon of 0.4.1 answers in time, sandbox_create offers %v", got)
	}
}

// In a restart of the daemon, which refuses the connection until the new
// daemon listens, tools/list does not wait for the new daemon. It gives the
// list of this build at once.
func TestARestartOfTheDaemonDoesNotHoldUpTheList(t *testing.T) {
	d, err := apitest.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	ts := httptest.NewServer(d.Server.Handler())
	c, err := client.New(ts.URL, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	// The daemon answered this client, which then reads a refused
	// connection as a restart.
	if _, err := c.Info(context.Background()); err != nil {
		t.Fatal(err)
	}
	ts.Close()

	a := connect(t, func(s *mcp.Session) { s.Backend = c })
	begin := time.Now()
	reply := a.ask("tools/list", nil)
	if took := time.Since(begin); took > listWait/2 {
		t.Fatalf("tools/list took %v in a restart of the daemon, want less than %v", took, listWait/2)
	}
	isOwnList(t, reply)
}

// The end of the input ends the server also while the daemon does not
// answer. The tools/list on its way is answered first, with the list of
// this build, because `echo request | boxfork mcp` reads that answer.
func TestTheEndOfTheInputEndsTheServerWhileTheDaemonDoesNotAnswer(t *testing.T) {
	c := silentDaemon(t)
	a := connect(t, func(s *mcp.Session) { s.Backend = c })
	begin := time.Now()
	a.write(obj{"jsonrpc": "2.0", "id": "last", "method": "tools/list"})
	a.in.Close()
	select {
	case err := <-a.done:
		if err != nil {
			t.Fatalf("Serve ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server did not end when its input closed while the daemon did not answer")
	}
	if took := time.Since(begin); took > listWait+slack {
		t.Fatalf("the server ended %v after its input closed, want at most %v", took, listWait)
	}
	reply := a.wait("last", time.Second)
	if reply == nil {
		t.Fatal("the tools/list on its way was not answered")
	}
	isOwnList(t, reply)
}
