package sandbox

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/engine/enginetest"
)

// beside starts a second daemon on the engine of e, with a data folder of
// its own, and its log at the level of warnings in logged.
func beside(t *testing.T, e *env, change func(*Config)) (*Manager, *bytes.Buffer) {
	t.Helper()
	cfg := e.cfg
	cfg.StatePath = filepath.Join(t.TempDir(), "state.json")
	logged := &bytes.Buffer{}
	cfg.Log = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if change != nil {
		change(&cfg)
	}
	m, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return m, logged
}

func names(list []Volume) []string {
	out := []string{}
	for _, v := range list {
		out = append(out, v.Name)
	}
	return out
}

// Two daemons on one engine, each with a data folder of its own: the
// steps of the tester. Daemon B does not list, mount or delete the volume
// of daemon A, and gets the answer for a volume that is not there. Each
// one has a volume of the same name, and the volume of each holds its own.
func TestADaemonKeepsToItsOwnVolumes(t *testing.T) {
	ctx := context.Background()
	a := setup(t, 0, nil)
	mustVolume(t, a.m, "models")
	b, _ := beside(t, a, nil)

	if got := volumes(t, b); len(got) != 0 {
		t.Fatalf("B lists the volumes of A: %+v", got)
	}
	errOf := func(name string) error { return b.DeleteVolume(ctx, name) }
	err := errOf("models")
	if !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("B deletes the volume of A: %v", err)
	}
	// The answer says nothing that a volume nobody has does not say too.
	if nobody := errOf("nosuch"); strings.ReplaceAll(nobody.Error(), "nosuch", "models") != err.Error() {
		t.Fatalf("B answers %q for the volume of A, and %q for one that nobody has", err, nobody)
	}
	if got := a.eng.VolumeNames(); !slices.Equal(got, []string{onEngine(a.m, "models")}) {
		t.Fatalf("the volumes of the engine after B's delete: %v", got)
	}
	_, err = b.Create(ctx, CreateRequest{Volumes: []Mount{{Name: "models", Path: "/models"}}})
	if !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("B mounts the volume of A: %v", err)
	}
	if n := len(a.eng.Containers()); n != 0 {
		t.Fatalf("containers after the refused mount: %d", n)
	}

	// The same name in both.
	mustVolume(t, b, "models")
	if got := a.eng.VolumeNames(); len(got) != 2 || got[0] == got[1] {
		t.Fatalf("the volumes of the engine: %v", got)
	}
	inA := mustCreate(t, a.m, CreateRequest{Volumes: []Mount{{Name: "models", Path: "/models"}}})
	inB := mustCreate(t, b, CreateRequest{Volumes: []Mount{{Name: "models", Path: "/models"}}})
	if got := mountsOf(t, a, inA.ID); len(got) != 1 || got[0].Volume != onEngine(a.m, "models") {
		t.Fatalf("the sandbox of A mounts %+v", got)
	}
	if got := mountsOf(t, a, inB.ID); len(got) != 1 || got[0].Volume != onEngine(b, "models") {
		t.Fatalf("the sandbox of B mounts %+v", got)
	}
	for _, m := range []*Manager{a.m, b} {
		if got := volumes(t, m); len(got) != 1 || got[0].Name != "models" || len(got[0].Sandboxes) != 1 {
			t.Fatalf("daemon %s lists %+v", m.Mark(), got)
		}
	}
	if err := b.Kill(ctx, inB.ID); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteVolume(ctx, "models"); err != nil {
		t.Fatal(err)
	}
	if got := a.eng.VolumeNames(); !slices.Equal(got, []string{onEngine(a.m, "models")}) {
		t.Fatalf("after B deleted its own volume: %v", got)
	}
}

// writeEarlier makes the state file of an earlier build at path: version 1,
// no mark, and a record that mounts the volume used. The container of the
// record is gone, so the start drops the record.
func writeEarlier(t *testing.T, path string) {
	t.Helper()
	writeFile(t, path, `{"version":1,"sandboxes":[{"id":"sbx_earlier","image":"ubuntu:24.04","state":"running","container_id":"gone","volumes":[{"name":"used","path":"/used"}]}]}`)
}

