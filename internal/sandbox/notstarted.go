package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// Why a program did not start, and who says it (decision 49).
//
// The helper of the sandbox says why a program cannot start: it gives the
// sentence and the status of a shell, 127 for a program that is not there
// and 126 for one that cannot be executed. Where the helper starts the
// program (a command, a session on Kubernetes, the launcher of the process
// isolation mode), it looks after the failure. Where the engine starts the
// program of a session itself, as Docker does, the helper looks first
// (lookFirst): a fault that it finds ends the session at once with the
// sentence and the status, and else the engine starts the program as
// before. The daemon never decides from a process number, a status or
// bytes that a program can write that a program did not start.
//
// The daemon says one thing itself: that the sandbox could not start the
// helper. It knows that from two facts that no program in the sandbox can
// make so: the engine answered the start of the helper with an error, or
// the stream of the helper ended, or went wrong, before its first frame.
// It names the limit of processes as the cause only where the engine says
// that the sandbox is at that limit (atLimit).

// CodeNotStarted is the API's code of a NotStartedError.
const CodeNotStarted = "not_started"

// NotStartedError is a helper of boxfork that the sandbox could not start:
// nothing of the command or the session ran.
type NotStartedError struct {
	Msg string
}

func (e *NotStartedError) Error() string { return e.Msg }

// maxSandboxWords is the most characters of words of the sandbox's side
// that a message carries: words of the engine, or of a helper that
// failed. A sentence that the helper builds from a fixed text and the
// paths it names keeps more: a path can be as long as the kernel lets it
// be (PATH_MAX of Linux).
const (
	maxSandboxWords   = 200
	maxHelperSentence = 4096
)

