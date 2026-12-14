package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// stateVersion is the version of the state file of this build. Version 2:
// the volumes that the daemon makes have its mark. Each earlier build wrote
// version 1, and a state file of version 1 makes the daemon take over the
// volumes of that build (Manager.adoptVolumes).
const stateVersion = 2

// markFile is the file beside the state file that keeps the mark of the
// daemon with the identity of its data folder. An earlier build does not
// know it and never writes it, so a downgrade, a state file that is put
// back from before the upgrade, and a lost state file keep the mark: the
// volumes and the claims with the mark are the daemon's again.
const markFile = "mark.json"

// markData is what markFile holds; see stateFile for the first fields.
// Saved says that a state file with this mark was written: before that, no
// sandbox of the mark can exist, and a container with the mark is one of
// the trial containers of a start.
type markData struct {
	Version    int    `json:"version"`
	Daemon     string `json:"daemon"`
	Folder     string `json:"folder,omitempty"`
	CopiedFrom string `json:"copied_from,omitempty"`
	Saved      bool   `json:"saved,omitempty"`
}

// stateFile is what is kept on disk. It holds no environment variables or
// other values a sandbox was given: those may be secrets.
type stateFile struct {
	Version int `json:"version"`
	// Daemon is the mark this daemon puts on its containers (LabelDaemon),
	// and Folder the data folder that the mark belongs to (folderID). A
	// state file of 0.4.1 or earlier has neither, and one of the first build
	// with a mark has no Folder. CopiedFrom is the mark of the folder that
	// this one is a copy of, if it is one. markFile keeps the three as well,
	// and is what the daemon reads them from; a state file whose Daemon is
	// not the mark has records of another time or of another daemon.
	Daemon     string        `json:"daemon,omitempty"`
	Folder     string        `json:"folder,omitempty"`
	CopiedFrom string        `json:"copied_from,omitempty"`
	Sandboxes  []*record     `json:"sandboxes"`
	Snapshots  []*snapRecord `json:"snapshots,omitempty"`
	Pools      []*poolRecord `json:"pools,omitempty"`
	// Discarded are snapshot ids whose files must not stay on the engine:
	// snapshots that failed, or were being taken when the daemon stopped
	// (the zero time). They are named here before the engine is asked to
	// save anything, so files can never exist that nothing knows about.
	Discarded map[string]time.Time `json:"discarded,omitempty"`
}

func loadState(path string) (stateFile, error) {
	var st stateFile
	if path == "" {
		return st, nil
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("the state file %s is damaged: %w", path, err)
	}
	return st, nil
}

// Mark gives the mark of the daemon whose state file is at path: the label
// boxfork.daemon of each container and volume it makes. It settles the mark
// first, as settleMark has it, and writes markFile if the mark or its folder
// changed; it never writes the state file. A daemon reads it before its
// first container, the trial one of Detect, so that a start removes that
// container too if it is left over. copiedFrom is the mark it replaced
// because the data folder is a copy made in another folder; it is empty
// when nothing was replaced now.
func Mark(path string) (mark, copiedFrom string, err error) {
	md, copiedFrom, err := settleMark(path)
	return md.Daemon, copiedFrom, err
}