// earlierVolume puts a volume of an earlier build on the engine: the name
// boxfork-vol-<name>, and no mark.
func earlierVolume(eng *enginetest.Fake, name string) {
	eng.AddVolume("boxfork-vol-"+name, map[string]string{LabelManaged: "true", LabelVolume: name})
}

// An upgrade from a build that put no mark on a volume, on an engine with a
// second daemon. The daemon owns the volumes of that build that a record of
// its state file mounts and that --volume names. It leaves each other one,
// says so once in its log with the flag that takes the volume over, and the
// flag makes the volume its own from then on.
func TestAnUpgradeTakesOverTheVolumesThatItsStateNames(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	for _, name := range []string{"used", "models", "spare"} {
		earlierVolume(e.eng, name)
	}
	// The volume of a second daemon, with its mark: that daemon can own a
	// volume without a mark too.
	other := mustVolume(t, e.m, "theirs")
	path := filepath.Join(t.TempDir(), "state.json")
	writeEarlier(t, path)
	up := func(adopt ...string) (*Manager, *bytes.Buffer) {
		return beside(t, e, func(c *Config) {
			c.StatePath = path
			c.DefaultVolumes = []Mount{{Name: "models", Path: "/models"}}
			c.AdoptVolumes = adopt
		})
	}
	m, logged := up()
	if got := names(volumes(t, m)); !slices.Equal(got, []string{"models", "used"}) {
		t.Fatalf("after the upgrade the daemon lists %v", got)
	}
	sb := mustCreate(t, m, CreateRequest{Volumes: []Mount{{Name: "used", Path: "/used"}}})
	if got := mountsOf(t, e, sb.ID); len(got) != 2 || got[0].Volume != "boxfork-vol-models" || got[1].Volume != "boxfork-vol-used" {
		t.Fatalf("a new sandbox mounts %+v", got)
	}
	if err := m.DeleteVolume(ctx, "spare"); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("deleting the volume of an earlier build that nothing names: %v", err)
	}
	if !slices.Contains(e.eng.VolumeNames(), "boxfork-vol-spare") {
		t.Fatal("the volume that nothing names is gone")
	}
	log := logged.String()
	if !strings.Contains(log, "volume=boxfork-vol-spare") || !strings.Contains(log, `take_over="--adopt-volume boxfork-vol-spare"`) {
		t.Fatalf("the log does not say how to take over the volume that nothing names:\n%s", log)
	}
	for _, name := range []string{"boxfork-vol-used", "boxfork-vol-models", other.Name} {
		if strings.Contains(log, "volume="+name) {
			t.Fatalf("the log names %s:\n%s", name, log)
		}
	}
	// A start of the same build takes over nothing more, and keeps what it
	// took.
	if err := m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	m, _ = up()
	if got := names(volumes(t, m)); !slices.Equal(got, []string{"models", "used"}) {
		t.Fatalf("after a second start the daemon lists %v", got)
	}

	// The person takes the volume over.
	m, logged = up("boxfork-vol-spare")
	if got := names(volumes(t, m)); !slices.Equal(got, []string{"models", "spare", "used"}) {
		t.Fatalf("after --adopt-volume the daemon lists %v", got)
	}
	if strings.Contains(logged.String(), "boxfork-vol-spare") {
		t.Fatalf("the log still names the volume that the daemon took over:\n%s", logged)
	}
	m, _ = up()
	if err := m.DeleteVolume(ctx, "spare"); err != nil {
		t.Fatalf("deleting the volume that the daemon took over: %v", err)
	}
	if slices.Contains(e.eng.VolumeNames(), "boxfork-vol-spare") {
		t.Fatal("the volume that the daemon deleted is there")
	}
	// What it took over ends with the delete: a volume of an earlier build
	// that another daemon makes with that engine's name later is not its.
	earlierVolume(e.eng, "spare")
	m, _ = up()
	if got := names(volumes(t, m)); !slices.Equal(got, []string{"models", "used"}) {
		t.Fatalf("after a delete of the volume it took over, the daemon lists %v", got)
	}
	// The name is free again, for a volume of this daemon.
	mustVolume(t, m, "spare")
	if !slices.Contains(e.eng.VolumeNames(), onEngine(m, "spare")) {
		t.Fatalf("the new volume: %v", e.eng.VolumeNames())
	}

	// --adopt-volume does not give the daemon a second volume of a name it
	// has, nor a volume that is not one of boxfork's; the daemon starts.
	e.eng.AddVolume("boxfork-vol-plain", nil)
	m, logged = up("boxfork-vol-spare", "boxfork-vol-plain", "boxfork-vol-nosuch")
	if got := names(volumes(t, m)); !slices.Equal(got, []string{"models", "spare", "used"}) {
		t.Fatalf("after refused take-overs the daemon lists %v", got)
	}
	if v, err := m.engineVolume(ctx, "spare"); err != nil || v.Name != onEngine(m, "spare") {
		t.Fatalf("the volume spare of the daemon: %+v, %v", v, err)
	}
	for _, word := range []string{"has a volume of that name already", "no volume of boxfork of that name", "boxfork-vol-nosuch", "boxfork-vol-plain"} {
		if !strings.Contains(logged.String(), word) {
			t.Errorf("the log does not say %q:\n%s", word, logged)
		}
	}
}

