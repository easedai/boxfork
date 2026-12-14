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
// volume of boxfork, as docker volume ls shows it, and ":gone" after it
// where the daemon that owns the volume is gone for good.
func CheckAdoptVolume(arg string) error {
	if en, _ := strings.CutSuffix(arg, ":gone"); !engineVolumeName.MatchString(en) {
		return fmt.Errorf("%q is not the engine's name of a volume of boxfork: give the name that docker volume ls shows, which starts with %s, and add :gone if the daemon that owns the volume is gone for good", arg, volumePrefix)
	}
	return nil
}

// CheckReleaseVolume checks a value of --release-volume: the name of a
// volume as boxfork volumes lists it.
func CheckReleaseVolume(name string) error {
	if !volumeName.MatchString(name) {
		return fmt.Errorf("%q is not a volume name: give the name that boxfork volumes lists", name)
	}
	return nil
}

// The values of --adopt-volumes, what the first start after an upgrade
// takes over on an engine where nothing shows a second daemon.
const (
	AdoptAll    = "all"
	AdoptProven = "proven"
)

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

// A claim says on the engine which daemon owns a volume that has not its
// mark: a volume of an earlier build, or one that a daemon took over with
// --adopt-volume. Docker cannot give a volume a label after its create, so
// a claim is a volume of its own, empty, with the labels LabelManaged,
// LabelClaim (the engine's name of the volume) and LabelDaemon (the mark of
// the owner). Its name holds the name of the volume and not the mark: the
// engine makes a volume of one name once, so of two daemons that claim one
// volume at the same moment only one gets it, and both read who did. Every
// daemon reads the claims, so a volume that one daemon took over is no
// other's to take, list, mount or delete, and a claim of another mark
// shows a second daemon. The claim goes with its volume.
const (
	// LabelClaim carries the engine's name of the volume a claim is for.
	LabelClaim  = "boxfork.claim"
	claimPrefix = "boxfork-claim-"
)

// claimName is the engine's name of the claim of the volume en.
func claimName(en string) string { return claimPrefix + strings.TrimPrefix(en, volumePrefix) }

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
// the engine's name that the daemon gives that volume, adopted says if the
// daemon took the volume over, and claimedBy is the mark of the claim on
// the volume, or "" for none. A claim decides; else a volume that the
// daemon made has its mark, one of another daemon another mark, and one of
// an earlier build none.
func (m *Manager) mine(v engine.Volume, name, en string, adopted bool, claimedBy string) bool {
	if v.Name != en || v.Labels[LabelManaged] != "true" || v.Labels[LabelVolume] != name {
		return false
	}
	if claimedBy != "" {
		return claimedBy == m.daemon
	}
	return !adopted && (m.privateVolumes() || v.Labels[LabelDaemon] == m.daemon)
}

// claimOf gives the mark of the claim on the volume en, or "" where it has
// none.
func (m *Manager) claimOf(ctx context.Context, en string) (string, error) {
	if m.privateVolumes() {
		return "", nil
	}
	c, err := m.cfg.Engine.Volume(ctx, claimName(en))
	if errors.Is(err, engine.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("looking up the claim of volume %s: %w", en, err)
	}
	if c.Labels[LabelManaged] != "true" || c.Labels[LabelClaim] != en {
		return "", nil
	}
	return c.Labels[LabelDaemon], nil
}

// engineVolume returns the engine's volume of that name if it is this
// daemon's, and ErrVolumeNotFound otherwise: a volume of another daemon, and
// one somebody else made on this machine, is not one a sandbox can reach.
// The answer is the same as for a name that no volume has.
func (m *Manager) engineVolume(ctx context.Context, name string) (engine.Volume, error) {
	en, adopted := m.engineName(name)
	v, err := m.cfg.Engine.Volume(ctx, en)
	if errors.Is(err, engine.ErrNotFound) {
		return engine.Volume{}, fmt.Errorf("%w: %s", ErrVolumeNotFound, name)
	}
	if err != nil {
		return engine.Volume{}, fmt.Errorf("looking up volume %s: %w", name, err)
	}
	by, err := m.claimOf(ctx, en)
	if err != nil {
		return engine.Volume{}, err
	}
	if !m.mine(v, name, en, adopted, by) {
		return engine.Volume{}, fmt.Errorf("%w: %s", ErrVolumeNotFound, name)
	}
	return v, nil
}

