package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"boxfork/internal/apitest"
	"boxfork/internal/mcp"
	"boxfork/internal/tools"
)

// lockedBuffer is a log that a server goroutine writes and a test reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The daemon of release 0.4.1 refuses the metadata in which a session puts
// its name. A session of this build still works there: it keeps to its own
// sandboxes and to its limit of GPUs from what it remembers. It says one
// time that a later session cannot find its sandboxes, and so it does not
// leave them behind for one.
func TestASessionOnADaemonOf041(t *testing.T) {
	dir := t.TempDir()
	d, err := apitest.New(dir, 2)
	if err != nil {
		t.Fatal(err)
	}
	old := apitest.Like041(d.Server.Handler())
	var log lockedBuffer
	a := joinVia(t, old, d, dir, func(s *mcp.Session) {
		s.Name, s.MaxGPUs = "agent-1", 1
		s.Log = slog.New(slog.NewTextHandler(&log, nil))
	})
	b := joinVia(t, old, d, dir, nil)

	a.ok("sandbox_exec", obj{"command": "true"})
	theirs := made(t, a.ok("sandbox_create", obj{"gpu": 1}))
	snap := made(t, a.ok("sandbox_snapshot", obj{"sandbox_id": theirs}))
	a.ok("sandbox_fork", obj{"sandbox_id": theirs, "gpu": 0})
	a.ok("sandbox_create", obj{"snapshot": snap})
	if text, isErr := a.tool("sandbox_create", obj{"gpu": 1}); !isErr || !strings.Contains(text, "at most 1 GPU at once") {
		t.Fatalf("a second GPU on a daemon of 0.4.1: (%v) %q", isErr, text)
	}
	if list := a.ok("sandbox_list", obj{}); strings.Count(list, "\n")+1 != 4 || !strings.Contains(list, theirs) {
		t.Fatalf("a lists:\n%s", list)
	}
	for _, sb := range d.Manager.List() {
		if len(sb.Metadata) != 0 {
			t.Fatalf("a sandbox has metadata on a daemon that takes none: %v", sb.Metadata)
		}
	}

	// A second session sees and uses none of it.
	if text := b.ok("sandbox_list", obj{}); text != "This session has no sandboxes." {
		t.Fatalf("b lists %q", text)
	}
	if text, isErr := b.tool("sandbox_kill", obj{"sandbox_id": theirs}); !isErr || !strings.Contains(text, "No sandbox has that id") {
		t.Fatalf("b's kill: (%v) %q", isErr, text)
	}
	if text, isErr := b.tool("sandbox_create", obj{"snapshot": snap}); !isErr || !strings.Contains(text, "No snapshot has that id") {
		t.Fatalf("b's create from a's snapshot: (%v) %q", isErr, text)
	}
	a.ok("sandbox_kill", obj{"sandbox_id": theirs})
	a.ok("sandbox_create", obj{"gpu": 1})

	logged := log.String()
	if n := strings.Count(logged, "level=WARN"); n != 1 || !strings.Contains(logged, "0.5.0 or later") || !strings.Contains(logged, "agent-1") {
		t.Fatalf("%d warnings:\n%s", n, logged)
	}
	// Nobody can take the sandboxes back later, so they go with the session.
	a.in.Close()
	<-a.done
	if errs := a.sess.Close(context.Background()); len(errs) != 0 {
		t.Fatal(errs)
	}
	if n := len(d.Manager.List()); n != 0 {
		t.Fatalf("%d sandboxes left after a session with a name ended on a daemon of 0.4.1", n)
	}
}

// arguments lists the arguments that tools/list offers for a tool, sorted.
func arguments(a *agent, tool string) []string {
	a.t.Helper()
	for _, raw := range a.ask("tools/list", nil)["result"].(obj)["tools"].([]any) {
		if def := raw.(obj); def["name"] == tool {
			return slices.Sorted(maps.Keys(def["inputSchema"].(obj)["properties"].(obj)))
		}
	}
	a.t.Fatalf("tools/list has no %s", tool)
	return nil
}

// ownArguments lists the arguments of a tool of this build, sorted.
func ownArguments(tool string) []string {
	t, _ := tools.Find(tool)
	return slices.Sorted(maps.Keys(t.InputSchema["properties"].(map[string]any)))
}