// An upgrade on an engine where nothing shows a second daemon: every
// volume of the earlier build is the daemon's, also one that no sandbox
// mounts and --volume does not name, such as a model cache that a person
// uses now and then. It is in the list after the upgrade, with no flag, and
// the log says how many the daemon took and why.
func TestAnUpgradeOnAnEngineOfOneDaemonTakesOverEachVolume(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	for _, name := range []string{"used", "cache"} {
		earlierVolume(e.eng, name)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	writeEarlier(t, path)
	// A trial container of gVisor that this daemon left at its start: its
	// own mark, and no record. It shows no second daemon.
	mark, _ := mustMark(t, path)
	start(t, e, engine.CreateSpec{Name: "boxfork-probe-left", Image: "ubuntu:24.04", Labels: map[string]string{LabelManaged: "true", LabelID: "probe", LabelDaemon: mark}})
	m, _ := beside(t, e, func(c *Config) {
		c.StatePath = path
		c.Log = slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	})
	if got := names(volumes(t, m)); !slices.Equal(got, []string{"cache", "used"}) {
		t.Fatalf("after the upgrade the daemon lists %v", got)
	}
	sb := mustCreate(t, m, CreateRequest{Volumes: []Mount{{Name: "cache", Path: "/cache"}}})
	if got := mountsOf(t, e, sb.ID); len(got) != 1 || got[0].Volume != "boxfork-vol-cache" {
		t.Fatalf("a new sandbox mounts %+v", got)
	}
	if err := m.Kill(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	// It happens once: the state file has the version of this build now, so
	// a volume of an earlier build that turns up later is not taken.
	earlierVolume(e.eng, "later")
	m, logged := beside(t, e, func(c *Config) { c.StatePath = path })
	if got := names(volumes(t, m)); !slices.Equal(got, []string{"cache", "used"}) {
		t.Fatalf("after a second start the daemon lists %v", got)
	}
	if !strings.Contains(logged.String(), `take_over="--adopt-volume boxfork-vol-later"`) {
		t.Fatalf("the log does not name the later volume:\n%s", logged)
	}
	if err := m.DeleteVolume(ctx, "cache"); err != nil {
		t.Fatalf("deleting the volume it took over: %v", err)
	}

	// The log of the upgrade says how many it took, and why.
	e2 := setup(t, 0, nil)
	earlierVolume(e2.eng, "cache")
	path2 := filepath.Join(t.TempDir(), "state.json")
	writeEarlier(t, path2)
	var info bytes.Buffer
	beside(t, e2, func(c *Config) { c.StatePath = path2; c.Log = slog.New(slog.NewTextHandler(&info, nil)) })
	if !strings.Contains(info.String(), "nothing on the engine shows a second daemon") || !strings.Contains(info.String(), "count=1") {
		t.Fatalf("the log of the upgrade:\n%s", info.String())
	}
}

// Each thing on the engine that shows a second daemon keeps the take-over
// to the volumes that the state file names.
func TestWhatShowsASecondDaemonAtAnUpgrade(t *testing.T) {
	for _, c := range []struct {
		what string
		put  func(t *testing.T, e *env)
	}{
		{"a container with the mark of another daemon", func(t *testing.T, e *env) {
			start(t, e, engine.CreateSpec{Name: "boxfork-other", Image: "ubuntu:24.04", Labels: map[string]string{LabelManaged: "true", LabelID: "sbx_other", LabelDaemon: "another"}})
		}},
		{"a container of an earlier build that no record names", func(t *testing.T, e *env) {
			start(t, e, engine.CreateSpec{Name: "boxfork-sbx_other", Image: "ubuntu:24.04", Labels: map[string]string{LabelManaged: "true", LabelID: "sbx_other"}})
		}},
		{"the image of a snapshot that the state file does not name", func(t *testing.T, e *env) {
			e.eng.SetImage("boxfork-snapshot:otherdisk", engine.Image{Labels: map[string]string{LabelManaged: "true"}})
		}},
		{"a volume with the mark of another daemon", func(t *testing.T, e *env) {
			e.eng.AddVolume("boxfork-vol-another-x", map[string]string{LabelManaged: "true", LabelVolume: "x", LabelDaemon: "another"})
		}},
	} {
		t.Run(c.what, func(t *testing.T) {
			e := setup(t, 0, nil)
			for _, name := range []string{"used", "spare"} {
				earlierVolume(e.eng, name)
			}
			c.put(t, e)
			path := filepath.Join(t.TempDir(), "state.json")
			writeEarlier(t, path)
			m, logged := beside(t, e, func(c *Config) { c.StatePath = path })
			if got := names(volumes(t, m)); !slices.Equal(got, []string{"used"}) {
				t.Fatalf("the daemon lists %v", got)
			}
			if !strings.Contains(logged.String(), "the engine shows a second daemon") {
				t.Fatalf("the log does not say why:\n%s", logged)
			}
		})
	}
}

// Two daemons of an earlier build on one engine, each with a sandbox that
// mounts a volume of its own: that of B is suspended, so it has no container
// but the image of its files. Neither upgrade takes a volume that the
// records of the other mount, nor one that nothing names.
func TestTwoDaemonsOfAnEarlierBuildTakeNothingOfEachOther(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	for _, name := range []string{"of-a", "of-b", "spare"} {
		earlierVolume(e.eng, name)
	}
	ca := start(t, e, engine.CreateSpec{Name: "boxfork-sbx_a", Image: "ubuntu:24.04", Labels: map[string]string{LabelManaged: "true", LabelID: "sbx_a"},
		Mounts: []engine.Mount{{Volume: "boxfork-vol-of-a", Path: "/a"}}})
	e.eng.SetImage("boxfork-snapshot:bdisk", engine.Image{Labels: map[string]string{LabelManaged: "true", LabelID: "sbx_b"}})
	pathA := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, pathA, `{"version":1,"sandboxes":[{"id":"sbx_a","image":"ubuntu:24.04","state":"running","container_id":"`+ca+`","volumes":[{"name":"of-a","path":"/a"}]}]}`)
	pathB := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, pathB, `{"version":1,"sandboxes":[{"id":"sbx_b","image":"ubuntu:24.04","state":"suspended","container_id":"","disk":"snap_bdisk","volumes":[{"name":"of-b","path":"/b"}]}],`+
		`"snapshots":[{"id":"snap_bdisk","sandbox_id":"sbx_b","image":"ubuntu:24.04","created_at":"2026-12-01T00:00:00Z","temporary":true}]}`)

	a, _ := beside(t, e, func(c *Config) { c.StatePath = pathA })
	b, _ := beside(t, e, func(c *Config) { c.StatePath = pathB })
	if got := names(volumes(t, a)); !slices.Equal(got, []string{"of-a"}) {
		t.Fatalf("daemon A lists %v", got)
	}
	if got := names(volumes(t, b)); !slices.Equal(got, []string{"of-b"}) {
		t.Fatalf("daemon B lists %v", got)
	}
	if err := a.DeleteVolume(ctx, "of-b"); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("A deletes the volume of B: %v", err)
	}
	if err := b.DeleteVolume(ctx, "of-a"); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("B deletes the volume of A: %v", err)
	}
	if got := say(t, b, "sbx_b", "echo back"); got != "back" {
		t.Fatalf("the sandbox of B woke with %q", got)
	}
	if got := mountsOf(t, e, "sbx_b"); len(got) != 1 || got[0].Volume != "boxfork-vol-of-b" {
		t.Fatalf("the sandbox of B mounts %+v", got)
	}
}