// cleaned makes words that came from the side of the sandbox fit for a
// message: words of the helper, which something in the sandbox can
// replace, and words of the engine, which can hold those of the sandbox.
// It takes out each control and format character (C0, C1, the marks of
// direction, the characters of zero width), makes each run of space one
// space, and cuts the words to most characters, with "..." at the cut.
// Each path that puts such words into an error, an event of a stream, an
// answer of the API or a text of a tool goes through it, by fromSandbox or
// helperSentence: TestWordsOfTheSandboxAreClean holds each one.
func cleaned(s string, most int) string {
	var b strings.Builder
	n, space := 0, false
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.Is(unicode.Cc, r) {
			space = b.Len() > 0
			continue
		}
		if unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar {
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
			n++
		}
		if n >= most {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// fromSandbox is cleaned for the words of a helper or an engine that
// failed: at most 200 characters.
func fromSandbox(s string) string { return cleaned(s, maxSandboxWords) }

// helperSentence is cleaned for a sentence of the helper, which names
// paths: a refusal of a file, or why a program could not start.
func helperSentence(s string) string { return cleaned(s, maxHelperSentence) }

// quoted is fromSandbox in quotation marks, which show where the words of
// the sandbox start and end.
func quoted(s string) string {
	return `"` + strings.ReplaceAll(fromSandbox(s), `"`, `'`) + `"`
}

// startRoom is how many processes below its limit a sandbox is taken to
// be at the limit: a start takes a few, for the threads of the helper and
// of the runtime of the engine.
const startRoom = 8

// atLimit asks the engine how many processes the sandbox has and its limit
// of them, and reports whether it is at that limit. An engine that cannot
// say, or a sandbox with no limit, is not at a limit that is known.
func (m *Manager) atLimit(id string) (current, limit int, at bool) {
	pc, ok := m.cfg.Engine.(engine.ProcessCount)
	if !ok {
		return 0, 0, false
	}
	m.mu.Lock()
	rec, found := m.boxes[id]
	containerID := ""
	if found {
		containerID = rec.ContainerID
	}
	m.mu.Unlock()
	if containerID == "" {
		return 0, 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	current, limit, err := pc.Processes(ctx, containerID)
	if err != nil || limit <= 0 {
		return 0, 0, false
	}
	return current, limit, limit-current < startRoom
}

// limitSentence says that the sandbox is at its limit of processes.
func limitSentence(current, limit int) string {
	return fmt.Sprintf("at its limit of processes: it has %d, and its limit is %d. End some of its processes, or start the daemon with a higher --pids-limit", current, limit)
}

// helperNotStarted is the error of a helper that the sandbox could not
// start; words are what the engine or the helper said of it.
func (m *Manager) helperNotStarted(id, words string) error {
	m.cfg.Log.Info("the helper could not be started in a sandbox", "id", id, "said", fromSandbox(words))
	said := quoted(runtimeWords(words))
	if current, limit, at := m.atLimit(id); at {
		return &NotStartedError{Msg: "the sandbox could not start a process: it is " + limitSentence(current, limit) + ". The engine or the sandbox said: " + said}
	}
	return &NotStartedError{Msg: "the engine could not start a process in the sandbox, so nothing ran. The engine or the sandbox said: " + said +
		". The machine or the container that runs the daemon can be at a limit of its own"}
}

// noFrame is the error of a stream of the helper that ended, or went
// wrong, before its first frame. What was said is what came in place of
// the frame; else the first line of what the helper or the engine wrote on
// the error output; else the error of the read, where the stream did not
// just end.
func (m *Manager) noFrame(id string, none *guest.NoFrame, stderr string) error {
	words := strings.TrimSpace(string(none.Said))
	if words == "" {
		words = firstLine(stderr)
	}
	if words == "" && !errors.Is(none.Err, io.EOF) && !errors.Is(none.Err, io.ErrUnexpectedEOF) {
		words = none.Err.Error()
	}
	return m.helperNotStarted(id, words)
}

// helperErr is the error of an engine whose start of the helper failed.
func (m *Manager) helperErr(id string, err error) error {
	if ns := (*engine.NotStarted)(nil); errors.As(err, &ns) {
		return m.helperNotStarted(id, ns.Text)
	}
	return err
}

// runtimeWords takes off what the container runtime puts before and after
// its reason, which names the runtime and not the cause: the cause then
// fits in the words that a message keeps.
func runtimeWords(s string) string {
	s = strings.TrimSpace(s)
	for _, p := range []string{"OCI runtime exec failed:", "exec failed:", "unable to start container process:", "executing processes for container:", "Error:"} {
		s = strings.TrimSpace(strings.TrimPrefix(s, p))
	}
	s = strings.TrimSuffix(s, ": unknown")
	if s == "" {
		return "nothing"
	}
	return s
}

// firstLine is the first line of what was written on an error output: the
// reason, where a crash of a runtime follows it with a trace that no
// person needs.
func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(line)
}

// exitOf makes the end of a command, as the helper reported it, fit for a
// client. The words in it come from the sandbox. A command with an error
// did not start, so its status is not 0: an answer never says success and
// an error together.
func (m *Manager) exitOf(id string, spec guest.RunSpec, e guest.Exit) guest.Exit {
	e.Signal = fromSandbox(e.Signal)
	if e.Error != "" || e.Why != nil {
		e.Error = m.commandFailed(id, spec, e)
		if e.ExitCode == 0 {
			e.ExitCode = 126
		}
	}
	e.Why = nil
	return e
}

// commandFailed is the error of a command that the helper could not start.
// Where the helper said the cause, the message is made here, in the words
// of a session that did not start (whyWords). A helper of an earlier build
// gives its own words. Where the kernel refused for a cause that the
// helper does not name, the sentence names the limit of processes if the
// engine says that the sandbox is at it.
func (m *Manager) commandFailed(id string, spec guest.RunSpec, e guest.Exit) string {
	if e.Why != nil && len(spec.Argv) > 0 {
		if msg := m.whyWords(id, *e.Why, spec.Argv[0], spec.Cwd); msg != "" {
			return msg
		}
	}
	if e.Error == "" {
		return "the command could not be started"
	}
	msg := helperSentence(e.Error)
	if current, limit, at := m.atLimit(id); at {
		msg += ". The sandbox is " + limitSentence(current, limit)
	}
	return msg
}

// whyWords is the sentence of a program that cannot start for the cause
// that the helper found, as each surface gives it. The fields of the cause
// come from the sandbox, so they are cleaned. It is empty for a cause that
// this build does not know.
func (m *Manager) whyWords(id string, why guest.Why, program, dir string) string {
	why.Interpreter, why.Arch, why.User = helperSentence(why.Interpreter), fromSandbox(why.Arch), fromSandbox(why.User)
	msg, _ := guest.NotStarted(why, program, dir, m.programsOf(id), nil)
	if why.Words(program, dir) == "" {
		return ""
	}
	return msg
}

// programsOf says where the programs of a sandbox come from, for a program
// that it does not have: the same words that the helper gives.
func (m *Manager) programsOf(id string) string {
	m.mu.Lock()
	rec, ok := m.boxes[id]
	process := ok && rec.Isolation == IsolationProcess
	m.mu.Unlock()
	if process {
		return guest.InstallInProcessMode
	}
	return guest.InstallInSandbox
}

// lookBound is how long the look before a session may take. A look takes
// milliseconds; a helper that takes this long is not answering.
const lookBound = 10 * time.Second

// lookFirst asks the helper of a sandbox why a program cannot start, before
// an engine starts it: see the op "look" of the helper. ok is false where
// the look could not run: the helper did not start, or it is of an earlier
// build, which does not know the op. No fault is then known.
func (m *Manager) lookFirst(ctx context.Context, id, program, dir string, env map[string]string) (guest.Why, bool) {
	// The look is a short call of the daemon and no command of a person,
	// so it has a bound: a helper that does not answer in that time gives
	// no fault, and the session goes on without it.
	ctx, cancel := context.WithTimeout(ctx, m.lookWait)
	defer cancel()
	// Without a PATH of the request, the helper takes the PATH of the
	// sandbox, which it runs with, as the program does.
	h, err := m.simple(ctx, id, guest.FSSpec{Op: "look", Path: program, Dir: dir, Search: env["PATH"]})
	if err != nil || h.Why == nil {
		if err != nil {
			m.cfg.Log.Debug("the helper could not look before a session; the engine starts the program", "id", id, "error", err)
		}
		return guest.Why{}, false
	}
	return *h.Why, true
}

// saidStream is the stream of a session whose program the look found
// cannot start: the sentence on the error output, and the end with the
// status. With a terminal, the terminal joins the two outputs and ends a
// line with a carriage return too.
func saidStream(sentence string, status int, terminal bool) *engine.ExecStream {
	var mu sync.Mutex
	said := false
	take := func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		if said {
			return 0, io.EOF
		}
		said = true
		return copy(p, sentence), nil
	}
	s := &engine.ExecStream{
		Stdin:  io.Discard,
		Stderr: func() string { return "" },
		Wait:   func(context.Context) (int, error) { return status, nil },
		Closer: io.NopCloser(nil),
	}
	if terminal {
		sentence = strings.ReplaceAll(sentence, "\n", "\r\n")
		s.Stdout = readerFunc(take)
		s.Resize = func(context.Context, uint16, uint16) error { return nil }
	} else {
		s.Next = func(p []byte) (int, bool, error) { n, err := take(p); return n, true, err }
		s.EndInput = func() error { return nil }
	}
	return s
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }
