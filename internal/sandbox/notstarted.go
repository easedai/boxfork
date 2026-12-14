package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// A program that could not be started is one error of the product. Docker
// with gVisor, a plain container, the process isolation mode and the helper
// of each sandbox each say it in words of their own, which name the runtime
// ("OCI runtime exec failed: ..."), a file that is not the one missing
// ("fork/exec /bin/bash: no such file or directory" for a directory that is
// not there), or nothing a person can act on. The client gets one of three
// messages instead, made here: the program is not in the sandbox, the
// directory is not in the sandbox, or the sandbox could not start a process,
// with the reason of the engine. The words of the engine go to the log.

// CodeNotStarted is the API's code of a NotStartedError.
const CodeNotStarted = "not_started"

// NotStartedError is a program, or a process of the helper, that the sandbox
// could not start: nothing of it ran.
type NotStartedError struct{ Msg string }

func (e *NotStartedError) Error() string { return e.Msg }

// notStartedMsg says why a program did not start. missing is what was not
// there (guest.MissingProgram, guest.MissingDir, or empty), and reason is the
// words of the engine or the helper for another failure. program is the
// program as the request named it, and dir the directory it asked for.
func (m *Manager) notStartedMsg(id, missing, program, dir, reason string) string {
	switch missing {
	case guest.MissingDir:
		return fmt.Sprintf("the directory %s is not in the sandbox; make it first, or start in a directory that the sandbox has", strconv.Quote(dir))
	case guest.MissingProgram:
		return fmt.Sprintf("the program %s is not in the sandbox: %s", strconv.Quote(program), m.programsOf(id))
	}
	what := "a process"
	if program != "" {
		what = "the program " + strconv.Quote(program)
	}
	msg := fmt.Sprintf("the sandbox could not start %s: %s", what, runtimeWords(reason))
	if !strings.Contains(strings.ToLower(reason), "permission denied") {
		// The words of the runtime seldom say it: Docker gave "procReady
		// not received" to a sandbox at that limit.
		msg += fmt.Sprintf(". One cause is a sandbox at its limit of processes (%d)", m.cfg.PidsLimit)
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
	for _, p := range []string{"OCI runtime exec failed:", "exec failed:", "unable to start container process:", "executing processes for container:"} {
		s = strings.TrimSpace(strings.TrimPrefix(s, p))
	}
	s = strings.TrimSuffix(s, ": unknown")
	if s == "" {
		return "the engine gave no reason"
	}
	return s
}

// startFailed turns an engine's NotStarted for the program of a session into
// the error of the client. The engine does not always know what was missing:
// Docker gives the same status to a program and to a directory that are not
// there. A directory that the request named is asked about first, as the
// runtime enters it before it looks for the program.
func (m *Manager) startFailed(ctx context.Context, id string, argv []string, cwd string, ns *engine.NotStarted) error {
	missing := ns.Missing
	if missing == "" && ns.Code == 127 {
		missing = guest.MissingProgram
		if cwd != "" && !m.isDir(ctx, id, cwd) {
			missing = guest.MissingDir
		}
	}
	m.cfg.Log.Info("a program could not be started in a sandbox", "id", id, "program", argv[0], "engine", ns.Text)
	return &NotStartedError{Msg: m.notStartedMsg(id, missing, argv[0], cwd, ns.Text)}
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
// in the same words.
func (m *Manager) commandFailed(id string, spec guest.RunSpec, exit *guest.Exit) string {
	if exit.Missing == "" {
		return exit.Error
	}
	program := ""
	if len(spec.Argv) > 0 {
		program = spec.Argv[0]
	}
	return m.notStartedMsg(id, exit.Missing, program, spec.Cwd, exit.Error)
}

// helperNotStarted is the error of a stream of the helper that carried the
// words of the engine in place of the helper's frames or answer.
func (m *Manager) helperNotStarted(id, words string) error {
	m.cfg.Log.Info("the helper could not be started in a sandbox", "id", id, "engine", words)
	return &NotStartedError{Msg: m.notStartedMsg(id, "", "", "", words)}
}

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
