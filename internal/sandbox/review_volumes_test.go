package sandbox

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/engine/enginetest"
)

func sum(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

// The steps of the review: a state file put back from before a delete of a
// volume that the daemon took over, and a start with --volume of the name
// that a new volume has now. The start works, and the sandbox of the state
// file is there and runs: a start that failed after a write of the state
// file without its records made the next start remove the container.
func TestAStateFilePutBackLosesNoSandbox(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	earlierVolume(e.eng, "models")
	path := filepath.Join(t.TempDir(), "state.json")
	writeEarlier(t, path)
	m, _ := beside(t, e, func(c *Config) { c.StatePath = path })
	if got := names(volumes(t, m)); !slices.Contains(got, "models") {
		t.Fatalf("the upgrade did not take models: %v", got)
	}
	s := mustCreate(t, m, CreateRequest{Timeout: dur(time.Hour)})
	backup, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The volume goes by hand, so its claim stays, and a new one of the
	// name is made.
	e.eng.DropVolume("boxfork-vol-models")
	mustVolume(t, m, "models")
	if err := os.WriteFile(path, backup, 0o600); err != nil {
		t.Fatal(err)
	}
	m2, err := New(ctx, func() Config {
		c := e.cfg
		c.StatePath = path
		c.DefaultVolumes = []Mount{{Name: "models", Path: "/models"}}
		return c
	}())
	if err != nil {
		t.Fatalf("the start with the state file put back: %v", err)
	}
	if out := say(t, m2, s.ID, "echo here"); out != "here" {
		t.Fatalf("the sandbox of the state file said %q", out)
	}
	if got := mountsOf(t, e, mustCreate(t, m2, CreateRequest{}).ID); len(got) != 1 || got[0].Volume != onEngine(m2, "models") {
		t.Fatalf("a new sandbox mounts %+v", got)
	}
}

// A start that fails leaves the state file as it was, byte for byte, and
// its sandbox is there at the next start: nothing writes the state file
// before the records are loaded.
func TestAStartThatFailsLeavesTheStateFileAsItWas(t *testing.T) {
	for _, c := range []struct {
		what string
		set  func(e *env, cfg *Config)
	}{
		{"the engine cannot list the containers", func(e *env, cfg *Config) { e.eng.SetFail("List", errors.New("engine down")) }},
		{"the engine cannot list the volumes", func(e *env, cfg *Config) { e.eng.SetFail("Volumes", errors.New("engine down")) }},
		{"the engine cannot look up a volume", func(e *env, cfg *Config) {
			cfg.DefaultVolumes = []Mount{{Name: "cache", Path: "/cache"}}
			e.eng.SetFail("Volume", errors.New("engine down"))
		}},
		{"a default volume whose name the engine has for another volume", func(e *env, cfg *Config) {
			cfg.DefaultVolumes = []Mount{{Name: "taken", Path: "/t"}}
			e.eng.AddVolume(onEngine(e.m, "taken"), nil)
		}},
		{"a default volume at a path that is refused", func(e *env, cfg *Config) { cfg.DefaultVolumes = []Mount{{Name: "x", Path: "/proc"}} }},
		{"the engine cannot make a default volume", func(e *env, cfg *Config) {
			cfg.DefaultVolumes = []Mount{{Name: "new", Path: "/new"}}
			e.eng.SetFail("CreateVolume", errors.New("disk full"))
		}},
	} {
		t.Run(c.what, func(t *testing.T) {
			ctx := context.Background()
			e := setup(t, 0, nil)
			s := mustCreate(t, e.m, CreateRequest{Timeout: dur(time.Hour)})
			before := sum(t, e.cfg.StatePath)
			cfg := e.cfg
			c.set(e, &cfg)
			if _, err := New(ctx, cfg); err == nil {
				t.Fatal("the start did not fail")
			}
			if sum(t, e.cfg.StatePath) != before {
				t.Fatal("the start that failed changed the state file")
			}
			for _, op := range []string{"List", "Volumes", "Volume", "CreateVolume"} {
				e.eng.SetFail(op, nil)
			}
			m2, err := New(ctx, e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if out := say(t, m2, s.ID, "echo here"); out != "here" {
				t.Fatalf("the sandbox said %q after the start that failed", out)
			}
		})
	}
	// The rule itself: a save before the load is refused.
	path := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, path, `{"version":2,"sandboxes":[{"id":"sbx_x","container_id":"c"}]}`)
	before := sum(t, path)
	m := &Manager{cfg: Config{StatePath: path}, boxes: map[string]*record{}}
	if err := m.save(); !errors.Is(err, errSaveBeforeLoad) || sum(t, path) != before {
		t.Fatalf("a save before the load: %v", err)
	}
}

// A volume that the daemon took over and that is gone, with its claim left
// on the engine: the start does not fail for it, and a volume of the name
// that the daemon made is the one.
func TestATakenVolumeThatIsGoneDoesNotStopTheStart(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	earlierVolume(e.eng, "models")
	path := filepath.Join(t.TempDir(), "state.json")
	writeEarlier(t, path)
	m, _ := beside(t, e, func(c *Config) { c.StatePath = path })
	e.eng.DropVolume("boxfork-vol-models")
	mustVolume(t, m, "models")
	m2, err := New(ctx, func() Config {
		c := e.cfg
		c.StatePath = path
		c.DefaultVolumes = []Mount{{Name: "models", Path: "/models"}}
		return c
	}())
	if err != nil {
		t.Fatalf("the start: %v", err)
	}
	if got := names(volumes(t, m2)); !slices.Equal(got, []string{"models"}) {
		t.Fatalf("the daemon lists %v", got)
	}
	if slices.Contains(e.eng.VolumeNames(), claimName("boxfork-vol-models")) {
		t.Fatal("the claim of the volume that is gone stays")
	}
}

// Two daemons of an earlier build with no sandbox, which upgrade one after
// the other: the first takes over each old volume, with a claim on the
// engine, and the second sees the claims, takes none of them and offers no
// flag for them. With --release-volume the first gives two back, and the
// second takes them with --adopt-volume.
func TestTwoIdleDaemonsUpgradeOneAfterTheOther(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	for _, name := range []string{"a1", "a2", "b1", "b2"} {
		earlierVolume(e.eng, name)
	}
	pathA, pathB := filepath.Join(t.TempDir(), "state.json"), filepath.Join(t.TempDir(), "state.json")
	writeFile(t, pathA, `{"version":1,"sandboxes":[]}`)
	writeFile(t, pathB, `{"version":1,"sandboxes":[]}`)
	a, _ := beside(t, e, func(c *Config) { c.StatePath = pathA })
	b, logged := beside(t, e, func(c *Config) { c.StatePath = pathB })
	if got := names(volumes(t, a)); !slices.Equal(got, []string{"a1", "a2", "b1", "b2"}) {
		t.Fatalf("A lists %v", got)
	}
	if got := volumes(t, b); len(got) != 0 {
		t.Fatalf("B lists the volumes that A took: %+v", got)
	}
	if err := b.DeleteVolume(ctx, "a1"); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("B deletes a volume that A took: %v", err)
	}
	if _, err := b.Create(ctx, CreateRequest{Volumes: []Mount{{Name: "a1", Path: "/a"}}}); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("B mounts a volume that A took: %v", err)
	}
	// It offers no flag for a volume that A took: only the line for a mark
	// without a container says what to do if A is gone for good.
	if strings.Contains(logged.String(), "take_over=") || !strings.Contains(logged.String(), "the claim of the volume") {
		t.Fatalf("the log of B:\n%s", logged)
	}

	a, _ = beside(t, e, func(c *Config) { c.StatePath = pathA; c.ReleaseVolumes = []string{"b1", "b2"} })
	if got := names(volumes(t, a)); !slices.Equal(got, []string{"a1", "a2"}) {
		t.Fatalf("A lists %v after the release", got)
	}
	b, _ = beside(t, e, func(c *Config) { c.StatePath = pathB; c.AdoptVolumes = []string{"boxfork-vol-b1", "boxfork-vol-b2"} })
	if got := names(volumes(t, b)); !slices.Equal(got, []string{"b1", "b2"}) {
		t.Fatalf("B lists %v after its take-over", got)
	}
	// A start of A again keeps the release: the claims are B's now.
	a, _ = beside(t, e, func(c *Config) { c.StatePath = pathA })
	if got := names(volumes(t, a)); !slices.Equal(got, []string{"a1", "a2"}) {
		t.Fatalf("A lists %v at its next start", got)
	}
}

