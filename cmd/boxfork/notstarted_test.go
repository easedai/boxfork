package main

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"

	"boxfork/internal/engine"
)

// helperSays is the stream of a session whose program cannot start, as an
// engine gives it: one sentence of boxfork on the error output, and the
// status of a shell. The launcher of the process isolation mode and the
// session command on Kubernetes give that; on Docker the daemon gives it
// after the look of the helper.
func helperSays(sentence string, code int, tty bool) *engine.ExecStream {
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
		Stdin:    io.Discard,
		Stderr:   func() string { return "" },
		Wait:     func(context.Context) (int, error) { return code, nil },
		EndInput: func() error { return nil },
		Closer:   io.NopCloser(nil),
	}
	if tty {
		s.Stdout = readerFunc(take)
		s.Resize = func(context.Context, uint16, uint16) error { return nil }
	} else {
		s.Next = func(p []byte) (int, bool, error) { n, err := take(p); return n, true, err }
	}
	return s
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// A program that cannot start is one error, the same for a session, a run
// and a command: the sentence of the helper on the standard error output,
// and the status that a shell gives, 127 for a program that is not there
// and 126 for one that cannot be executed. A session opens and carries it;
// a command gives the exit_code of the API as its status.
func TestAProgramThatIsNotInTheSandboxIsAnErrorOfBoxfork(t *testing.T) {
	c := newCLI(t)
	sb := c.ok("create", "--image", "ubuntu:24.04")
	const sentence = "boxfork: the program \"not-installed-make\" is not in the sandbox: no directory of the PATH of the sandbox holds it; install it in the sandbox, or give its full path\n"
	c.d.Engine.SetTTYHook(func(_ string, spec engine.ExecSpec, cols, _ uint16) *engine.ExecStream {
		if len(spec.Argv) == 0 || !strings.HasPrefix(spec.Argv[0], "not-installed") {
			return nil
		}
		return helperSays(sentence, 127, cols != 0)
	})
	for _, tc := range []struct {
		args   []string
		status int
		want   string
	}{
		{[]string{"shell", "--no-tty", sb, "--", "not-installed-make"}, 127, sentence},
		{[]string{"exec", sb, "no-such-program-of-boxfork", "arg"}, 127, `boxfork: the command could not be started: the program "no-such-program-of-boxfork" is not in the sandbox: no directory of the PATH of the sandbox holds it; install it in the sandbox, or give its full path`},
		{[]string{"exec", "--cwd", "/no/such/directory/of/boxfork", sb, "ls"}, 126, `boxfork: the command could not be started: the directory "/no/such/directory/of/boxfork" is not in the sandbox`},
	} {
		o := c.run(tc.args...)
		if o.status != tc.status || !strings.HasPrefix(o.stderr, tc.want) || o.stdout != "" {
			t.Errorf("boxfork %s: status %d\nstdout: %q\nstderr: %q\nwant status %d and %q", strings.Join(tc.args, " "), o.status, o.stdout, o.stderr, tc.status, tc.want)
		}
		if strings.Contains(o.stderr, "OCI") || strings.Contains(o.stderr, "fork/exec") || strings.Contains(o.stderr, `\"`) {
			t.Errorf("boxfork %s: %q", strings.Join(tc.args, " "), o.stderr)
		}
	}
	// The sandbox is still there for a program that it has.
	c.ok("exec", sb, "true")
}

// A run whose program could not start ends with the status of its program,
// as any run whose program failed: the sandbox is kept, as without --rm,
// and nothing says that the program never started.
func TestARunWhoseProgramIsNotInTheSandboxEndsAsAnyFailingProgram(t *testing.T) {
	c := newCLI(t)
	const sentence = "boxfork: the program \"not-installed-prog\" is not in the sandbox: no directory of the PATH of the sandbox holds it; install it in the sandbox, or give its full path\n"
	c.d.Engine.SetTTYHook(func(_ string, spec engine.ExecSpec, cols, _ uint16) *engine.ExecStream {
		if len(spec.Argv) == 0 || !strings.HasPrefix(spec.Argv[0], "not-installed") {
			return nil
		}
		return helperSays(sentence, 127, cols != 0)
	})
	o := c.run("run", "--no-copy", "--no-tty", "--image", "python:3.12", "--", "not-installed-prog")
	if o.status != 127 || !strings.Contains(o.stderr, sentence) || strings.Contains(o.stderr, "never started") || strings.Contains(o.stderr, "refused") {
		t.Fatalf("status %d\nstderr: %s", o.status, o.stderr)
	}
	if left := c.d.Manager.List(); len(left) != 1 {
		t.Errorf("the run left %d sandboxes, want its own: %+v", len(left), left)
	}
}
