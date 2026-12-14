package sandbox

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"boxfork/internal/engine"
	"boxfork/internal/engine/enginetest"
	"boxfork/internal/guest"
)

// started records the program and the mark of each session that the engine
// starts.
type started struct {
	mu    sync.Mutex
	argvs [][]string
	marks []string
}

func (s *started) hook(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.argvs = append(s.argvs, spec.Argv)
	for _, kv := range spec.Env {
		if strings.HasPrefix(kv, SessionEnv+"=") {
			s.marks = append(s.marks, strings.TrimPrefix(kv, SessionEnv+"="))
		}
	}
	return nil
}

func (s *started) last(t *testing.T) (argv []string, mark string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.argvs) == 0 || len(s.marks) != len(s.argvs) {
		t.Fatalf("the engine started %v with the marks %v", s.argvs, s.marks)
	}
	return s.argvs[len(s.argvs)-1], s.marks[len(s.marks)-1]
}

// On an engine that does not keep the rules of a terminal, as Docker does
// not, the program of a session on a terminal runs under the leader of its
// terminal, the helper's term command, and its mark says that it is on a
// terminal: the hangup then goes to that leader alone (decision 45).
func TestATerminalSessionRunsUnderTheLeaderOfItsTerminal(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var s started
	e.eng.TTYHook = s.hook
	session(t, e.m, sb.ID, ShellRequest{Terminal: true, Argv: []string{"/bin/sh", "-i"}})
	argv, mark := s.last(t)
	if got, want := strings.Join(argv, " "), guest.Path+" term -- /bin/sh -i"; got != want {
		t.Fatalf("the engine started %q, want %q", got, want)
	}
	if !strings.HasPrefix(mark, guest.TermMark) {
		t.Fatalf("the mark of a session on a terminal is %q; it must start with %q", mark, guest.TermMark)
	}
}

// A session without a terminal has no terminal to lead: its program runs as
// it is, and its mark sends the hangup to each of its processes.
func TestASessionWithoutATerminalRunsItsProgramItself(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var s started
	e.eng.TTYHook = s.hook
	session(t, e.m, sb.ID, ShellRequest{Argv: []string{"/bin/sh"}})
	argv, mark := s.last(t)
	if strings.Join(argv, " ") != "/bin/sh" {
		t.Fatalf("the engine started %v, want [/bin/sh]", argv)
	}
	if strings.HasPrefix(mark, guest.TermMark) {
		t.Fatalf("the mark of a session without a terminal is %q, the mark of a terminal", mark)
	}
}

// A sandbox whose helper is of a build before the term command runs the
// program of a terminal itself, as before: that helper sends the hangup to
// each process of the session. The helper is asked once for its container.
func TestATerminalSessionWithAnEarlierHelperRunsItsProgramItself(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var mu sync.Mutex
	asked := 0
	e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
		if len(spec.Argv) == 2 && spec.Argv[1] == "version" {
			mu.Lock()
			asked++
			mu.Unlock()
			return &engine.ExecStream{
				// Build 9, the last before the term command.
				Stdin: io.Discard, Stdout: strings.NewReader("9\n"),
				Stderr: func() string { return "" },
				Closer: io.NopCloser(nil),
			}
		}
		return nil
	}
	var s started
	e.eng.TTYHook = s.hook
	for i := 0; i < 2; i++ {
		sh, _ := session(t, e.m, sb.ID, ShellRequest{Terminal: true, Argv: []string{"/bin/bash"}})
		sh.Close()
	}
	argv, _ := s.last(t)
	if strings.Join(argv, " ") != "/bin/bash" {
		t.Fatalf("the engine started %v in a sandbox of build 8, want [/bin/bash]", argv)
	}
	mu.Lock()
	defer mu.Unlock()
	if asked != 1 {
		t.Fatalf("the helper was asked for its build %d times for two sessions, want once", asked)
	}
}

// A helper that does not say its build gets no session on a terminal: the
// hangup of the session would go to a leader that is not there.
func TestATerminalSessionWhoseHelperDoesNotAnswerIsRefused(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.BeforeExec = func(_ context.Context, spec engine.ExecSpec) error {
		if len(spec.Argv) == 2 && spec.Argv[1] == "version" {
			return errors.New("the helper is gone")
		}
		return nil
	}
	if _, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{Terminal: true}); err == nil {
		t.Fatal("a session on a terminal opened although the helper did not say its build")
	}
	if n := e.eng.TTYs(); n != 0 {
		t.Fatalf("the engine started %d programs, want none", n)
	}
}

// keepsRules is an engine that keeps the rules of a terminal itself, as the
// process isolation mode and Kubernetes do.
type keepsRules struct{ *enginetest.Fake }

func (keepsRules) KeepsTerminalRules() {}

// Such an engine runs the program of a terminal as it is: a leader of the
// helper there would be a second one.
func TestATerminalSessionOnAnEngineThatKeepsTheRulesRunsItsProgramItself(t *testing.T) {
	var fake *enginetest.Fake
	e := setup(t, 0, func(c *Config) {
		fake = c.Engine.(*enginetest.Fake)
		c.Engine = keepsRules{fake}
	})
	sb := mustCreate(t, e.m, CreateRequest{})
	var s started
	fake.TTYHook = s.hook
	session(t, e.m, sb.ID, ShellRequest{Terminal: true, Argv: []string{"/bin/sh", "-i"}})
	argv, mark := s.last(t)
	if strings.Join(argv, " ") != "/bin/sh -i" {
		t.Fatalf("the engine started %v, want [/bin/sh -i]", argv)
	}
	if !strings.HasPrefix(mark, guest.TermMark) {
		t.Fatalf("the mark of a session on a terminal is %q; it must start with %q", mark, guest.TermMark)
	}
}
