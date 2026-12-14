// Package guest is the helper that runs inside every sandbox.
//
// The daemon never opens a network connection to a sandbox. Each operation is
// one exec of this helper, and the two sides talk over that exec's stdio:
//
//	guest init          PID 1: reap zombies, exit on SIGTERM
//	guest run           run a command; framed stdio both ways
//	guest serve         run many commands over one connection
//	guest fs  <spec>    one filesystem operation
//	guest dial <port>   pipe stdio to a TCP port inside the sandbox
//	guest listen <port> take connections on a port until stdin ends
//	guest bridge <port> carry one connection to a loopback port of the sandbox
//	guest session       run a session's program with the spec on its input; framed stdio both ways
//	guest hangup        end what a session left; the mark on its input
//
// That keeps a sandbox controllable with networking disabled, and means an
// idle sandbox runs nothing but a sleeping PID 1. The one exception is `guest
// serve`, which the daemon keeps open while commands follow one another and
// closes when they stop.
package guest

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Path is where the daemon installs the helper inside a sandbox.
const Path = "/.boxfork/guest"

// Frame types. Daemon to guest frames are below 0x10, guest to daemon above.
const (
	FrameSpec     byte = 0x01 // JSON RunSpec, the first frame of `run`; JSON SessionSpec for `session`
	FrameStdin    byte = 0x02 // bytes for the process's stdin (or a file body)
	FrameStdinEOF byte = 0x03 // close stdin (or end of file body)
	FrameSignal   byte = 0x04 // signal name or number, as text
	// FrameClose stops a command of `serve` and everything it started.
	// Nothing more is reported for it.
	FrameClose byte = 0x05
	// FrameResize sets the size of the terminal of a session: JSON
	// TermSize.
	FrameResize byte = 0x06
	// FrameExitRead says that the daemon read the FrameExit of a session,
	// so the session command may end: see session.go.
	FrameExitRead byte = 0x07
	// FrameBeat says that the engine of a session is there; it has no
	// payload. See SessionSpec.BeatMS.
	FrameBeat byte = 0x08

	// FrameHello is the first frame of `serve`: JSON Hello.
	FrameHello   byte = 0x10
	FrameStarted byte = 0x11 // JSON Started
	FrameStdout  byte = 0x12
	FrameStderr  byte = 0x13
	FrameExit    byte = 0x14 // JSON Exit; always the last frame of `run`
)

// MaxFrame bounds one frame's payload.
const MaxFrame = 4 << 20

// WriteFrame writes one frame with a single Write call.
func WriteFrame(w io.Writer, typ byte, p []byte) error {
	if len(p) > MaxFrame {
		return fmt.Errorf("frame too large: %d bytes", len(p))
	}
	buf := make([]byte, 5+len(p))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:5], uint32(len(p)))
	copy(buf[5:], p)
	_, err := w.Write(buf)
	return err
}

// ReadFrame reads one frame. It returns io.EOF only on a clean end between
// frames; a stream cut inside a frame is io.ErrUnexpectedEOF.
func ReadFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[1:5])
	if n > MaxFrame {
		return 0, nil, fmt.Errorf("frame too large: %d bytes", n)
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return hdr[0], p, nil
}

// The first check of a stream of the helper. Each frame starts with its
// type, and each type is below 0x20, a control character; the answer of `fs`
// starts with "{". An engine that could not start the helper writes its own
// words where the output of the helper goes, and closes the stream: Docker
// writes "OCI runtime exec failed: ...". A reader that took those words for
// a frame read a length from four of their letters, and said "frame too
// large" where the engine had said why the helper did not start. So a reader
// looks at the first byte before it reads the first frame or answer, and
// gives the words of the engine as what they are.

// maxForeign bounds what a reader keeps of words that are not the helper's.
const maxForeign = 4 << 10

// NotFrames returns the words that r starts with when they cannot be the
// frames of the helper, and ok false when r starts with a frame or ends
// before its first byte.
func NotFrames(r *bufio.Reader) (words string, ok bool) {
	return foreign(r, func(b byte) bool { return b < 0x20 })
}

// NotAnAnswer is NotFrames for the answer line of `fs`, which is JSON.
func NotAnAnswer(r *bufio.Reader) (words string, ok bool) {
	return foreign(r, func(b byte) bool { return b == '{' })
}

func foreign(r *bufio.Reader, helpers func(byte) bool) (string, bool) {
	first, err := r.Peek(1)
	if err != nil || helpers(first[0]) {
		return "", false
	}
	// The engine writes a line and ends the stream. What runs on past the
	// bound is not that, and is left for the reader, which says what is
	// wrong with it: a helper that answers without end, for one.
	words, err := r.Peek(min(maxForeign, r.Size()))
	if err == nil {
		return "", false
	}
	r.Discard(len(words))
	return strings.TrimSpace(strings.Map(printable, strings.ToValidUTF8(string(words), "?"))), true
}

// printable keeps a control character of the words out of a message: they
// come from the sandbox's side of the engine, and a terminal acts on one.
func printable(r rune) rune {
	if r < 0x20 || r == 0x7f {
		return ' '
	}
	return r
}