// engineVolumes returns the engine's volumes of boxfork, of every daemon,
// each with the name that it goes by, and the claims: the mark of the
// daemon that claimed each volume, by the engine's name of the volume. The
// engine's own filtering is not relied on.
func (m *Manager) engineVolumes(ctx context.Context) ([]engine.Volume, map[string]string, error) {
	all, err := m.cfg.Engine.Volumes(ctx, LabelManaged+"=true")
	if err != nil {
		return nil, nil, err
	}
	var vols []engine.Volume
	claims := map[string]string{}
	for _, v := range all {
		if v.Labels[LabelManaged] != "true" {
			continue
		}
		if en := v.Labels[LabelClaim]; en != "" {
			if v.Name == claimName(en) && v.Labels[LabelDaemon] != "" && !m.privateVolumes() {
				claims[en] = v.Labels[LabelDaemon]
			}
			continue
		}
		if volumeName.MatchString(v.Labels[LabelVolume]) {
			vols = append(vols, v)
		}
	}
	return vols, claims, nil
}

// ownVolumes returns this daemon's volumes on the engine, by the same test
// engineVolume applies.
func (m *Manager) ownVolumes(ctx context.Context) ([]engine.Volume, error) {
	vols, claims, err := m.engineVolumes(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	adopted := maps.Clone(m.adopted)
	m.mu.Unlock()
	var out []engine.Volume
	for _, v := range vols {
		name := v.Labels[LabelVolume]
		en, ok := adopted[name]
		if !ok {
			en = m.newEngineName(name)
		}
		if m.mine(v, name, en, ok, claims[v.Name]) {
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
	m.forgetAdopted(name)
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
	// The claim goes with its volume.
	if en, adopted := m.engineName(name); adopted && en == v.Name {
		if err := m.cfg.Engine.RemoveVolume(ctx, claimName(en)); err != nil && !errors.Is(err, engine.ErrNotFound) {
			m.cfg.Log.Error("could not remove the claim of a deleted volume; the next start removes it", "volume", en, "error", err)
		}
		m.forgetAdopted(name)
	}
	return nil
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

// forgetAdopted forgets that the daemon took over the volume of that name.
// The caller does not hold m.mu.
func (m *Manager) forgetAdopted(name string) {
	m.mu.Lock()
	delete(m.adopted, name)
	m.mu.Unlock()
}

// claimVolume makes a claim of this daemon on the volume en, and reports
// whether the claim on the engine is this daemon's: of two daemons that
// claim at the same moment, the engine makes the claim for one, and the
// labels say which.
func (m *Manager) claimVolume(ctx context.Context, en string) (bool, error) {
	cn := claimName(en)
	_, err := m.cfg.Engine.CreateVolume(ctx, cn, map[string]string{LabelManaged: "true", LabelClaim: en, LabelDaemon: m.daemon})
	if err != nil && !errors.Is(err, engine.ErrExists) {
		return false, fmt.Errorf("claiming volume %s: %w", en, err)
	}
	c, err := m.cfg.Engine.Volume(ctx, cn)
	if err != nil {
		return false, fmt.Errorf("reading the claim of volume %s: %w", en, err)
	}
	return c.Labels[LabelDaemon] == m.daemon && c.Labels[LabelClaim] == en, nil
}

// What a daemon says at its start of a volume of boxfork that it does not
// own and that can be its own all the same.
const (
	VolumeOfEarlierBuild = "this daemon does not list, mount or delete a volume of an earlier build that no record of its state file and no --volume names, and that no daemon claimed: another daemon of this engine can own it. If this daemon owns it, start the daemon once with the flag that take_over gives"
	VolumeOfOriginal     = "this daemon does not list, mount or delete a volume with the mark of the data folder that this one is a copy of: the daemon of that folder owns it. If that daemon is gone for good, start this daemon once with the flag that take_over gives"
	// VolumesOfAbsentDaemon is said once for each mark that is on volumes
	// or claims and on no container of the engine.
	VolumesOfAbsentDaemon = "volumes of boxfork have the mark or the claim of a daemon that has no container on this engine: a daemon that is stopped, or one that is gone for good, as after a lost data folder. This daemon does not list, mount or delete them. If that daemon is gone for good, give each volume to this daemon with --adopt-volume <volume>:gone"
)

// VolumesOfEarlierBuild is what a daemon says when it takes over the
// volumes of an earlier build at its first start.
const VolumesOfEarlierBuild = "this daemon takes over volumes of an earlier build, with a claim on the engine for each"

// adoptVolumes gives the daemon, at its start, the volumes without its mark
// that it owns, and says which volumes that it can own it leaves alone.
// earlier says that an earlier build wrote state, the state file, and that
// the file is no copy.
//
// The daemon owns each volume with a claim of its mark: the claims are on
// the engine, so a state file that is lost or put back loses none. At the
// first start of this build on a state file of an earlier build, it takes
// over volumes of that build with a claim for each. On an engine where
// nothing shows a second daemon (secondDaemon), it takes over each one,
// unless --adopt-volumes proven says otherwise: on such an engine every
// daemon of an earlier build could list and delete each of them, so the
// daemon of the engine loses nothing that it had. Where something does, it
// takes over only each one that a record mounts or that --volume names:
// these show the volume to be its own. It leaves each other one, because
// the state of an earlier build does not say whose it is. A volume that
// nobody can delete through the API is a smaller harm than a volume that
// the wrong daemon deletes. A volume with a claim of another daemon it
// never takes. A person gives the daemon a volume with --adopt-volume and
// takes one back from it with --release-volume.
func (m *Manager) adoptVolumes(ctx context.Context, earlier bool, state stateFile) error {
	if m.privateVolumes() {
		return nil
	}
	vols, claims, err := m.engineVolumes(ctx)
	if err != nil {
		return fmt.Errorf("listing the volumes: %w", err)
	}
	containers, err := m.cfg.Engine.List(ctx, LabelManaged+"=true")
	if err != nil {
		return fmt.Errorf("listing the containers: %w", err)
	}
	sort.Slice(vols, func(i, j int) bool { return vols[i].Name < vols[j].Name })
	present := map[string]engine.Volume{}
	for _, v := range vols {
		present[v.Name] = v
	}
	// The volumes that this daemon claimed. A claim whose volume is gone,
	// as after a delete that stopped half-way, goes too.
	for en, by := range claims {
		if by != m.daemon {
			continue
		}
		v, ok := present[en]
		if !ok {
			if err := m.cfg.Engine.RemoveVolume(ctx, claimName(en)); err != nil && !errors.Is(err, engine.ErrNotFound) {
				m.cfg.Log.Warn("could not remove the claim of a volume that is gone", "volume", en, "error", err)
			}
			delete(claims, en)
			continue
		}
		m.adopted[v.Labels[LabelVolume]] = en
	}
	records := map[string]bool{}
	proven := map[string]bool{}
	for _, rec := range state.Sandboxes {
		if rec == nil {
			continue
		}
		if rec.ContainerID != "" {
			records[rec.ContainerID] = true
		}
		for _, mt := range rec.Volumes {
			proven[mt.Name] = true
		}
	}
	for _, d := range m.cfg.DefaultVolumes {
		proven[d.Name] = true
	}
	if earlier {
		second, err := m.secondDaemon(ctx, state, vols, claims, containers, records)
		if err != nil {
			return err
		}
		all := second == "" && m.cfg.AdoptAtUpgrade != AdoptProven
		why := "nothing on the engine shows a second daemon, and every daemon of an earlier build could list and delete these volumes already"
		switch {
		case second != "":
			m.cfg.Log.Warn("the engine shows a second daemon, so this daemon takes over only the volumes of an earlier build that a record of its state file or its --volume names", "shown_by", second)
			why = "a record of the state file or --volume names them"
		case !all:
			why = "--adopt-volumes proven: a record of the state file or --volume names them"
		}
		var took []string
		for _, v := range vols {
			name := v.Labels[LabelVolume]
			if v.Labels[LabelDaemon] != "" || v.Name != volumePrefix+name || claims[v.Name] != "" || (!all && !proven[name]) {
				continue
			}
			// A name that the daemon has a volume of already keeps that one.
			own, made := present[m.newEngineName(name)]
			if _, have := m.adopted[name]; have || (made && own.Labels[LabelDaemon] == m.daemon) {
				continue
			}
			ok, err := m.claimVolume(ctx, v.Name)
			if err != nil {
				return err
			}
			if !ok {
				m.cfg.Log.Warn("another daemon claimed a volume of an earlier build at the same moment; it is that daemon's", "volume", v.Name)
				continue
			}
			claims[v.Name] = m.daemon
			m.adopted[name] = v.Name
			took = append(took, name)
		}
		if len(took) > 0 {
			m.cfg.Log.Info(VolumesOfEarlierBuild, "count", len(took), "volumes", strings.Join(took, ","), "why", why)
		}
	}
	for _, a := range m.cfg.AdoptVolumes {
		m.adoptOne(ctx, a, present, claims, containers, records)
	}
	for _, name := range m.cfg.ReleaseVolumes {
		m.releaseOne(ctx, name, proven, claims)
	}
	running := map[string]bool{}
	for _, c := range containers {
		running[c.Labels[LabelDaemon]] = true
	}
	absent := map[string][]string{}
	for _, v := range vols {
		name := v.Labels[LabelVolume]
		en, ok := m.adopted[name]
		if !ok {
			en = m.newEngineName(name)
		}
		if m.mine(v, name, en, ok, claims[v.Name]) {
			continue
		}
		mark := v.Labels[LabelDaemon]
		if by := claims[v.Name]; by != "" {
			mark = by
		}
		switch {
		case mark == "":
			m.cfg.Log.Warn(VolumeOfEarlierBuild, "volume", v.Name, "name", name, "take_over", "--adopt-volume "+v.Name)
		case mark == m.copiedFrom && claims[v.Name] == "":
			m.cfg.Log.Warn(VolumeOfOriginal, "volume", v.Name, "name", name, "its_mark", mark, "mark", m.daemon, "take_over", "--adopt-volume "+v.Name+":gone")
		case !running[mark]:
			absent[mark] = append(absent[mark], v.Name)
		}
	}
	for _, mark := range slices.Sorted(maps.Keys(absent)) {
		m.cfg.Log.Warn(VolumesOfAbsentDaemon, "its_mark", mark, "volumes", strings.Join(absent[mark], ","), "mark", m.daemon)
	}
	return nil
}

// secondDaemon names what on the engine shows a daemon besides this one,
// at the first start of this build on the state file of an earlier build,
// or says "" where nothing does: a volume or a claim with the mark of
// another daemon, a container of boxfork that no record names and that has
// not this daemon's mark, or an image of a snapshot that the state does not
// name, as that of a suspended sandbox. A container with this daemon's mark
// is its own, such as one that its check of gVisor left. An engine that
// cannot list the images of the snapshots cannot show that nothing is
// there, and gets the answer that keeps the volumes of a second daemon safe.
func (m *Manager) secondDaemon(ctx context.Context, state stateFile, vols []engine.Volume, claims map[string]string, containers []engine.Container, records map[string]bool) (string, error) {
	for _, v := range vols {
		if mark := v.Labels[LabelDaemon]; mark != "" && mark != m.daemon {
			return "the volume " + v.Name + " with the mark " + mark, nil
		}
	}
	for _, en := range slices.Sorted(maps.Keys(claims)) {
		if by := claims[en]; by != m.daemon {
			return "the claim of the volume " + en + " by the daemon " + by, nil
		}
	}
	for _, c := range containers {
		if c.Labels[LabelManaged] != "true" || !strings.HasPrefix(c.Name, containerPrefix) || c.Labels[LabelDaemon] == m.daemon || records[c.ID] {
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

// adoptOne takes over the volume that --adopt-volume names: the engine's
// name, and ":gone" where the daemon whose mark or claim it has is gone for
// good. It refuses a volume of another daemon without ":gone", and, with
// it too, one that a container mounts that this daemon did not make, as a
// sandbox of that daemon: that daemon runs. It refuses a second volume of
// a name that the daemon has, and a volume that is not one of boxfork's. A
// refusal is a warning that says why and what to do, and the daemon
// starts.
func (m *Manager) adoptOne(ctx context.Context, arg string, present map[string]engine.Volume, claims map[string]string, containers []engine.Container, records map[string]bool) {
	en, gone := strings.CutSuffix(arg, ":gone")
	v, ok := present[en]
	if !ok {
		m.cfg.Log.Warn("--adopt-volume: the engine has no volume of boxfork of that name, and this daemon takes over nothing", "volume", en)
		return
	}
	name := v.Labels[LabelVolume]
	by := claims[en]
	if by == m.daemon || m.mine(v, name, en, false, by) {
		return
	}
	holder := by
	if holder == "" && v.Labels[LabelDaemon] != m.daemon {
		holder = v.Labels[LabelDaemon]
	}
	if holder != "" && !gone {
		m.cfg.Log.Warn("--adopt-volume: the volume belongs to another daemon, and this daemon does not take it from a daemon that can still run. If that daemon is gone for good, give the flag that take_over gives", "volume", en, "its_mark", holder, "take_over", "--adopt-volume "+en+":gone")
		return
	}
	for _, c := range containers {
		if slices.Contains(c.Volumes, en) && c.Labels[LabelDaemon] != m.daemon && !records[c.ID] {
			m.cfg.Log.Warn("--adopt-volume: a container that this daemon did not make mounts the volume, so its daemon runs, and this daemon does not take the volume, also with :gone. Stop that daemon and remove its container first", "volume", en, "container", shortID(c.ID), "its_mark", readMark(c.Labels[LabelDaemon]))
			return
		}
	}
	if have, err := m.engineVolume(ctx, name); err == nil && have.Name != en {
		m.cfg.Log.Warn("--adopt-volume: this daemon has a volume of that name already, and does not take over a second one. Delete the volume of this daemon first if you do not need it", "volume", en, "name", name, "volume_of_this_daemon", have.Name)
		return
	}
	if by != "" {
		// gone: the claim of the daemon that is gone goes.
		if err := m.cfg.Engine.RemoveVolume(ctx, claimName(en)); err != nil && !errors.Is(err, engine.ErrNotFound) {
			m.cfg.Log.Warn("--adopt-volume: could not remove the claim of the daemon that is gone", "volume", en, "its_mark", by, "error", err)
			return
		}
	}
	won, err := m.claimVolume(ctx, en)
	if err != nil || !won {
		m.cfg.Log.Warn("--adopt-volume: another daemon claimed the volume first, and this daemon takes over nothing", "volume", en, "error", err)
		return
	}
	claims[en] = m.daemon
	m.adopted[name] = en
	m.cfg.Log.Info("this daemon takes over a volume that --adopt-volume names", "volume", en, "name", name, "its_mark", readMark(holder))
}

// releaseOne gives back a volume that the daemon took over, for
// --release-volume: it removes the claim, and the volume and its data stay
// for the daemon that owns it, which takes it over with --adopt-volume. A
// volume that a sandbox of this daemon mounts or that --volume names it
// keeps, and a volume that it made it keeps or deletes. proven are the
// names that the records and --volume name.
func (m *Manager) releaseOne(ctx context.Context, name string, proven map[string]bool, claims map[string]string) {
	en, ok := m.adopted[name]
	if !ok {
		m.cfg.Log.Warn("--release-volume: this daemon took over no volume of that name. It releases only a volume that it took over; a volume that it made it keeps or deletes", "name", name)
		return
	}
	if proven[name] {
		m.cfg.Log.Warn("--release-volume: a sandbox of this daemon or its --volume uses the volume, so this daemon keeps it. Kill that sandbox, or take the volume out of --volume, first", "name", name, "volume", en)
		return
	}
	if err := m.cfg.Engine.RemoveVolume(ctx, claimName(en)); err != nil && !errors.Is(err, engine.ErrNotFound) {
		m.cfg.Log.Warn("--release-volume: could not remove the claim, and this daemon keeps the volume", "name", name, "volume", en, "error", err)
		return
	}
	delete(claims, en)
	delete(m.adopted, name)
	m.cfg.Log.Info("this daemon releases a volume that it took over: it does not list, mount or delete it any more, and its data stays", "name", name, "volume", en, "take_over", "--adopt-volume "+en)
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
