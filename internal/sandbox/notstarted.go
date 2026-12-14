package sandbox

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// Why a program did not start, and who says it (decision 49).
//
// The helper of the sandbox starts each program, so it knows when a start
// failed and why: it gives the sentence and the status of a shell, 127 for
// a program that is not there and 126 for one that cannot be executed. On
// Docker the program of a session starts through the helper's start
// command for the same reason. The daemon passes those on as the output
// and the status of the program, and never decides from a process number,
// a status or bytes that a program can write that a program did not start.
//
// The daemon says one thing itself: that the sandbox could not start the
// helper. It knows that from two facts that no program in the sandbox can
// make so: the engine answered the start of the helper with an error, or
// the stream of the helper ended, or went wrong, before its first frame.

// CodeNotStarted is the API's code of a NotStartedError.
const CodeNotStarted = "not_started"

// NotStartedError is a helper of boxfork that the sandbox could not start:
// nothing of the command or the session ran.
type NotStartedError struct {
	Msg string
}

func (e *NotStartedError) Error() string { return e.Msg }

// maxSandboxWords is the most characters of words of the sandbox's side
// that a message carries. A message of the helper about a file names the
// path that the client asked about, which can be as long as a path is
// (PATH_MAX of Linux), so it keeps more.
const (
	maxSandboxWords = 200
	maxFileMessage  = 4096
)

// cleaned makes words that came from the side of the sandbox fit for a
// message: words of the helper, which something in the sandbox can
// replace, and words of the engine, which can hold those of the sandbox.
// It takes out each control and format character (C0, C1, the marks of
// direction, the characters of zero width), makes each run of space one
// space, and cuts the words to most characters, with "..." at the cut.
// Each path that puts such words into an error, an event of a stream, an
// answer of the API or a text of a tool goes through it, by fromSandbox or
// fileMessage: TestWordsOfTheSandboxAreClean holds each one.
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

// fileMessage is cleaned for the message of the helper about a file.
func fileMessage(s string) string { return cleaned(s, maxFileMessage) }

// quoted is fromSandbox in quotation marks, which show where the words of
// the sandbox start and end.
func quoted(s string) string {
	return `"` + strings.ReplaceAll(fromSandbox(s), `"`, `'`) + `"`
}

// aboutProcesses reports whether words of an engine are about the processes
// or the memory of the sandbox: the one cause that the hint of the limit of
// processes is for.
func aboutProcesses(words string) bool {
	w := strings.ToLower(words)
	for _, s := range []string{"resource temporarily unavailable", "errno=11", "eagain", "cannot allocate memory", "procready", "new os thread", "pids", "too many processes", "out of memory"} {
		if strings.Contains(w, s) {
			return true
		}
	}
	return false
}

// helperNotStarted is the error of a helper that the sandbox could not
// start; words are what the engine or the helper said of it.
func (m *Manager) helperNotStarted(id, words string) error {
	m.cfg.Log.Info("the helper could not be started in a sandbox", "id", id, "said", fromSandbox(words))
	said := quoted(runtimeWords(words))
	if aboutProcesses(words) {
		return &NotStartedError{Msg: fmt.Sprintf("the sandbox could not start a process: it is at its limit of processes (%d). End some of its processes, or start the daemon with a higher --pids-limit. The engine or the sandbox said: %s", m.cfg.PidsLimit, said)}
	}
	return &NotStartedError{Msg: "the sandbox could not start the helper of boxfork, so nothing ran. The engine or the sandbox said: " + said}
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
// Where the helper said the cause, the message is made here, with where a
// program comes from in this sandbox. A helper of an earlier build gives
// its own words.
func (m *Manager) commandFailed(id string, spec guest.RunSpec, e guest.Exit) string {
	if e.Why != nil && len(spec.Argv) > 0 {
		why := *e.Why
		why.Interpreter, why.Arch, why.User = fromSandbox(why.Interpreter), fromSandbox(why.Arch), fromSandbox(why.User)
		if msg := why.Words(spec.Argv[0], spec.Cwd); msg != "" {
			if why.Missing == guest.MissingProgram && !strings.Contains(spec.Argv[0], "/") {
				msg += ": " + m.programsOf(id)
			}
			return msg
		}
	}
	if e.Error == "" {
		return "the command could not be started"
	}
	msg := fromSandbox(e.Error)
	if aboutProcesses(e.Error) {
		// The kernel refused the start for want of a process: the words
		// are about it, and the sentence names the limit.
		msg += fmt.Sprintf(". The sandbox is at its limit of processes (%d): end some of its processes, or start the daemon with a higher --pids-limit", m.cfg.PidsLimit)
	}
	return msg
}

// programsOf says where the programs of a sandbox come from, for a program
// that it does not have.
func (m *Manager) programsOf(id string) string {
	m.mu.Lock()
	rec, ok := m.boxes[id]
	var image, isolation string
	if ok {
		image, isolation = rec.Image, rec.Isolation
	}
	m.mu.Unlock()
	switch {
	case isolation == IsolationProcess:
		return guest.InstallInProcessMode
	case image != "":
		return fmt.Sprintf("the image %s does not have it on the PATH; install it in the sandbox, use an image that has it, or give its full path", image)
	}
	return guest.InstallInSandbox
}

// startsThroughHelper reports whether the helper of a sandbox has the start
// command: it does in each sandbox that a daemon of this build started
// (see record.Helper).
func startsThroughHelper(helper string) bool {
	v, err := strconv.Atoi(helper)
	return err == nil && v >= 10
}