// With --adopt-volumes proven, the first start after an upgrade takes only
// what the state names, also where nothing shows a second daemon.
func TestAdoptVolumesProven(t *testing.T) {
	e := setup(t, 0, nil)
	for _, name := range []string{"used", "spare"} {
		earlierVolume(e.eng, name)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	writeEarlier(t, path)
	m, logged := beside(t, e, func(c *Config) { c.StatePath = path; c.AdoptAtUpgrade = AdoptProven })
	if got := names(volumes(t, m)); !slices.Equal(got, []string{"used"}) {
		t.Fatalf("the daemon lists %v", got)
	}
	if !strings.Contains(logged.String(), `take_over="--adopt-volume boxfork-vol-spare"`) {
		t.Fatalf("the log does not name the volume that it left:\n%s", logged)
	}
}

// Of daemons that claim one volume at the same moment, one gets it, and
// each one reads the same owner.
func TestOneDaemonWinsTheClaimOfAVolume(t *testing.T) {
	ctx := context.Background()
	eng := enginetest.New("ubuntu:24.04")
	eng.AddVolume("boxfork-vol-x", map[string]string{LabelManaged: "true", LabelVolume: "x"})
	const n = 16
	won := make([]bool, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := &Manager{cfg: Config{Engine: eng}, daemon: randID("")}
			<-start
			ok, err := m.claimVolume(ctx, "boxfork-vol-x")
			if err != nil {
				t.Error(err)
			}
			won[i] = ok
		}()
	}
	close(start)
	wg.Wait()
	if got := len(slices.DeleteFunc(slices.Clone(won), func(w bool) bool { return !w })); got != 1 {
		t.Fatalf("%d daemons won the claim, want 1", got)
	}
}