// A copy of a data folder gets a mark of its own. It does not list, mount
// or delete the volumes of the original, also not those that the original
// took over from an earlier build, and its log says how to take over the
// volumes of the original if that daemon is gone for good.
func TestACopyOfADataFolderLeavesTheVolumesOfTheOriginal(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	earlierVolume(e.eng, "old")
	writeEarlier(t, e.cfg.StatePath)
	e.cfg.DefaultVolumes = []Mount{{Name: "old", Path: "/old"}}
	orig, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	mustVolume(t, orig, "data")
	if got := names(volumes(t, orig)); !slices.Equal(got, []string{"data", "old"}) {
		t.Fatalf("the original lists %v", got)
	}
	b, err := os.ReadFile(e.cfg.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	copyOf := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, copyOf, string(b))
	cp, logged := beside(t, e, func(c *Config) { c.StatePath = copyOf; c.DefaultVolumes = nil })
	if cp.Mark() == orig.Mark() {
		t.Fatal("the copy has the mark of the original")
	}
	if got := volumes(t, cp); len(got) != 0 {
		t.Fatalf("the copy lists %+v", got)
	}
	for _, name := range []string{"data", "old"} {
		if err := cp.DeleteVolume(ctx, name); !errors.Is(err, ErrVolumeNotFound) {
			t.Fatalf("the copy deletes %s of the original: %v", name, err)
		}
		if _, err := cp.Create(ctx, CreateRequest{Volumes: []Mount{{Name: name, Path: "/x"}}}); !errors.Is(err, ErrVolumeNotFound) {
			t.Fatalf("the copy mounts %s of the original: %v", name, err)
		}
	}
	if got := slices.DeleteFunc(e.eng.VolumeNames(), func(n string) bool { return strings.HasPrefix(n, claimPrefix) }); len(got) != 2 {
		t.Fatalf("volumes on the engine after the deletes of the copy: %v", e.eng.VolumeNames())
	}
	log := logged.String()
	data := onEngine(orig, "data")
	if !strings.Contains(log, "volume="+data) || !strings.Contains(log, "its_mark="+orig.Mark()) || !strings.Contains(log, `take_over="--adopt-volume `+data+`:gone"`) {
		t.Fatalf("the log of the copy does not say how to take over the volume of the original:\n%s", log)
	}
	// Without :gone the copy does not take a volume of a daemon that can
	// still run.
	cp, logged = beside(t, e, func(c *Config) { c.StatePath = copyOf; c.DefaultVolumes = nil; c.AdoptVolumes = []string{data} })
	if got := volumes(t, cp); len(got) != 0 || !strings.Contains(logged.String(), "belongs to another daemon") {
		t.Fatalf("the copy took the volume of the original without :gone: %+v\n%s", got, logged)
	}

	// A restore: the original is gone for good, and the copy takes over
	// its volume.
	cp, _ = beside(t, e, func(c *Config) {
		c.StatePath = copyOf
		c.DefaultVolumes = nil
		c.AdoptVolumes = []string{data + ":gone"}
	})
	sb := mustCreate(t, cp, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}})
	if got := mountsOf(t, e, sb.ID); len(got) != 1 || got[0].Volume != data {
		t.Fatalf("the copy mounts %+v", got)
	}
}