// The agent is offered the arguments that the daemon takes: on a daemon of
// 0.4.1, sandbox_create without isolation, and each other tool as this
// build has it. On a daemon of this build, everything.
func TestAnAgentIsOfferedWhatTheDaemonTakes(t *testing.T) {
	dir := t.TempDir()
	d, err := apitest.New(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	old := joinVia(t, apitest.Like041(d.Server.Handler()), d, dir, nil)
	now := join(t, d, dir, nil)
	for _, tool := range tools.List() {
		want := ownArguments(tool.Name)
		if got := arguments(now, tool.Name); !slices.Equal(got, want) {
			t.Errorf("%s on a daemon of this build offers %v, want %v", tool.Name, got, want)
		}
		if tool.Name == "sandbox_create" {
			want = slices.DeleteFunc(want, func(arg string) bool { return arg == "isolation" })
		}
		if got := arguments(old, tool.Name); !slices.Equal(got, want) {
			t.Errorf("%s on a daemon of 0.4.1 offers %v, want %v", tool.Name, got, want)
		}
	}
	// One session does not change what another one offers.
	if got := arguments(now, "sandbox_create"); !slices.Contains(got, "isolation") {
		t.Fatalf("after a session of a daemon of 0.4.1, sandbox_create offers %v", got)
	}
	// What is offered works.
	made(t, old.ok("sandbox_create", obj{"image": "ubuntu:24.04", "timeout_seconds": 60}))
}

// noSchemas answers as h does, but its list of tools gives no input schema:
// a list that cannot say which arguments the daemon takes.
func noSchemas(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/tools" {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var list struct {
			Tools []map[string]any `json:"tools"`
		}
		json.Unmarshal(rec.Body.Bytes(), &list)
		for _, def := range list.Tools {
			delete(def, "input_schema")
		}
		json.NewEncoder(w).Encode(list)
	})
}

// Where the list of the daemon cannot say what a tool takes, the agent is
// offered the tool of this build. An argument that the daemon then refuses
// is named with the version of the daemon, and a misspelt one is not.
func TestWhereTheListCannotSayTheRefusalNamesTheVersion(t *testing.T) {
	dir := t.TempDir()
	d, err := apitest.NewWith(dir, apitest.Options{AllowTrusted: true})
	if err != nil {
		t.Fatal(err)
	}
	a := joinVia(t, noSchemas(apitest.Like041(d.Server.Handler())), d, dir, nil)
	if got, want := arguments(a, "sandbox_create"), ownArguments("sandbox_create"); !slices.Equal(got, want) {
		t.Fatalf("sandbox_create offers %v, want %v", got, want)
	}
	text, isErr := a.tool("sandbox_create", obj{"isolation": "trusted"})
	if !isErr || text != `Invalid arguments: unknown field "isolation". The boxfork daemon is version 0.4.1, which does not have "isolation". A newer daemon has it.` {
		t.Fatalf("isolation: (%v) %q", isErr, text)
	}
	if text, isErr := a.tool("sandbox_create", obj{"isolaton": "trusted"}); !isErr || text != `Invalid arguments: unknown field "isolaton"` {
		t.Fatalf("a misspelt argument: (%v) %q", isErr, text)
	}
	if n := len(d.Manager.List()); n != 0 {
		t.Fatalf("%d sandboxes after the refusals", n)
	}
}

// Against a daemon of this build the session marks what it makes, says
// nothing, and a session with a name leaves its sandboxes at its end.
func TestADaemonOfThisBuildGetsTheMark(t *testing.T) {
	dir := t.TempDir()
	d, err := apitest.New(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	var log lockedBuffer
	a := join(t, d, dir, func(s *mcp.Session) {
		s.Name = "agent-1"
		s.Log = slog.New(slog.NewTextHandler(&log, nil))
	})
	a.ok("sandbox_exec", obj{"command": "true"})
	own := a.sess.Sandboxes()[0]
	made(t, a.ok("sandbox_create", obj{}))
	if sb, _ := d.Manager.Get(own); sb.Metadata[mcp.MarkKey] != "agent-1" || sb.Metadata[mcp.OwnKey] != "true" {
		t.Fatalf("the session's own sandbox has %v", sb.Metadata)
	}
	for _, sb := range d.Manager.List() {
		if sb.Metadata[mcp.MarkKey] != "agent-1" {
			t.Fatalf("sandbox %s has %v", sb.ID, sb.Metadata)
		}
	}
	if logged := log.String(); logged != "" {
		t.Fatalf("the session logged:\n%s", logged)
	}
	a.in.Close()
	<-a.done
	a.sess.Close(context.Background())
	if n := len(d.Manager.List()); n != 2 {
		t.Fatalf("%d sandboxes after a session with a name ended", n)
	}
}