// Two daemons of an earlier build that start at the same moment: each old
// volume ends up with one of them, never with both.
func TestTwoDaemonsThatUpgradeAtOnceShareNoVolume(t *testing.T) {
	for range 10 {
		e := setup(t, 0, nil)
		for _, name := range []string{"v1", "v2", "v3", "v4", "v5"} {
			earlierVolume(e.eng, name)
		}
		paths := []string{filepath.Join(t.TempDir(), "state.json"), filepath.Join(t.TempDir(), "state.json")}
		ms := make([]*Manager, 2)
		var wg sync.WaitGroup
		for i, p := range paths {
			writeFile(t, p, `{"version":1,"sandboxes":[]}`)
			wg.Add(1)
			go func() {
				defer wg.Done()
				cfg := e.cfg
				cfg.StatePath = p
				m, err := New(context.Background(), cfg)
				if err != nil {
					t.Error(err)
					return
				}
				ms[i] = m
			}()
		}
		wg.Wait()
		if t.Failed() {
			return
		}
		a, b := names(volumes(t, ms[0])), names(volumes(t, ms[1]))
		for _, name := range a {
			if slices.Contains(b, name) {
				t.Fatalf("both daemons own %s: %v and %v", name, a, b)
			}
		}
		if len(a)+len(b) != 5 {
			t.Fatalf("the daemons own %v and %v, want each volume once", a, b)
		}
	}
}

