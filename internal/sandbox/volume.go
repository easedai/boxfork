package sandbox

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// A volume is storage that outlives sandboxes: a sandbox mounts it at a
// path, and what is written there is still there for the next sandbox that
// mounts it. The engine keeps the volumes, each with the mark of the daemon
// that made it (LabelDaemon), so a lost state file loses no volume. The
// state file keeps only the engine's names of the volumes without that mark
// that the daemon owns: those of an earlier build, and those a person gave
// it with --adopt-volume (Config.AdoptVolumes).
//
// One engine can serve more daemons than one, each with a data folder of
// its own. A daemon lists, mounts and deletes only its own volumes, and a
// request for a volume of another daemon gets the answer for a volume that
// is not there. An engine that keeps its volumes to one daemon
// (engine.PrivateVolumes) has no volume of another daemon to keep out.

// LabelVolume marks an engine volume as an boxfork volume and carries the
// name it goes by.
const LabelVolume = "boxfork.volume"

// volumePrefix starts the engine's name of each volume of boxfork, which
// keeps boxfork's volumes apart from any others on the machine. The engine's
// name of a volume that a daemon of this build makes is the prefix, the mark
// of the daemon, "-" and the name of the volume, so that two daemons of one
// engine can each have a volume of the same name. An earlier build, and an
// engine with private volumes, give the prefix and the name only.
const volumePrefix = "boxfork-vol-"

// MaxMounts is the most volumes one sandbox can mount.
const MaxMounts = 16

var volumeName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

// engineVolumeName is the form of the engine's name of a volume of boxfork.
var engineVolumeName = regexp.MustCompile(`^boxfork-vol-[a-z0-9][a-z0-9_.-]{0,99}$`)

// CheckAdoptVolume checks a value of --adopt-volume: the engine's name of a
// volume of boxfork, as docker volume ls shows it.
func CheckAdoptVolume(en string) error {
	if !engineVolumeName.MatchString(en) {
		return fmt.Errorf("%q is not the engine's name of a volume of boxfork: give the name that docker volume ls shows, which starts with %s", en, volumePrefix)
	}
	return nil
}

// ErrVolumeNotFound reports a volume that does not exist.
var ErrVolumeNotFound = errors.New("volume not found")

// ExistsError reports a name that is taken.
type ExistsError struct{ Msg string }

func (e *ExistsError) Error() string { return e.Msg }

// Mount is a volume at a path in a sandbox.
type Mount struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Volume is a volume as callers see it.
type Volume struct {
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	// Sandboxes are the sandboxes that have it mounted.
	Sandboxes []string `json:"sandboxes"`
	// DefaultPath is where every new sandbox gets it mounted, when the
	// daemon was started with it as a default; empty otherwise.
	DefaultPath string `json:"default_path,omitempty"`
}

// noMountUnder are places a volume cannot go: the sandbox's own helper, and
// what the kernel puts there.
var noMountUnder = []string{path.Dir(guest.Path), "/proc", "/sys", "/dev"}

