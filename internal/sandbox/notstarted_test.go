package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// What Docker writes where the output of an exec goes, when it cannot start
// the process: the words that a sandbox at its limit of processes gave on a
// plain container. A reader of frames read "CI r" of them as a length.
const engineWords = "OCI runtime exec failed: exec failed: unable to start container process: procReady not received\r\n"

// Every stream of the helper (a command over the kept connection or over a
// connection of its own, a streamed command, a file call) whose engine says
// that it could not start the helper says that the sandbox could not start
// a process, with the engine's words marked, and never gives a frame size.
func TestAStreamThatCarriesTheWordsOfTheEngineSaysTheSandboxCouldNotStartAProcess(t *testing.T) {
	ctx := context.Background()
	check := func(t *testing.T, what string, err error) {
		t.Helper()
		var ns *NotStartedError
		if !errors.As(err, &ns) {
			t.Fatalf("%s: %v (%T), want a NotStartedError", what, err, err)
		}
		if !strings.HasPrefix(ns.Msg, "the sandbox could not start a process: it is at its limit of processes (4096). ") || !strings.HasSuffix(ns.Msg, `The engine or the sandbox said: "procReady not received"`) || strings.Contains(ns.Msg, "frame") || strings.Contains(ns.Msg, "OCI runtime") {
			t.Fatalf("%s: %q", what, ns.Msg)
		}
	}
	for _, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		sb := mustCreate(t, e.m, CreateRequest{})
		e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream { return fakeHelper(notStartedReader{}) }
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo hi"}, nil, 1<<20)
		check(t, "a command, connection kept: "+map[bool]string{true: "yes", false: "no"}[idle == 0], err)
	}

	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream { return fakeHelper(notStartedReader{}) }
	p, err := e.m.Exec(ctx, sb.ID, guest.RunSpec{Cmd: "echo hi"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.Next()
	p.Close()
	check(t, "a streamed command", err)
	_, err = e.m.Stat(ctx, sb.ID, "/etc/hostname")
	check(t, "a file call", err)
	_, _, err = e.m.ReadFile(ctx, sb.ID, "/etc/hostname", "")
	check(t, "a read of a file", err)

	// A helper that answers is still read as one: the first check takes
	// nothing of its frames.
	e.eng.ExecHook = nil
	res, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo hi"}, nil, 1<<20)
	if err != nil || res.Stdout != "hi\n" {
		t.Fatalf("a command after the engine is back: %+v, %v", res, err)
	}
}

// A command whose program, or whose directory, is not in the sandbox says
// which, in the same words over each connection.
func TestACommandThatCannotStartSaysWhatIsNotInTheSandbox(t *testing.T) {
	for _, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		sb := mustCreate(t, e.m, CreateRequest{Image: "ubuntu:24.04"})
		for _, tc := range []struct {
			spec guest.RunSpec
			want string
		}{
			{guest.RunSpec{Argv: []string{"no-such-program-here", "x"}}, `the program "no-such-program-here" is not in the sandbox: the image ubuntu:24.04 does not have it`},
			{guest.RunSpec{Argv: []string{"/no/such/program"}}, `the program "/no/such/program" is not in the sandbox`},
			{guest.RunSpec{Cmd: "ls", Cwd: "/no/such/dir"}, `the directory "/no/such/dir" is not in the sandbox`},
			{guest.RunSpec{Argv: []string{"ls"}, Cwd: "/no/such/dir"}, `the directory "/no/such/dir" is not in the sandbox`},
		} {
			res, err := e.m.Run(context.Background(), sb.ID, tc.spec, nil, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(res.Error, tc.want) || res.ExitCode != 127 {
				t.Errorf("kept %v, %+v: error %q, exit %d; want %q and 127", idle == 0, tc.spec, res.Error, res.ExitCode, tc.want)
			}
			if strings.Contains(res.Error, "fork/exec") {
				t.Errorf("kept %v, %+v: %q names the start of a process", idle == 0, tc.spec, res.Error)
			}
		}
	}
}

// The program of a session that the engine could not start is an error of
// the session, which says what is not in the sandbox.
func TestASessionWhoseProgramCannotStartSaysWhatIsNotInTheSandbox(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{Image: "ubuntu:24.04"})
	for _, tc := range []struct {
		req  ShellRequest
		want string
	}{
		{ShellRequest{Argv: []string{"not-installed-make"}}, `the program "not-installed-make" is not in the sandbox: the image ubuntu:24.04`},
		{ShellRequest{Argv: []string{"not-installed-make"}, Terminal: true}, `the program "not-installed-make" is not in the sandbox`},
		{ShellRequest{Argv: []string{"sh"}, Cwd: "/not-there/dir"}, `the directory "/not-there/dir" is not in the sandbox`},
	} {
		sh, err := e.m.Shell(context.Background(), sb.ID, tc.req)
		if err == nil {
			sh.Close()
			t.Fatalf("%+v: the session opened", tc.req)
		}
		var ns *NotStartedError
		if !errors.As(err, &ns) || !strings.HasPrefix(ns.Msg, tc.want) || strings.Contains(ns.Msg, "OCI") {
			t.Errorf("%+v: %v (%T), want %q", tc.req, err, err, tc.want)
		}
	}
	// What did not start holds no place of the sandbox's sessions.
	sh, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{})
	if err != nil {
		t.Fatalf("a session after the refusals: %v", err)
	}
	sh.Close()
}

