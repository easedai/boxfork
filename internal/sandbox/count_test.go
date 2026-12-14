package sandbox

import (
	"context"
	"errors"
	"testing"
)

// A limit of the host that is 1 is said with the noun in the singular, as a
// person writes it: "at its limit of 1 sandbox", not "1 sandboxes".
func TestALimitOfOneIsSaidInTheSingular(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, func(c *Config) { c.MaxSandboxes, c.MaxSnapshots, c.MaxVolumes, c.MaxPooled = 1, 1, 1, 1 })
	sb := mustCreate(t, e.m, CreateRequest{})
	if _, err := e.m.Snapshot(ctx, sb.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.CreateVolume(ctx, "data"); err != nil {
		t.Fatal(err)
	}
	mustPool(t, e, PoolRequest{Size: 1})

	refused := func(what string, err error, want string) {
		t.Helper()
		var limit *LimitError
		if !errors.As(err, &limit) || limit.Msg != want {
			t.Errorf("%s: %v, want the limit %q", what, err, want)
		}
	}
	_, err := e.m.Create(ctx, CreateRequest{})
	refused("a second sandbox", err, "this host is at its limit of 1 sandbox")
	_, err = e.m.Snapshot(ctx, sb.ID, nil)
	refused("a second snapshot", err, "this host is at its limit of 1 snapshot; delete one first")
	_, err = e.m.CreateVolume(ctx, "more")
	refused("a second volume", err, "this host is at its limit of 1 volume")
	_, _, err = e.m.SetPool(ctx, PoolRequest{Size: 2})
	refused("a pool of two", err, "this host keeps at most 1 sandbox ready")
	_, _, err = e.m.SetPool(ctx, PoolRequest{Size: 1, Network: new(bool)})
	refused("a second pool", err, "this host keeps at most 1 sandbox ready in all its pools, and the other pools keep 1")
}