// checkMounts validates the mounts of one sandbox and returns them ordered
// by path, so that a mount inside another comes after it.
func checkMounts(mounts []Mount) ([]Mount, error) {
	if len(mounts) > MaxMounts {
		return nil, invalid("a sandbox mounts at most %d volumes", MaxMounts)
	}
	out := slices.Clone(mounts)
	seen := map[string]bool{}
	for _, mt := range out {
		if !volumeName.MatchString(mt.Name) {
			return nil, invalid("%q is not a volume name: use lower-case letters, digits, '.', '_' and '-', starting with a letter or digit, at most 63 characters", mt.Name)
		}
		p := mt.Path
		if !strings.HasPrefix(p, "/") || path.Clean(p) != p || strings.ContainsAny(p, ":,\x00\n") {
			return nil, invalid("volume %q: %q is not a path to mount at; give an absolute path without \"..\", a trailing slash, ':' or ','", mt.Name, p)
		}
		if p == "/" {
			return nil, invalid("volume %q: a volume cannot be mounted over the whole sandbox", mt.Name)
		}
		for _, no := range noMountUnder {
			if p == no || strings.HasPrefix(p, no+"/") {
				return nil, invalid("volume %q: a volume cannot be mounted at or under %s", mt.Name, no)
			}
		}
		if seen[p] {
			return nil, invalid("two volumes are mounted at %s", p)
		}
		seen[p] = true
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// withDefaults adds the host's default mounts to a sandbox's own. A sandbox
// that mounts something at a default's path gets its own there.
func (m *Manager) withDefaults(mounts []Mount) []Mount {
	out := slices.Clone(mounts)
	for _, d := range m.cfg.DefaultVolumes {
		if !slices.ContainsFunc(mounts, func(mt Mount) bool { return mt.Path == d.Path }) {
			out = append(out, d)
		}
	}
	return out
}

// privateVolumes reports whether no other daemon reaches the volumes of
// this daemon's engine.
func (m *Manager) privateVolumes() bool {
	_, ok := m.cfg.Engine.(engine.PrivateVolumes)
	return ok
}

// newEngineName is the engine's name of a volume that this daemon makes.
func (m *Manager) newEngineName(name string) string {
	if m.privateVolumes() {
		return volumePrefix + name
	}
	return volumePrefix + m.daemon + "-" + name
}

// engineName is the engine's name of this daemon's volume of that name:
// the one it took over, if it took over one, or else the one it makes.
// The caller does not hold m.mu.
func (m *Manager) engineName(name string) (string, bool) {
	m.mu.Lock()
	adopted, ok := m.adopted[name]
	m.mu.Unlock()
	if ok {
		return adopted, true
	}
	return m.newEngineName(name), false
}

// mine reports whether v is this daemon's volume of that name, where en is
// the engine's name that the daemon gives that volume and adopted says if
// the daemon took the volume over. A volume that it made has its mark; one
// of another daemon has another mark, and one of an earlier build none.
func (m *Manager) mine(v engine.Volume, name, en string, adopted bool) bool {
	if v.Name != en || v.Labels[LabelManaged] != "true" || v.Labels[LabelVolume] != name {
		return false
	}
	return adopted || m.privateVolumes() || v.Labels[LabelDaemon] == m.daemon
}

// engineVolume returns the engine's volume of that name if it is this
// daemon's, and ErrVolumeNotFound otherwise: a volume of another daemon, and
// one somebody else made on this machine, is not one a sandbox can reach.
// The answer is the same as for a name that no volume has.
func (m *Manager) engineVolume(ctx context.Context, name string) (engine.Volume, error) {
	en, adopted := m.engineName(name)
	v, err := m.cfg.Engine.Volume(ctx, en)
	if errors.Is(err, engine.ErrNotFound) || (err == nil && !m.mine(v, name, en, adopted)) {
		return engine.Volume{}, fmt.Errorf("%w: %s", ErrVolumeNotFound, name)
	}
	if err != nil {
		return engine.Volume{}, fmt.Errorf("looking up volume %s: %w", name, err)
	}
	return v, nil
}

// boxforkVolumes returns the engine's volumes of boxfork, of every daemon,
// each with the name that it goes by. The engine's own filtering is not
// relied on.
func (m *Manager) boxforkVolumes(ctx context.Context) ([]engine.Volume, error) {
	all, err := m.cfg.Engine.Volumes(ctx, LabelManaged+"=true")
	if err != nil {
		return nil, err
	}
	out := all[:0:0]
	for _, v := range all {
		if v.Labels[LabelManaged] == "true" && volumeName.MatchString(v.Labels[LabelVolume]) {
			out = append(out, v)
		}
	}
	return out, nil
}

// ownVolumes returns this daemon's volumes on the engine, by the same test
// engineVolume applies.
func (m *Manager) ownVolumes(ctx context.Context) ([]engine.Volume, error) {
	all, err := m.boxforkVolumes(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	adopted := maps.Clone(m.adopted)
	m.mu.Unlock()
	out := all[:0:0]
	for _, v := range all {
		name := v.Labels[LabelVolume]
		en, ok := adopted[name]
		if !ok {
			en = m.newEngineName(name)
		}
		if m.mine(v, name, en, ok) {
			out = append(out, v)
		}
	}
	return out, nil
}

// holdVolumes counts a sandbox being made as a user of its volumes, so that
// none is deleted from under it, and refuses one that is being deleted.
// Callers hold m.mu.
func (m *Manager) holdVolumes(mounts []Mount) error {
	for _, mt := range mounts {
		if m.volDeleting[mt.Name] {
			return fmt.Errorf("%w: %s is being deleted", ErrVolumeNotFound, mt.Name)
		}
	}
	for _, mt := range mounts {
		m.volPending[mt.Name]++
	}
	return nil
}

// releaseVolumes undoes holdVolumes. Callers hold m.mu.
func (m *Manager) releaseVolumes(mounts []Mount) {
	for _, mt := range mounts {
		if m.volPending[mt.Name]--; m.volPending[mt.Name] <= 0 {
			delete(m.volPending, mt.Name)
		}
	}
}

// volumeUsers returns the sandboxes that mount each volume. Callers hold m.mu.
func (m *Manager) volumeUsers() map[string][]string {
	users := map[string][]string{}
	for id, rec := range m.boxes {
		for _, mt := range rec.Volumes {
			if !slices.Contains(users[mt.Name], id) {
				users[mt.Name] = append(users[mt.Name], id)
			}
		}
	}
	for _, ids := range users {
		sort.Strings(ids)
	}
	return users
}

func (m *Manager) defaultPath(name string) string {
	for _, d := range m.cfg.DefaultVolumes {
		if d.Name == name {
			return d.Path
		}
	}
	return ""
}

// CreateVolume makes an empty volume.
func (m *Manager) CreateVolume(ctx context.Context, name string) (Volume, error) {
	if !volumeName.MatchString(name) {
		return Volume{}, invalid("%q is not a volume name: use lower-case letters, digits, '.', '_' and '-', starting with a letter or digit, at most 63 characters", name)
	}
	// One at a time: the engine answers a second create of a name with the
	// first one's volume, and the limit is counted on the engine.
	m.volMu.Lock()
	defer m.volMu.Unlock()
	return m.createVolume(ctx, name)
}

// createVolume is CreateVolume for callers that hold m.volMu.
func (m *Manager) createVolume(ctx context.Context, name string) (Volume, error) {
	eng := m.cfg.Engine
	// The engine's name of a new volume is not the one of a volume that the
	// daemon took over, so the engine cannot say that the name is taken.
	if _, err := m.engineVolume(ctx, name); err == nil {
		return Volume{}, &ExistsError{fmt.Sprintf("a volume named %s already exists", name)}
	} else if !errors.Is(err, ErrVolumeNotFound) {
		return Volume{}, err
	}
	// A volume that the daemon took over and that is gone, such as one a
	// person removed with docker, leaves its name free.
	if err := m.forgetAdopted(name); err != nil {
		return Volume{}, err
	}
	if max := m.cfg.MaxVolumes; max > 0 {
		have, err := m.ownVolumes(ctx)
		if err != nil {
			return Volume{}, fmt.Errorf("counting the volumes: %w", err)
		}
		if len(have) >= max {
			return Volume{}, &LimitError{Msg: fmt.Sprintf("this host is at its limit of %d volumes", max)}
		}
	}
	en := m.newEngineName(name)
	v, err := eng.CreateVolume(ctx, en, map[string]string{LabelManaged: "true", LabelVolume: name, LabelDaemon: m.daemon})
	if errors.Is(err, engine.ErrExists) {
		if _, mine := m.engineVolume(ctx, name); mine != nil {
			// The engine's name is taken by a volume that is not this
			// daemon's.
			return Volume{}, &ExistsError{fmt.Sprintf("the container engine already has a volume named %s that this daemon did not make; choose another name", en)}
		}
		return Volume{}, &ExistsError{fmt.Sprintf("a volume named %s already exists", name)}
	}
	if err != nil {
		return Volume{}, fmt.Errorf("creating volume %s: %w", name, err)
	}
	m.cfg.Log.Info("volume created", "name", name)
	return Volume{Name: name, CreatedAt: v.CreatedAt.UTC(), Sandboxes: []string{}, DefaultPath: m.defaultPath(name)}, nil
}

// ListVolumes returns the volumes, by name.
func (m *Manager) ListVolumes(ctx context.Context) ([]Volume, error) {
	have, err := m.ownVolumes(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing the volumes: %w", err)
	}
	m.mu.Lock()
	users := m.volumeUsers()
	hidden := map[string]bool{}
	for id, rec := range m.boxes {
		hidden[id] = rec.hidden()
	}
	m.mu.Unlock()
	out := make([]Volume, 0, len(have))
	for _, v := range have {
		name := v.Labels[LabelVolume]
		ids := []string{}
		for _, id := range users[name] {
			// A sandbox nobody can see yet, or any more, is not named.
			if !hidden[id] {
				ids = append(ids, id)
			}
		}
		out = append(out, Volume{Name: name, CreatedAt: v.CreatedAt.UTC(), Sandboxes: ids, DefaultPath: m.defaultPath(name)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// DeleteVolume deletes a volume and everything in it. It refuses while any
// sandbox has the volume mounted, a suspended one included: that sandbox
// would come back to an empty directory.
func (m *Manager) DeleteVolume(ctx context.Context, name string) error {
	if !volumeName.MatchString(name) {
		return fmt.Errorf("%w: %s", ErrVolumeNotFound, name)
	}
	m.volMu.Lock()
	defer m.volMu.Unlock()
	v, err := m.engineVolume(ctx, name)
	if err != nil {
		return err
	}
	if p := m.defaultPath(name); p != "" {
		return &InUseError{fmt.Sprintf("volume %s is mounted at %s in every sandbox by the daemon's settings; take it out of them first", name, p)}
	}
	m.mu.Lock()
	users := m.volumeUsers()[name]
	if len(users) > 0 || m.volPending[name] > 0 {
		// Only sandboxes the caller can see and kill are named: a copy
		// still being made, or a sandbox on its way out, is neither.
		var seen []string
		for _, id := range users {
			if rec, ok := m.boxes[id]; ok && !rec.hidden() {
				seen = append(seen, id)
			}
		}
		m.mu.Unlock()
		switch {
		case len(users) == 0:
			return &InUseError{fmt.Sprintf("volume %s is being mounted by a sandbox that is starting", name)}
		case len(seen) == 0:
			return &InUseError{fmt.Sprintf("volume %s is mounted by a sandbox that is being made or removed; try again in a moment", name)}
		}
		return &InUseError{fmt.Sprintf("volume %s is mounted by %s; kill %s first", name, strings.Join(seen, ", "), plural(len(seen), "that sandbox", "those sandboxes"))}
	}
	// No sandbox can take it up from here on.
	m.volDeleting[name] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.volDeleting, name)
		m.mu.Unlock()
	}()

	err = m.cfg.Engine.RemoveVolume(ctx, v.Name)
	switch {
	case errors.Is(err, engine.ErrNotFound):
		return fmt.Errorf("%w: %s", ErrVolumeNotFound, name)
	case errors.Is(err, engine.ErrInUse):
		// No sandbox has it. A container that the start left alone holds
		// it for good; otherwise this is a container on its way out.
		if who := m.heldBy(func(s stranger) bool { return slices.Contains(s.volumes, v.Name) }); who != "" {
			return &InUseError{fmt.Sprintf("volume %s is in use: %s", name, who)}
		}
		return &InUseError{fmt.Sprintf("volume %s is still held by a container that is being removed; try again in a moment", name)}
	case err != nil:
		return fmt.Errorf("deleting volume %s: %w", name, err)
	}
	m.cfg.Log.Info("volume deleted", "name", name)
	return m.forgetAdopted(name)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// ensureDefaultVolumes makes the volumes the daemon was told to mount into
// every sandbox, where they do not exist yet.
func (m *Manager) ensureDefaultVolumes(ctx context.Context) error {
	checked, err := checkMounts(m.cfg.DefaultVolumes)
	if err != nil {
		return err
	}
	m.cfg.DefaultVolumes = checked
	m.volMu.Lock()
	defer m.volMu.Unlock()
	for _, d := range checked {
		if _, err := m.engineVolume(ctx, d.Name); err == nil {
			continue
		} else if !errors.Is(err, ErrVolumeNotFound) {
			return err
		}
		if _, err := m.createVolume(ctx, d.Name); err != nil {
			return fmt.Errorf("making the default volume %s: %w", d.Name, err)
		}
	}
	return nil
}

// forgetAdopted forgets that the daemon took over the volume of that name,
// for a volume that is gone. The caller does not hold m.mu.
func (m *Manager) forgetAdopted(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.adopted[name]; !ok {
		return nil
	}
	delete(m.adopted, name)
	return m.save()
}

// What a daemon says at its start of a volume of boxfork that it does not
// own and that can be its own all the same.
const (
	VolumeOfEarlierBuild = "this daemon does not list, mount or delete a volume of an earlier build that no record of its state file and no --volume names: another daemon of this engine can own it. If this daemon owns it, start the daemon once with the flag that take_over gives"
	VolumeOfOriginal     = "this daemon does not list, mount or delete a volume with the mark of the data folder that this one is a copy of: the daemon of that folder owns it. If that daemon is gone for good, start this daemon once with the flag that take_over gives"
)

// VolumesOfEarlierBuild is what a daemon says when it takes over each
// volume of an earlier build at its first start.
const VolumesOfEarlierBuild = "this daemon takes over each volume of an earlier build on the engine: nothing on the engine shows a second daemon, and every daemon of an earlier build could list and delete these volumes already"

// adoptVolumes gives the daemon, at its start, the volumes without its mark
// that it owns, and says which volumes that it can own it leaves alone.
// earlier says that an earlier build wrote state, the state file, and that
// the file is no copy; the take-over of an earlier build happens then only,
// at the first start of this build.
//
// On an engine where nothing shows a second daemon (secondDaemon), the
// daemon takes over each volume of an earlier build: on such an engine
// every daemon of an earlier build could list and delete each of them, so
// the daemon of the engine loses nothing that it had. Where something does,
// it takes over only each volume of an earlier build that a record mounts
// or that --volume names: these show the volume to be its own. It leaves
// each other one, because the state of an earlier build does not say whose
// it is. A volume that nobody can delete through the API is a smaller harm
// than a volume that the wrong daemon deletes. A person gives the daemon
// such a volume, or one of the original of a copied data folder, with
// --adopt-volume (Config.AdoptVolumes).
//
// Each take-over is in the state file from then on. The daemon of a copy of
// the data folder has none of them (settleMark).
func (m *Manager) adoptVolumes(ctx context.Context, earlier bool, state stateFile) error {
	if m.privateVolumes() {
		return nil
	}
	all, err := m.boxforkVolumes(ctx)
	if err != nil {
		return fmt.Errorf("listing the volumes: %w", err)
	}
	if earlier {
		second, err := m.secondDaemon(ctx, state, all)
		if err != nil {
			return err
		}
		if second == "" {
			var took []string
			for _, v := range all {
				name := v.Labels[LabelVolume]
				if v.Labels[LabelDaemon] == "" && v.Name == volumePrefix+name {
					m.adopted[name] = v.Name
					took = append(took, name)
				}
			}
			if len(took) > 0 {
				m.cfg.Log.Info(VolumesOfEarlierBuild, "count", len(took), "volumes", strings.Join(took, ","))
			}
		} else {
			m.cfg.Log.Warn("the engine shows a second daemon, so this daemon takes over only the volumes of an earlier build that a record of its state file or its --volume names", "shown_by", second)
		}
		names := map[string]bool{}
		for _, rec := range state.Sandboxes {
			if rec == nil {
				continue
			}
			for _, mt := range rec.Volumes {
				names[mt.Name] = true
			}
		}
		for _, d := range m.cfg.DefaultVolumes {
			names[d.Name] = true
		}
		for _, name := range slices.Sorted(maps.Keys(names)) {
			if !volumeName.MatchString(name) {
				continue
			}
			en := volumePrefix + name
			v, err := m.cfg.Engine.Volume(ctx, en)
			if errors.Is(err, engine.ErrNotFound) {
				continue
			}
			if err != nil {
				return fmt.Errorf("looking up volume %s: %w", en, err)
			}
			if v.Labels[LabelManaged] != "true" || v.Labels[LabelVolume] != name || v.Labels[LabelDaemon] != "" {
				continue
			}
			if _, ok := m.adopted[name]; !ok {
				m.adopted[name] = en
				m.cfg.Log.Info("this daemon takes over a volume of an earlier build that a record of its state file or its --volume names", "volume", en, "name", name)
			}
		}
	}
	for _, en := range m.cfg.AdoptVolumes {
		m.adoptOne(ctx, en)
	}
	for _, v := range all {
		name := v.Labels[LabelVolume]
		en, ok := m.adopted[name]
		if !ok {
			en = m.newEngineName(name)
		}
		if m.mine(v, name, en, ok) {
			continue
		}
		switch mark := v.Labels[LabelDaemon]; {
		case mark == "":
			m.cfg.Log.Warn(VolumeOfEarlierBuild, "volume", v.Name, "name", name, "take_over", "--adopt-volume "+v.Name)
		case mark == m.copiedFrom:
			m.cfg.Log.Warn(VolumeOfOriginal, "volume", v.Name, "name", name, "its_mark", mark, "mark", m.daemon, "take_over", "--adopt-volume "+v.Name)
		}
	}
	return nil
}

// secondDaemon names what on the engine shows a daemon besides this one,
// at the first start of this build on the state file of an earlier build,
// or says "" where nothing does: a container of boxfork that no record of
// state names, an image of a snapshot that state does not name, as that of
// a suspended sandbox, or a container or a volume with the mark of another
// daemon. A container with this daemon's mark is its own, such as one that
// its check of gVisor left. An engine that cannot list the images of the
// snapshots cannot show that nothing is there, and gets the answer that
// keeps the volumes of a second daemon safe.
func (m *Manager) secondDaemon(ctx context.Context, state stateFile, volumes []engine.Volume) (string, error) {
	for _, v := range volumes {
		if mark := v.Labels[LabelDaemon]; mark != "" && mark != m.daemon {
			return "the volume " + v.Name + " with the mark " + mark, nil
		}
	}
	containers, err := m.cfg.Engine.List(ctx, LabelManaged+"=true")
	if err != nil {
		return "", fmt.Errorf("listing the containers: %w", err)
	}
	named := map[string]bool{}
	for _, rec := range state.Sandboxes {
		if rec != nil && rec.ContainerID != "" {
			named[rec.ContainerID] = true
		}
	}
	for _, c := range containers {
		if c.Labels[LabelManaged] != "true" || !strings.HasPrefix(c.Name, containerPrefix) || c.Labels[LabelDaemon] == m.daemon || named[c.ID] {
			continue
		}
		return fmt.Sprintf("the container %s, which no record of this daemon names, with the mark %s", shortID(c.ID), readMark(c.Labels[LabelDaemon])), nil
	}
	lister, ok := m.cfg.Engine.(engine.ImageLister)
	if !ok {
		return "an engine that cannot list the images of the snapshots", nil
	}
	refs, err := lister.ImageTags(ctx, snapshotRepo)
	if err != nil {
		return "", fmt.Errorf("listing the images of the snapshots: %w", err)
	}
	known := map[string]bool{}
	for _, snap := range state.Snapshots {
		if snap != nil {
			known[snapshotRef(snap.ID)] = true
		}
	}
	for id := range state.Discarded {
		known[snapshotRef(id)] = true
	}
	for _, ref := range refs {
		if !known[ref] {
			return "the image " + ref + ", which no snapshot of this daemon names", nil
		}
	}
	return "", nil
}

// adoptOne takes over the volume that the engine has under the name en,
// for --adopt-volume. A volume that is not there or not one of boxfork's,
// and a volume of a name that the daemon has already, it leaves, with a
// warning: the daemon starts all the same.
func (m *Manager) adoptOne(ctx context.Context, en string) {
	v, err := m.cfg.Engine.Volume(ctx, en)
	if err != nil {
		m.cfg.Log.Warn("--adopt-volume: this daemon takes over no volume of that name", "volume", en, "error", err)
		return
	}
	name := v.Labels[LabelVolume]
	if v.Labels[LabelManaged] != "true" || !volumeName.MatchString(name) || !strings.HasPrefix(en, volumePrefix) {
		m.cfg.Log.Warn("--adopt-volume: the volume is not a volume of boxfork, and this daemon does not take it over", "volume", en)
		return
	}
	have, err := m.engineVolume(ctx, name)
	switch {
	case err == nil && have.Name == en:
		return
	case err == nil:
		m.cfg.Log.Warn("--adopt-volume: this daemon has a volume of that name already, and does not take over a second one. Delete the volume of this daemon first if you do not need it", "volume", en, "name", name, "volume_of_this_daemon", have.Name)
		return
	case !errors.Is(err, ErrVolumeNotFound):
		m.cfg.Log.Warn("--adopt-volume: this daemon takes over no volume of that name", "volume", en, "error", err)
		return
	}
	m.adopted[name] = en
	m.cfg.Log.Info("this daemon takes over a volume that --adopt-volume names", "volume", en, "name", name, "its_mark", readMark(v.Labels[LabelDaemon]))
}

// engineMounts checks that every volume a sandbox is to mount is there, and
// returns the mounts as the engine takes them. An engine asked to mount a
// volume it does not have makes an empty one of that name and says nothing,
// which a sandbox would take for its data having vanished.
func (m *Manager) engineMounts(ctx context.Context, mounts []Mount) ([]engine.Mount, error) {
	out := make([]engine.Mount, 0, len(mounts))
	for _, mt := range mounts {
		v, err := m.engineVolume(ctx, mt.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, engine.Mount{Volume: v.Name, Path: mt.Path, ReadOnly: mt.ReadOnly})
	}
	return out, nil
}

// unsaved returns the paths of an image's own volumes that no mount covers:
// what is written there is in no snapshot and goes with the container. A
// path with one of boxfork's volumes mounted on it is kept by that volume.
func unsaved(imageVolumes []string, mounts []Mount) []string {
	var out []string
	for _, p := range imageVolumes {
		if !slices.ContainsFunc(mounts, func(mt Mount) bool { return mt.Path == path.Clean(p) }) {
			out = append(out, p)
		}
	}
	return out
}

// mountPaths returns where a sandbox's volumes are mounted.
func mountPaths(mounts []Mount) []string {
	out := make([]string, len(mounts))
	for i, mt := range mounts {
		out[i] = mt.Path
	}
	return out
}

// excluded returns the paths a snapshot of a sandbox leaves out.
func excluded(unsavedPaths []string, mounts []Mount) []string {
	// No path is in both: an image's volume with a mount on it is not unsaved.
	out := append(slices.Clone(unsavedPaths), mountPaths(mounts)...)
	sort.Strings(out)
	return out
}

// ParseMount reads a mount written as on a command line:
// "name:/path" or "name:/path:ro".
func ParseMount(s string) (Mount, error) {
	parts := strings.Split(s, ":")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return Mount{}, invalid("%q is not a volume to mount: write it as name:/path, or name:/path:ro to mount it read-only", s)
	}
	mt := Mount{Name: parts[0], Path: parts[1]}
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
			mt.ReadOnly = true
		case "rw":
		default:
			return Mount{}, invalid("%q is not a volume to mount: after the path comes \"ro\" or \"rw\", not %q", s, parts[2])
		}
	}
	if _, err := checkMounts([]Mount{mt}); err != nil {
		return Mount{}, err
	}
	return mt, nil
}