// A port bridge whose helper the engine could not start says so.
func TestABridgeWhoseHelperCannotStartSaysTheSandboxCouldNotStartAProcess(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.SetFail("ExecPipes", &engine.NotStarted{Text: engineWords, Code: 126})
	_, err := e.m.Bridge(context.Background(), sb.ID, 8080)
	var ns *NotStartedError
	if !errors.As(err, &ns) || !strings.Contains(ns.Msg, `could not start a process: it is at its limit of processes (4096). `) || !strings.Contains(ns.Msg, `"procReady not received"`) {
		t.Fatalf("%v (%T)", err, err)
	}
}

// A helper that the engine started and that ended before its first frame,
// saying why on its error output, is a process that the sandbox could not
// start: in the process isolation mode a sandbox at its limit of processes
// gives the helper no thread, and its runtime ends with a trace.
func TestAHelperThatEndsBeforeItsFirstFrameSaysTheSandboxCouldNotStartAProcess(t *testing.T) {
	const crash = "runtime: failed to create new OS thread (have 2 already; errno=11)\nruntime: may need to increase max user processes (ulimit -u)\nfatal error: newosproc\n\nruntime stack:\nruntime.throw(...)"
	e := setup(t, 0, func(c *Config) { c.ConnectionIdle = -1 })
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		s := fakeHelper(strings.NewReader(""))
		s.Stderr = func() string { return crash }
		return s
	}
	for what, call := range map[string]func() error{
		"a command": func() error {
			_, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20)
			return err
		},
		"a file call": func() error { _, err := e.m.Stat(context.Background(), sb.ID, "/etc/hostname"); return err },
	} {
		err := call()
		var ns *NotStartedError
		if !errors.As(err, &ns) || !strings.HasPrefix(ns.Msg, "the sandbox could not start a process: it is at its limit of processes (4096). End some of its processes") || !strings.HasSuffix(ns.Msg, `The helper said: "runtime: failed to create new OS thread (have 2 already; errno=11)"`) || strings.Contains(ns.Msg, "runtime stack") {
			t.Errorf("%s: %v (%T)", what, err, err)
		}
	}
}

// A program that the launcher did not start for another reason than a
// missing file says that reason, and does not say that the program or a
// limit is the cause.
func TestASessionRefusedForAnotherReasonSaysThatReason(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.SetFail("ExecTTY", &engine.NotStarted{Text: "entering /x to start in it: permission denied", Code: 126, Why: &guest.Why{}})
	_, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{Argv: []string{"pwd"}, Cwd: "/x"})
	var ns *NotStartedError
	if !errors.As(err, &ns) || ns.Msg != `the sandbox could not start the program "pwd". The engine or the sandbox said: "entering /x to start in it: permission denied"` || ns.ExitCode != 126 {
		t.Fatalf("%v (%T)", err, err)
	}
}