// A copy of a data folder of the first build with a mark, which wrote
// version 1 too, takes over no volume that the records of the original
// mount: those records prove nothing of the copy.
func TestACopyOfAnEarlierDataFolderTakesOverNothing(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	earlierVolume(e.eng, "used")
	path := filepath.Join(t.TempDir(), "state.json")
	writeFile(t, path, `{"version":1,"daemon":"markoftheoriginal","folder":"another-folder","sandboxes":[{"id":"sbx_earlier","image":"ubuntu:24.04","state":"running","container_id":"gone","volumes":[{"name":"used","path":"/used"}]}]}`)
	m, logged := beside(t, e, func(c *Config) { c.StatePath = path })
	if m.Mark() == "markoftheoriginal" {
		t.Fatal("the copy has the mark of the original")
	}
	if got := volumes(t, m); len(got) != 0 {
		t.Fatalf("the copy lists %+v", got)
	}
	if err := m.DeleteVolume(ctx, "used"); !errors.Is(err, ErrVolumeNotFound) {
		t.Fatalf("the copy deletes the volume of the original: %v", err)
	}
	if !strings.Contains(logged.String(), `take_over="--adopt-volume boxfork-vol-used"`) {
		t.Fatalf("the log of the copy does not name the volume:\n%s", logged)
	}
}

