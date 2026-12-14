package client_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"boxfork/internal/apitest"
	"boxfork/internal/client"
)

// A client of this build against a daemon of 0.4.1. A field or a tool
// argument that only a newer daemon has is refused with the version of the
// daemon. Only the refusal asks for the version: a call that works sends
// nothing more.
func TestARefusedFieldOfANewerReleaseNamesTheVersionOfTheDaemon(t *testing.T) {
	d, err := apitest.NewWith(t.TempDir(), apitest.Options{AllowTrusted: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	old := apitest.Like041(d.Server.Handler())
	var asked atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/info" {
			asked.Add(1)
		}
		old.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	c, err := client.New(ts.URL, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.Create(ctx, client.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if res, err := c.CallTool(ctx, "sandbox_create", nil); err != nil || res.IsError {
		t.Fatalf("a tool call: %+v %v", res, err)
	}
	if n := asked.Load(); n != 0 {
		t.Fatalf("the calls that worked asked for the version %d times", n)
	}

	_, err = c.Create(ctx, client.CreateOptions{Isolation: "trusted"})
	var e *client.Error
	if !errors.As(err, &e) || e.Status != 400 || e.Code != "invalid_request" ||
		e.Message != `invalid JSON body: unknown field "isolation". The boxfork daemon is version 0.4.1, which does not have "isolation". A newer daemon has it.` {
		t.Fatalf("a create with isolation: %#v", err)
	}
	res, err := c.CallTool(ctx, "sandbox_create", json.RawMessage(`{"isolation":"trusted"}`))
	if err != nil || !res.IsError || res.Code != "invalid_request" ||
		res.Text != `Invalid arguments: unknown field "isolation". The boxfork daemon is version 0.4.1, which does not have "isolation". A newer daemon has it.` {
		t.Fatalf("sandbox_create with isolation: %+v %v", res, err)
	}
	// An argument that no tool of this build has is a mistake of the model.
	res, err = c.CallTool(ctx, "sandbox_create", json.RawMessage(`{"isolaton":"trusted"}`))
	if err != nil || res.Text != `Invalid arguments: unknown field "isolaton"` {
		t.Fatalf("a misspelt argument: %+v %v", res, err)
	}
	if n := len(d.Manager.List()); n != 2 {
		t.Fatalf("%d sandboxes, want the 2 of the calls that worked", n)
	}
}

// A daemon whose info cannot be read: the refusal says the rest.
func TestARefusedFieldWithoutTheVersion(t *testing.T) {
	d, err := apitest.New(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	old := apitest.Like041(d.Server.Handler())
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/info" {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		old.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	c, err := client.New(ts.URL, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Create(ctx, client.CreateOptions{Isolation: "trusted"})
	if err == nil || err.Error() != `invalid JSON body: unknown field "isolation". The boxfork daemon does not have "isolation". A newer daemon has it.` {
		t.Fatalf("a create with isolation: %v", err)
	}
}