// settleMark gives the data folder of the state file at path a mark, and
// writes markFile where that changed. The mark comes from markFile, or, for
// a folder that has none yet, from the state file, where an earlier build
// with a mark kept it. A folder with no mark gets a new one. A mark that
// was made in another folder is a copy: the folder gets a new mark, and the
// old one goes to CopiedFrom, because the daemon of that folder still puts
// the old one on its containers. A mark of the first build with a mark has
// no folder yet, and is kept. Each step is safe to do again: a start that
// fails after it finds the same mark at the next try.
func settleMark(path string) (md markData, copiedFrom string, err error) {
	if path == "" {
		return markData{Version: 1, Daemon: randID("")}, "", nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return md, "", err
	}
	mp := filepath.Join(dir, markFile)
	b, err := os.ReadFile(mp)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &md); err != nil {
			return md, "", fmt.Errorf("the mark file %s is damaged: %w", mp, err)
		}
	case errors.Is(err, fs.ErrNotExist):
		st, err := loadState(path)
		if err != nil {
			return md, "", err
		}
		md = markData{Daemon: st.Daemon, Folder: st.Folder, CopiedFrom: st.CopiedFrom, Saved: st.Daemon != ""}
	default:
		return md, "", err
	}
	before := md
	here := folderID(dir)
	switch {
	case md.Daemon == "":
		md.Daemon, md.Folder, md.Saved = randID(""), here, false
	case here == "" || md.Folder == here:
	case md.Folder == "":
		md.Folder = here
	default:
		copiedFrom = md.Daemon
		md.Daemon, md.Folder, md.CopiedFrom, md.Saved = randID(""), here, copiedFrom, false
	}
	md.Version = 1
	if md == before && b != nil {
		return md, copiedFrom, nil
	}
	out, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return md, "", err
	}
	return md, copiedFrom, writeAtomic(mp, out)
}

// markSaved notes in markFile that a state file with the mark was written.
func markSaved(path string, md markData) error {
	if path == "" || md.Saved {
		return nil
	}
	md.Saved = true
	out, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(filepath.Dir(path), markFile), out)
}

// save writes the state file. The caller holds m.mu.
func (m *Manager) save() error {
	path := m.cfg.StatePath
	if path == "" {
		return nil
	}
	if !m.loaded {
		// A save before New has loaded the records would write a state file
		// without them, and the next start would remove their containers.
		return errSaveBeforeLoad
	}
	st := stateFile{Version: stateVersion, Daemon: m.daemon, Folder: m.folder, CopiedFrom: m.copiedFrom, Sandboxes: make([]*record, 0, len(m.boxes))}
	for _, rec := range m.boxes {
		st.Sandboxes = append(st.Sandboxes, rec)
	}
	sort.Slice(st.Sandboxes, func(i, j int) bool { return st.Sandboxes[i].ID < st.Sandboxes[j].ID })
	for _, snap := range m.snaps {
		st.Snapshots = append(st.Snapshots, snap)
	}
	sort.Slice(st.Snapshots, func(i, j int) bool { return st.Snapshots[i].ID < st.Snapshots[j].ID })
	for _, pool := range m.pools {
		st.Pools = append(st.Pools, pool)
	}
	sort.Slice(st.Pools, func(i, j int) bool { return st.Pools[i].ID < st.Pools[j].ID })
	st.Discarded = m.trash
	return writeState(path, st)
}

// errSaveBeforeLoad refuses a write of the state file before New has
// loaded its records.
var errSaveBeforeLoad = errors.New("the state file is not written before the daemon has loaded its records")

// writeState writes a state file whole, or leaves the one before.
func writeState(path string, st stateFile) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, b)
}

// writeAtomic writes a file of the data folder whole, or leaves the one
// before.
func writeAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// Write beside the file and rename: a crash leaves the old state or the
	// new one, never half of either.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(b)
	// On disk before the rename, or a power cut could leave an empty file
	// under the real name.
	serr := tmp.Sync()
	cerr := tmp.Close()
	if werr != nil || serr != nil || cerr != nil {
		os.Remove(tmp.Name())
		return errors.Join(werr, serr, cerr)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// ErrLocked reports a lock that another process holds.
var ErrLocked = errors.New("another process holds the lock")

// lockFile is the file of the lock of a data folder.
const lockFile = "daemon.lock"

// LockFolder takes the lock of the data folder of the state file at path,
// for as long as the daemon runs. Two daemons on one data folder have one
// mark, and each removes the containers of the other at its start; so the
// second one does not start.
func LockFolder(path string) (*os.File, error) {
	f, err := Lock(filepath.Join(filepath.Dir(path), lockFile))
	if errors.Is(err, ErrLocked) {
		return nil, fmt.Errorf("another daemon uses the data directory %s: two daemons on one data directory remove the sandboxes of each other, so this one does not start. Give each daemon a data directory of its own (--data-dir): %w", filepath.Dir(path), ErrLocked)
	}
	return f, err
}