// private is an engine whose volumes no other daemon reaches, as the
// process engine and the engine of Kubernetes are.
type private struct{ *enginetest.Fake }

func (private) PrivateVolumes() {}

var _ engine.PrivateVolumes = private{}

// On an engine with private volumes the engine's name of a volume has no
// mark, as before, and a copy of the data folder keeps its volumes: they are
// the copy's own, in its own folder.
func TestTheVolumesOfAPrivateEngineStayWithTheirDataFolder(t *testing.T) {
	ctx := context.Background()
	e := setup(t, 0, nil)
	e.cfg.Engine = private{e.eng}
	m, err := New(ctx, e.cfg)
	if err != nil {
		t.Fatal(err)
	}
	mustVolume(t, m, "data")
	if got := e.eng.VolumeNames(); !slices.Equal(got, []string{"boxfork-vol-data"}) {
		t.Fatalf("the volumes of the engine: %v", got)
	}
	if v, _ := e.eng.Volume(ctx, "boxfork-vol-data"); v.Labels[LabelDaemon] != m.Mark() {
		t.Fatalf("the labels of the volume: %v", v.Labels)
	}
	b, err := os.ReadFile(e.cfg.StatePath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := e.cfg
	cfg.StatePath = filepath.Join(t.TempDir(), "state.json")
	writeFile(t, cfg.StatePath, string(b))
	cp, err := New(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cp.Mark() == m.Mark() {
		t.Fatal("the copy has the mark of the original")
	}
	if got := names(volumes(t, cp)); !slices.Equal(got, []string{"data"}) {
		t.Fatalf("the copy lists %v", got)
	}
	sb := mustCreate(t, cp, CreateRequest{Volumes: []Mount{{Name: "data", Path: "/data"}}, Timeout: dur(time.Hour)})
	if got := mountsOf(t, e, sb.ID); len(got) != 1 || got[0].Volume != "boxfork-vol-data" {
		t.Fatalf("the copy mounts %+v", got)
	}
}

func TestCheckAdoptVolume(t *testing.T) {
	for _, ok := range []string{"boxfork-vol-models", "boxfork-vol-abcdefghij234567-models"} {
		if err := CheckAdoptVolume(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"models", "boxfork-vol-", "boxfork-vol-../x", "pgdata", "boxfork-vol-Models"} {
		if err := CheckAdoptVolume(bad); err == nil {
			t.Errorf("%s is taken", bad)
		}
	}
}