// --adopt-volume takes no volume of a daemon that can still run: one with
// its mark or its claim needs ":gone", and one that a container of another
// daemon mounts is refused also with it. Each refusal says whose it is.
func TestAdoptVolumeRefusesAVolumeOfADaemonThatRuns(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	am := mustVolume(t, e.m, "am")
	free := mustVolume(t, e.m, "free")
	sb := mustCreate(t, e.m, CreateRequest{Volumes: []Mount{{Name: "am", Path: "/am"}}, Timeout: dur(time.Hour)})
	// A volume of an earlier build that a container of A mounts, and one
	// that A took over.
	earlierVolume(e.eng, "old")
	earlierVolume(e.eng, "taken")
	if ok, err := e.m.claimVolume(ctx, "boxfork-vol-taken"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	// A starts again, and reads its claim.
	a, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	start(t, e, engine.CreateSpec{Name: "boxfork-sbx_holder", Image: "ubuntu:24.04", Labels: map[string]string{LabelManaged: "true", LabelID: "sbx_holder", LabelDaemon: e.m.Mark()},
		Mounts: []engine.Mount{{Volume: "boxfork-vol-old", Path: "/old"}}})
	_ = am
	_ = free
	for _, c := range []struct {
		arg, says string
	}{
		{onEngine(e.m, "am"), "belongs to another daemon"},
		{onEngine(e.m, "am") + ":gone", "a container that this daemon did not make mounts the volume"},
		{onEngine(e.m, "free"), "belongs to another daemon"},
		{"boxfork-vol-taken", "belongs to another daemon"},
		{"boxfork-vol-old", "a container that this daemon did not make mounts the volume"},
		{"boxfork-vol-old:gone", "a container that this daemon did not make mounts the volume"},
	} {
		b, logged := beside(t, e, func(cfg *Config) { cfg.AdoptVolumes = []string{c.arg} })
		if got := volumes(t, b); len(got) != 0 {
			t.Fatalf("--adopt-volume %s took %+v", c.arg, got)
		}
		if !strings.Contains(logged.String(), c.says) || !strings.Contains(logged.String(), "its_mark="+e.m.Mark()) {
			t.Fatalf("--adopt-volume %s: the log does not say %q and whose:\n%s", c.arg, c.says, logged)
		}
	}
	if got := names(volumes(t, a)); !slices.Equal(got, []string{"am", "free", "taken"}) {
		t.Fatalf("A lists %v after the refusals", got)
	}
	if out := say(t, a, sb.ID, "echo still"); out != "still" {
		t.Fatalf("the sandbox of A said %q", out)
	}
	// With A gone for good, and no container on the volume, ":gone" takes
	// it, and A does not own it any more.
	b, _ := beside(t, e, func(cfg *Config) {
		cfg.AdoptVolumes = []string{onEngine(e.m, "free") + ":gone", "boxfork-vol-taken:gone"}
	})
	if got := names(volumes(t, b)); !slices.Equal(got, []string{"free", "taken"}) {
		t.Fatalf("B lists %v after :gone", got)
	}
	if got := names(volumes(t, a)); !slices.Equal(got, []string{"am"}) {
		t.Fatalf("A lists %v after B took two with :gone", got)
	}
}

// A lost state file, and a state file of before the upgrade that is put
// back, keep the mark in the file of the mark: the volumes that the daemon
// made and the ones that it claimed are its own again, and the start leaves
// a container of its mark that no record names. A mark that is on volumes
// and on no container gets one warning.
func TestALostStateFileKeepsTheMarkAndTheVolumes(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	earlierVolume(e.eng, "old")
	path := filepath.Join(t.TempDir(), "state.json")
	writeEarlier(t, path)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := beside(t, e, func(c *Config) { c.StatePath = path })
	mustVolume(t, m, "post")
	s := mustCreate(t, m, CreateRequest{Timeout: dur(time.Hour)})
	cid := containersOf(e, s.ID)[0].ID

	// The state file of before the upgrade, put back.
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	m2, logged := beside(t, e, func(c *Config) { c.StatePath = path })
	if m2.Mark() != m.Mark() || !slices.Equal(names(volumes(t, m2)), []string{"old", "post"}) {
		t.Fatalf("after the state file of before was put back: mark %s (was %s), volumes %v", m2.Mark(), m.Mark(), names(volumes(t, m2)))
	}
	if !slices.Contains(containerIDs(e), cid) || !strings.Contains(logged.String(), "state file has no record of") {
		t.Fatalf("the start removed the container of the sandbox, or said nothing of it:\n%s", logged)
	}

	// The state file lost.
	if err := os.Rename(path, path+".lost"); err != nil {
		t.Fatal(err)
	}
	m3, _ := beside(t, e, func(c *Config) { c.StatePath = path })
	if m3.Mark() != m.Mark() || !slices.Equal(names(volumes(t, m3)), []string{"old", "post"}) {
		t.Fatalf("after the state file was lost: mark %s (was %s), volumes %v", m3.Mark(), m.Mark(), names(volumes(t, m3)))
	}
	if !slices.Contains(containerIDs(e), cid) {
		t.Fatal("the start without a state file removed the container of the sandbox")
	}

	// Volumes of a mark that no container has: one warning for the mark.
	e.eng.AddVolume("boxfork-vol-gonemark-x", map[string]string{LabelManaged: "true", LabelVolume: "x", LabelDaemon: "gonemark"})
	e.eng.AddVolume("boxfork-vol-gonemark-y", map[string]string{LabelManaged: "true", LabelVolume: "y", LabelDaemon: "gonemark"})
	_, logged = beside(t, e, func(c *Config) { c.StatePath = path })
	if n := strings.Count(logged.String(), "its_mark=gonemark"); n != 1 || !strings.Contains(logged.String(), "boxfork-vol-gonemark-x,boxfork-vol-gonemark-y") {
		t.Fatalf("%d warnings for the mark without a container:\n%s", n, logged)
	}
	_ = ctx
}

// One daemon for one data folder: a second one on it does not start.
func TestASecondDaemonOnOneDataFolderDoesNotStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	first, err := LockFolder(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockFolder(path); !errors.Is(err, ErrLocked) || !strings.Contains(err.Error(), "--data-dir") {
		t.Fatalf("a second daemon on the data folder: %v", err)
	}
	first.Close()
	if again, err := LockFolder(path); err != nil {
		t.Fatalf("after the first daemon stopped: %v", err)
	} else {
		again.Close()
	}

}