// A frame of `serve` also says which command it is about: the type, the
// command's number and the payload's length, then the payload.
const muxHeader = 9

// WriteMux writes one frame of `serve` with a single Write call.
func WriteMux(w io.Writer, typ byte, id uint32, p []byte) error {
	if len(p) > MaxFrame {
		return fmt.Errorf("frame too large: %d bytes", len(p))
	}
	buf := make([]byte, muxHeader+len(p))
	buf[0] = typ
	binary.BigEndian.PutUint32(buf[1:5], id)
	binary.BigEndian.PutUint32(buf[5:9], uint32(len(p)))
	copy(buf[muxHeader:], p)
	_, err := w.Write(buf)
	return err
}

// ReadMux reads one frame of `serve`. Like ReadFrame it returns io.EOF only
// on a clean end between frames.
func ReadMux(r io.Reader) (typ byte, id uint32, p []byte, err error) {
	var hdr [muxHeader]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[5:9])
	if n > MaxFrame {
		return 0, 0, nil, fmt.Errorf("frame too large: %d bytes", n)
	}
	p = make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return 0, 0, nil, err
	}
	return hdr[0], binary.BigEndian.Uint32(hdr[1:5]), p, nil
}

// MuxWriter serialises frames of `serve` from several goroutines onto one
// stream.
type MuxWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func NewMuxWriter(w io.Writer) *MuxWriter { return &MuxWriter{w: w} }

func (m *MuxWriter) Write(typ byte, id uint32, p []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return WriteMux(m.w, typ, id, p)
}

// FrameWriter serialises frames from several goroutines onto one stream.
type FrameWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func NewFrameWriter(w io.Writer) *FrameWriter { return &FrameWriter{w: w} }

func (f *FrameWriter) Write(typ byte, p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return WriteFrame(f.w, typ, p)
}

// RunSpec describes a command to run. Exactly one of Cmd and Argv is set: Cmd
// goes through a shell, Argv is executed directly.
type RunSpec struct {
	Cmd       string            `json:"cmd,omitempty"`
	Argv      []string          `json:"argv,omitempty"`
	Cwd       string            `json:"cwd,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	TimeoutMS int64             `json:"timeout_ms,omitempty"`
	// Stdin keeps the process's stdin open for FrameStdin frames. Without it
	// the process reads from /dev/null, so a command that reads stdin ends
	// instead of hanging.
	Stdin bool `json:"stdin,omitempty"`
}

// Hello is what `serve` says first.
type Hello struct {
	Version string `json:"version"`
}

// Started is sent once the process exists.
type Started struct {
	PID int `json:"pid"`
}

// Exit is the last frame of a run.
type Exit struct {
	ExitCode int    `json:"exit_code"`
	Signal   string `json:"signal,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	// Error is set when the command could not be started at all.
	Error string `json:"error,omitempty"`
	// Why says why the command could not be started, where the helper
	// found it by looking (see Look). It is absent for another reason, and
	// from a helper of an earlier build.
	Why *Why `json:"why,omitempty"`
}

// What was not in the sandbox for a program that could not be started.
const (
	MissingProgram = "program"
	MissingDir     = "directory"
)

// FSSpec is one filesystem operation.
type FSSpec struct {
	Op   string `json:"op"` // read, write, list, stat, mkdir, remove, rename
	Path string `json:"path"`
	To   string `json:"to,omitempty"`   // rename target
	Mode uint32 `json:"mode,omitempty"` // write: permission bits; 0 keeps or defaults
	// Within, for a read and a list, is a directory above Path that the
	// answer must come from. The helper follows no link at Within or below
	// it, so a name that a program swapped for a link brings nothing from
	// outside it: the answer is then an error. A helper of an earlier build
	// does not know the field, and follows each link as it did.
	Within string `json:"within,omitempty"`
	// Dir and Search are the directory and the PATH of the op "look",
	// whose Path is the name of a program: see Look. A helper of an
	// earlier build does not know the op, and refuses it as invalid.
	Dir    string `json:"dir,omitempty"`
	Search string `json:"search,omitempty"`
}

// FSHeader is the first line the helper prints for an fs operation. For a
// read, Size bytes of file content follow it.
type FSHeader struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Size    int64  `json:"size,omitempty"`
	// Mode is the permission bits of a file that is read.
	Mode    uint32  `json:"mode,omitempty"`
	Entry   *Entry  `json:"entry,omitempty"`
	Entries []Entry `json:"entries,omitempty"`
	// Why is the answer of the op "look".
	Why *Why `json:"why,omitempty"`
}

// Entry describes a file or directory.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	Type    string    `json:"type"` // file, dir, symlink, other
	Size    int64     `json:"size"`
	Mode    uint32    `json:"mode"`
	ModTime time.Time `json:"mtime"`
}

// Error codes in FSHeader.Code.
const (
	CodeNotFound   = "not_found"
	CodePermission = "permission_denied"
	CodeIsDir      = "is_directory"
	CodeNotDir     = "not_directory"
	CodeInvalid    = "invalid_argument"
	CodeIO         = "io_error"
)
