package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// A program that could not be started is one error of the product. Docker
// with gVisor, a plain container, Podman, the process isolation mode and
// the helper of each sandbox each say it in words of their own, which name
// the runtime ("OCI runtime exec failed: ..."), or a file that is not the
// one at fault ("fork/exec /bin/bash: no such file or directory" for a
// directory that is not there). The client gets one message made here
// instead, from what the helper finds when it looks (guest.Look): the
// program or the directory is not there, the directory is a file, the
// program cannot be executed, its interpreter is not there, or it is for
// another CPU. The status is the one a shell gives: 127 for what is not
// there and 126 for what cannot be executed.
//
// Where nothing was found by looking, the message gives the words of the
// engine. Those words can come from the sandbox, which can replace the
// helper, so they are marked as such, cut short, and have no character that
// acts on a terminal.

// CodeNotStarted is the API's code of a NotStartedError.
const CodeNotStarted = "not_started"

// NotStartedError is a program, or a process of the helper, that the sandbox
// could not start: nothing of it ran. ExitCode is the status that a shell
// gives such a program.
type NotStartedError struct {
	Msg      string
	ExitCode int
}

func (e *NotStartedError) Error() string { return e.Msg }

// maxSandboxWords is the most characters of words of the sandbox's side
// that a message carries.
const maxSandboxWords = 200

// sandboxWords makes words of the sandbox's side fit for a message: no
// control or format character (C0, C1, the marks of direction, the
// characters of zero width), each run of space as one space, at most
// maxSandboxWords characters, in quotation marks.
func sandboxWords(s string) string {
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
		if n >= maxSandboxWords {
			b.WriteString("...")
			break
		}
		if r == '"' {
			r = '\''
		}
		b.WriteRune(r)
		n++
	}
	return `"` + b.String() + `"`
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

// notStartedMsg says why a program did not start. why is what the helper
// found by looking, words the words of the engine or the helper for
// another cause. program is the program as the request named it, dir the
// directory it asked for. An empty program is the helper itself.
func (m *Manager) notStartedMsg(id string, why guest.Why, program, dir, words string) string {
	if why != (guest.Why{}) {
		msg := why.Words(program, dir)
		switch {
		case why.Missing == guest.MissingProgram:
			msg += ": " + m.programsOf(id)
		case why.Missing == guest.MissingDir:
			msg += "; make it first, or start in a directory that the sandbox has"
		}
		return msg
	}
	what := "a process"
	if program != "" {
		what = "the program " + strconv.Quote(program)
	}
	return m.couldNotStart(what, "The engine or the sandbox said:", runtimeWords(words))
}

// couldNotStart says that the sandbox could not start what, and why where
// the words say it. Words about processes or memory are the limit of
// processes of the sandbox: that is the sentence, and the words follow it.
func (m *Manager) couldNotStart(what, label, words string) string {
	if aboutProcesses(words) {
		return fmt.Sprintf("the sandbox could not start %s: it is at its limit of processes (%d). End some of its processes, or start the daemon with a higher --pids-limit. %s %s", what, m.cfg.PidsLimit, label, sandboxWords(words))
	}
	return fmt.Sprintf("the sandbox could not start %s. %s %s", what, label, sandboxWords(words))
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
		return "in the process isolation mode a sandbox has the programs of the container that the daemon runs in; install it there, or give its full path"
	case image != "":
		return fmt.Sprintf("the image %s does not have it on the PATH; install it in the sandbox, use an image that has it, or give its full path", image)
	}
	return "no directory of the PATH of the sandbox holds it; install it, or give its full path"
}

// runtimeWords takes off what the container runtime puts before and after
// its reason, which names the runtime and not the cause.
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