// notStartedReader is the stream of a helper whose engine says, at the first
// read, that it could not start it, as the Docker driver does.
type notStartedReader struct{}

func (notStartedReader) Read([]byte) (int, error) {
	return 0, &engine.NotStarted{Text: strings.TrimSpace(engineWords), Code: 126}
}

// Words that only an engine writes, from a helper whose engine did not say
// that it could not start it, are not taken for the engine's: the client
// gets no words of the sandbox in a message of the daemon, and no size of a
// frame.
func TestTheWordsOfAHelperThatTheEngineStartedAreNotShown(t *testing.T) {
	const forged = "OCI runtime exec failed: \u202ethis came from the sandbox\u009b"
	ctx := context.Background()
	for _, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		sb := mustCreate(t, e.m, CreateRequest{})
		e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream { return fakeHelper(strings.NewReader(forged)) }
		_, err := e.m.Run(ctx, sb.ID, guest.RunSpec{Cmd: "echo hi"}, nil, 1<<20)
		_, serr := e.m.Stat(ctx, sb.ID, "/etc/hostname")
		for what, err := range map[string]error{"a command": err, "a file call": serr} {
			if err == nil || strings.Contains(err.Error(), "came from the sandbox") || strings.Contains(err.Error(), "frame too large") {
				t.Errorf("%s, kept %v: %v", what, idle == 0, err)
			}
		}
	}
}

// Words of the sandbox's side in a message are cut short and have no
// character that acts on a terminal.
func TestWordsOfTheSandboxAreCutAndHaveNoControlCharacters(t *testing.T) {
	got := sandboxWords("a\u009b31mb\u202ec\u200bd\x1b[2Je\n\"f\"" + strings.Repeat("x", 500))
	for _, bad := range []string{"\u009b", "\u202e", "\u200b", "\x1b", "\n"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q holds %q", got, bad)
		}
	}
	if n := len([]rune(got)); n > maxSandboxWords+5 || !strings.HasSuffix(got, `..."`) || !strings.HasPrefix(got, `"a 31mbcd [2Je 'f'`) {
		t.Errorf("%q (%d characters)", got, n)
	}
}

// A program that is there and cannot start is not called missing: the
// message names the interpreter of a script, a directory that is a file,
// and a file that may not be executed. The hint of the limit of processes
// comes only with words about processes.
func TestACommandThatCannotStartSaysTheTrueCause(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "script")
	if err := os.WriteFile(script, []byte("#!/no/such/interpreter\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "plain")
	if err := os.WriteFile(plain, []byte("echo hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		sb := mustCreate(t, e.m, CreateRequest{})
		for _, tc := range []struct {
			spec guest.RunSpec
			want string
		}{
			{guest.RunSpec{Argv: []string{script}}, `is a script whose interpreter "/no/such/interpreter" is not in the sandbox`},
			{guest.RunSpec{Argv: []string{plain}}, "is in the sandbox, but it is not executable"},
			{guest.RunSpec{Cmd: "ls", Cwd: plain}, `"` + plain + `" is a file and not a directory`},
		} {
			res, err := e.m.Run(context.Background(), sb.ID, tc.spec, nil, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(res.Error, tc.want) || strings.Contains(res.Error, "not in the sandbox: ") || strings.Contains(res.Error, "limit of processes") {
				t.Errorf("kept %v, %+v: %q, want %q", idle == 0, tc.spec, res.Error, tc.want)
			}
		}
	}
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.SetFail("ExecTTY", &engine.NotStarted{Text: "OCI runtime exec failed: exec failed: unable to start container process: exec format error: unknown", Code: 126})
	_, err := e.m.Shell(context.Background(), sb.ID, ShellRequest{Argv: []string{"sh"}})
	if err == nil || strings.Contains(err.Error(), "limit of processes") {
		t.Errorf("an exec format error: %v, want no hint of the limit of processes", err)
	}
}
