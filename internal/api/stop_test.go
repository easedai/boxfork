package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// served serves the daemon of c on a server of its own, whose stop the test
// does, and gives a client of it.
func served(c *client) (*client, *http.Server) {
	ts := httptest.NewUnstartedServer(c.srv.Handler())
	ts.Config.BaseContext = c.srv.BaseContext
	ts.Start()
	c.t.Cleanup(ts.Close)
	at := *c
	at.base = ts.URL
	return &at, ts.Config
}

// events reads the events of a streamed command to the end of the stream,
// and gives them.
func events(t *testing.T, body io.Reader) []event {
	t.Helper()
	var all []event
	sc := bufio.NewScanner(body)
	for sc.Scan() {
		var ev event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("an event that is not JSON: %q", sc.Bytes())
		}
		all = append(all, ev)
	}
	return all
}

// A request that still runs when the grace of a stop is over is ended and
// answered. A streamed command gets an error event of the code
// daemon_stopping, and a command whose answer has not started gets 503
// daemon_stopping. Before, the connections closed with no word, and a client
// could only say that the daemon was not reached, or that nobody knows if
// the command finished.
func TestARequestThatOutlastsTheStopIsToldThatTheDaemonStops(t *testing.T) {
	c, hs := served(newServer(t, nil))
	sb := c.create(nil)
	ep := "/v1/sandboxes/" + sb.ID + "/exec"

	streamed := c.stream(context.Background(), ep, map[string]any{"cmd": "echo ready; sleep 60", "stream": true})
	defer streamed.Body.Close()
	br := bufio.NewReader(streamed.Body)
	for want := range 2 { // started, then the output
		if _, err := br.ReadBytes('\n'); err != nil {
			t.Fatalf("event %d of the streamed command: %v", want+1, err)
		}
	}

	mark := filepath.Join(t.TempDir(), "started")
	type answer struct {
		status int
		body   []byte
		err    error
	}
	plain := make(chan answer, 1)
	go func() {
		raw, _ := json.Marshal(map[string]any{"cmd": "touch " + mark + "; sleep 60"})
		req, _ := http.NewRequest("POST", c.base+ep, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+c.key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			plain <- answer{err: err}
			return
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		plain <- answer{res.StatusCode, body, err}
	}()
	for deadline := time.Now().Add(frameWait); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the plain command did not start")
		}
	}

	grace, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	c.srv.Shutdown(grace, hs)

	all := events(t, br)
	if len(all) != 1 || all[0].Type != "error" || all[0].Code != "daemon_stopping" || !strings.Contains(all[0].Message, "the sandbox keeps running") {
		t.Fatalf("the streamed command ended with the events %+v, want one error event of the code daemon_stopping that says that the sandbox keeps running", all)
	}
	got := <-plain
	if got.err != nil || got.status != http.StatusServiceUnavailable || errCode(t, got.body) != "daemon_stopping" || !strings.Contains(string(got.body), "daemon stopped") {
		t.Fatalf("the plain command got status %d with %s (%v), want 503 daemon_stopping that says that the daemon stopped", got.status, got.body, got.err)
	}
}

// A tool call that still runs when the grace of a stop is over gets a
// result that says that the daemon stopped, as each failed call is a result
// for a model to read. The MCP server of any build, and the tool kit of an
// SDK, give that text to the model.
func TestAToolCallThatOutlastsTheStopSaysThatTheDaemonStopped(t *testing.T) {
	c, hs := served(newServer(t, nil))
	sb := c.create(nil)
	mark := filepath.Join(t.TempDir(), "started")
	type answer struct {
		status int
		body   []byte
		err    error
	}
	got := make(chan answer, 1)
	go func() {
		raw, _ := json.Marshal(map[string]any{"sandbox_id": sb.ID, "command": "touch " + mark + "; sleep 60"})
		req, _ := http.NewRequest("POST", c.base+"/v1/tools/sandbox_exec", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+c.key)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- answer{err: err}
			return
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		got <- answer{res.StatusCode, body, err}
	}()
	for deadline := time.Now().Add(frameWait); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command of the tool did not start")
		}
	}
	grace, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	c.srv.Shutdown(grace, hs)

	a := <-got
	var res struct {
		Text    string `json:"text"`
		IsError bool   `json:"is_error"`
		Code    string `json:"code"`
	}
	if a.err != nil || a.status != http.StatusOK || json.Unmarshal(a.body, &res) != nil || !res.IsError || res.Code != "daemon_stopping" || !strings.Contains(res.Text, "sandboxes keep running") {
		t.Fatalf("the tool call got status %d with %s (%v), want a result of the code daemon_stopping that says that the sandboxes keep running", a.status, a.body, a.err)
	}
}

// The stop waits for a request for its grace: a command that ends in it
// gets its exit event, and not the error of a stop.
func TestTheStopWaitsForACommandThatEndsInItsGrace(t *testing.T) {
	c, hs := served(newServer(t, nil))
	sb := c.create(nil)
	streamed := c.stream(context.Background(), "/v1/sandboxes/"+sb.ID+"/exec", map[string]any{"cmd": "echo ready; sleep 0.3; echo done", "stream": true})
	defer streamed.Body.Close()
	br := bufio.NewReader(streamed.Body)
	if _, err := br.ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	grace, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.srv.Shutdown(grace, hs); err != nil {
		t.Fatalf("the stop: %v", err)
	}
	all := events(t, br)
	if last := all[len(all)-1]; last.Type != "exit" || last.ExitCode == nil || *last.ExitCode != 0 {
		t.Fatalf("the command that ended in the grace of the stop ended with the events %+v, want an exit event of code 0", all)
	}
}