// startFailed turns an engine's NotStarted for the program of a session into
// the error of the client. The process isolation mode looked already; for
// another engine the helper of the sandbox looks now, which starts nothing.
func (m *Manager) startFailed(ctx context.Context, id string, argv []string, cwd string, env map[string]string, ns *engine.NotStarted) error {
	m.cfg.Log.Info("a program could not be started in a sandbox", "id", id, "program", argv[0], "engine", ns.Text)
	var why guest.Why
	switch {
	case ns.Why != nil:
		why = *ns.Why
	default:
		w, err := m.look(ctx, id, argv[0], cwd, env)
		if err == nil {
			why = w
		} else if ns.Code == 127 {
			// A helper of an earlier build does not look. Docker gives the
			// same status to a program and to a directory that are not
			// there, and a runtime enters the directory first.
			why = guest.Why{Missing: guest.MissingProgram}
			if cwd != "" && !m.isDir(ctx, id, cwd) {
				why = guest.Why{Missing: guest.MissingDir}
			}
		}
	}
	code := 126
	if why != (guest.Why{}) {
		code = why.Status()
	}
	return &NotStartedError{Msg: m.notStartedMsg(id, why, argv[0], cwd, ns.Text), ExitCode: code}
}

// look asks the helper of a sandbox why a program cannot start, with the
// PATH that the program gets.
func (m *Manager) look(ctx context.Context, id, program, dir string, env map[string]string) (guest.Why, error) {
	// Without a PATH of the request, the helper takes the PATH of the
	// sandbox, which it runs with.
	h, err := m.simple(ctx, id, guest.FSSpec{Op: "look", Path: program, Dir: dir, Search: env["PATH"]})
	if err != nil {
		return guest.Why{}, err
	}
	if h.Why == nil {
		return guest.Why{}, errors.New("the helper did not look")
	}
	return *h.Why, nil
}

// isDir reports whether the sandbox has a directory at path. A sandbox that
// cannot be asked is taken to have it: the caller then says that the program
// is missing, as the engine did.
func (m *Manager) isDir(ctx context.Context, id, path string) bool {
	e, err := m.Stat(ctx, id, path)
	var fsErr *FSError
	if errors.As(err, &fsErr) && (fsErr.Code == guest.CodeNotFound || fsErr.Code == guest.CodeNotDir) {
		return false
	}
	return err != nil || e.Type == "dir"
}

// commandFailed is the error of a command that the helper could not start,
// in the same words. A helper of an earlier build gives its own words.
func (m *Manager) commandFailed(id string, spec guest.RunSpec, exit *guest.Exit) string {
	if exit.Why == nil {
		return exit.Error
	}
	program := ""
	if len(spec.Argv) > 0 {
		program = spec.Argv[0]
	}
	return m.notStartedMsg(id, *exit.Why, program, spec.Cwd, exit.Error)
}

// helperNotStarted is the error of a helper that the engine said it could
// not start.
func (m *Manager) helperNotStarted(id, words string) error {
	m.cfg.Log.Info("the helper could not be started in a sandbox", "id", id, "engine", words)
	return &NotStartedError{Msg: m.notStartedMsg(id, guest.Why{}, "", "", words), ExitCode: 126}
}

// helperEnded is the error of a helper that the engine started and that
// ended before its first frame or answer, saying why on its error output:
// in the process isolation mode a sandbox at its limit of processes starts
// the helper, and gives it no thread.
func (m *Manager) helperEnded(id, said string) error {
	m.cfg.Log.Info("the helper of a sandbox ended before it answered", "id", id, "helper", said)
	if aboutProcesses(said) {
		return &NotStartedError{Msg: m.couldNotStart("a process", "The helper said:", said), ExitCode: 126}
	}
	return &NotStartedError{Msg: "the helper of the sandbox ended before it started the command. It said: " + sandboxWords(said), ExitCode: 126}
}

// errNotAFrame is a stream of the helper that starts with something that
// cannot be a frame or an answer of it, where the engine did not say that
// the helper did not start: the helper was replaced, or another engine
// wrote words that this one does not know. What it wrote stays out of the
// message.
var errNotAFrame = errors.New("the helper of the sandbox answered with something that is not one of its frames; something in the sandbox may have replaced it")

// helperErr is the error of an engine that could not start the helper.
func (m *Manager) helperErr(id string, err error) error {
	if ns := (*engine.NotStarted)(nil); errors.As(err, &ns) {
		return m.helperNotStarted(id, ns.Text)
	}
	return err
}

// firstLine is the first line of what a helper wrote on its error output
// before it ended: the reason, where a crash of its runtime follows it with
// a trace that no person needs.
func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(line)
}
