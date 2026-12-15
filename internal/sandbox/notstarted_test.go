package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"boxfork/internal/engine"
	"boxfork/internal/guest"
)

// What Docker writes where the output of an exec goes, when it cannot start
// the process: the words that a sandbox at its limit of processes gave on a
// plain container. A reader of frames read "CI r" of them as a length.
const engineWords = "OCI runtime exec failed: exec failed: unable to start container process: procReady not received\r\n"

// notStartedSaid checks the error of a helper that the sandbox could not
// start, where the engine does not say that the sandbox is at its limit of
// processes: the words follow, and no limit and no flag is named, and no
// size of a frame.
func notStartedSaid(t *testing.T, what string, err error, words string) {
	t.Helper()
	var ns *NotStartedError
	if !errors.As(err, &ns) {
		t.Fatalf("%s: %v (%T), want a NotStartedError", what, err, err)
	}
	want := `the engine could not start a process in the sandbox, so nothing ran. The engine or the sandbox said: "` + words + `". The machine or the container that runs the daemon can be at a limit of its own`
	if ns.Msg != want {
		t.Fatalf("%s: %q\nwant %q", what, ns.Msg, want)
	}
}

// limitSaid checks the error of a helper that a sandbox at its limit of
// processes could not start: the engine says so, and the sentence names
// the count and the limit.
func limitSaid(t *testing.T, what string, err error, words string) {
	t.Helper()
	var ns *NotStartedError
	if !errors.As(err, &ns) {
		t.Fatalf("%s: %v (%T), want a NotStartedError", what, err, err)
	}
	want := `the sandbox could not start a process: it is at its limit of processes: it has 253, and its limit is 256. End some of its processes, or start the daemon with a higher --pids-limit. The engine or the sandbox said: "` + words + `"`
	if ns.Msg != want {
		t.Fatalf("%s: %q\nwant %q", what, ns.Msg, want)
	}
}

// calls are the calls of a client that start the helper: a command over the
// kept connection and over a connection of its own, a streamed command, and
// the file calls.
func helperCalls(e *env, id string) map[string]func() error {
	ctx := context.Background()
	return map[string]func() error{
		"a command": func() error {
			_, err := e.m.Run(ctx, id, guest.RunSpec{Cmd: "echo hi"}, nil, 1<<20)
			return err
		},
		"a streamed command": func() error {
			p, err := e.m.Exec(ctx, id, guest.RunSpec{Cmd: "echo hi"})
			if err != nil {
				return err
			}
			defer p.Close()
			_, err = p.Next()
			return err
		},
		"a file call":       func() error { _, err := e.m.Stat(ctx, id, "/etc/hostname"); return err },
		"a read of a file":  func() error { _, _, err := e.m.ReadFile(ctx, id, "/etc/hostname", ""); return err },
		"a write of a file": func() error { _, err := e.m.WriteFile(ctx, id, "/tmp/x", 0o644, strings.NewReader("x")); return err },
	}
}

// A stream of the helper that carries the words of an engine in place of
// its first frame, and then ends, is a helper that the sandbox could not
// start: each call says so, with the words of the engine, and never gives a
// size of a frame.
func TestAStreamThatEndsBeforeItsFirstFrameIsAHelperThatDidNotStart(t *testing.T) {
	for _, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		sb := mustCreate(t, e.m, CreateRequest{})
		e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream { return fakeHelper(strings.NewReader(engineWords)) }
		for what, call := range helperCalls(e, sb.ID) {
			notStartedSaid(t, fmt.Sprintf("%s, kept %v", what, idle == 0), call(), "procReady not received")
		}
		// A helper that answers is still read as one.
		e.eng.ExecHook = nil
		res, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "echo hi"}, nil, 1<<20)
		if err != nil || res.Stdout != "hi\n" {
			t.Fatalf("a command after the engine is back: %+v, %v", res, err)
		}
	}
}

// errReader gives an error at its first read, as the reader of an engine
// whose stream failed does.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// The error of the first read of a stream reaches the client: it is the
// one word of the engine on why the helper did not start.
func TestTheErrorOfTheFirstReadIsCarried(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.ConnectionIdle = -1 })
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		return fakeHelper(errReader{errors.New("fork: resource temporarily unavailable")})
	}
	for what, call := range helperCalls(e, sb.ID) {
		notStartedSaid(t, what, call(), "fork: resource temporarily unavailable")
	}
}

// A helper that the engine started and that ended before its first frame,
// saying why on its error output, is a helper that the sandbox could not
// start: in the process isolation mode a sandbox at its limit of processes
// gives the helper no thread, and its runtime ends with a trace. The first
// line is what is said, and no answer holds the trace.
func TestAHelperThatEndsBeforeItsFirstFrameSaysWhatItSaid(t *testing.T) {
	const crash = "runtime: failed to create new OS thread (have 2 already; errno=11)\nruntime: may need to increase max user processes (ulimit -u)\nfatal error: newosproc\n\nruntime stack:\nruntime.throw(...)\ngoroutine 1 [running]:"
	e := setup(t, 0, func(c *Config) { c.ConnectionIdle = -1 })
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		s := fakeHelper(strings.NewReader(""))
		s.Stderr = func() string { return crash }
		return s
	}
	for what, call := range helperCalls(e, sb.ID) {
		err := call()
		notStartedSaid(t, what, err, "runtime: failed to create new OS thread (have 2 already; errno=11)")
		if strings.Contains(err.Error(), "goroutine") || strings.Contains(err.Error(), "fatal error") {
			t.Errorf("%s: %q holds the trace of the runtime", what, err)
		}
	}
}

// The limit of processes is named as the cause only where the engine says
// that the sandbox is at it. Words of the engine about processes or memory
// name no limit for a sandbox with a few processes: the machine or the
// container of the daemon can be at a limit of its own.
func TestTheLimitIsNamedOnlyWhereTheEngineSaysTheSandboxIsAtIt(t *testing.T) {
	for _, words := range []string{"OCI runtime exec failed: exec failed: out of memory", "fork/exec /.boxfork/guest: resource temporarily unavailable"} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = -1 })
		sb := mustCreate(t, e.m, CreateRequest{})
		e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream { return fakeHelper(strings.NewReader(words)) }
		said := runtimeWords(words)
		e.eng.PidsOf = func(string) (int, int, error) { return 3, 256, nil }
		for what, call := range helperCalls(e, sb.ID) {
			notStartedSaid(t, what+", 3 of 256", call(), said)
		}
		e.eng.PidsOf = func(string) (int, int, error) { return 253, 256, nil }
		for what, call := range helperCalls(e, sb.ID) {
			limitSaid(t, what+", 253 of 256", call(), said)
		}
	}
}

// A command whose helper started and sent its first frame did start: a
// stream that ends after it is a lost connection, and not a helper that
// did not start.
func TestAStreamThatEndsAfterItsFirstFrameIsNoHelperThatDidNotStart(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.ConnectionIdle = -1 })
	sb := mustCreate(t, e.m, CreateRequest{})
	var started bytes.Buffer
	guest.WriteFrame(&started, guest.FrameStarted, []byte(`{"pid":7}`))
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		s := fakeHelper(bytes.NewReader(started.Bytes()))
		s.Stderr = func() string { return "OCI runtime exec failed: x" }
		return s
	}
	_, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20)
	var ns *NotStartedError
	if err == nil || errors.As(err, &ns) || !strings.HasPrefix(err.Error(), "the command's connection to the sandbox was lost") {
		t.Fatalf("%v (%T)", err, err)
	}
}

// A port bridge whose helper the engine could not start says so.
func TestABridgeWhoseHelperCannotStartSaysTheSandboxCouldNotStartAProcess(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.SetFail("ExecPipes", &engine.NotStarted{Text: engineWords})
	e.eng.PidsOf = func(string) (int, int, error) { return 253, 256, nil }
	_, err := e.m.Bridge(context.Background(), sb.ID, 8080)
	limitSaid(t, "a bridge", err, "procReady not received")
}

// A session is not refused for a fault of its program, and the daemon does
// not look at what a program writes. On an engine that starts the program
// of a session itself, the helper looks first: a fault that it finds is
// the whole session, the sentence on the error output and the status of a
// shell, and the engine starts nothing. With no fault, or where the look
// cannot run, the engine starts the program as it would.
func TestASessionLooksFirstOnAnEngineThatStartsTheProgramItself(t *testing.T) {
	e := setup(t, 0, nil)
	e.eng.DirectStart = true
	sb := mustCreate(t, e.m, CreateRequest{})
	var started []engine.ExecSpec
	e.eng.SetTTYHook(func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		started = append(started, spec)
		return nil
	})
	read := func(sh *Shell) string {
		var out []byte
		buf := make([]byte, 512)
		for {
			n, _, err := sh.Next(buf)
			out = append(out, buf[:n]...)
			if err != nil {
				return string(out)
			}
		}
	}
	missing := "no-such-program-of-boxfork"
	dir := t.TempDir()
	for _, tc := range []struct {
		req  ShellRequest
		code int
		says string
	}{
		{ShellRequest{Argv: []string{missing}}, 127, `boxfork: the program "` + missing + `" is not in the sandbox: no directory of the PATH of the sandbox holds it; install it in the sandbox, or give its full path` + "\n"},
		{ShellRequest{Argv: []string{missing}, Terminal: true}, 127, `boxfork: the program "` + missing + `" is not in the sandbox: no directory of the PATH of the sandbox holds it; install it in the sandbox, or give its full path` + "\r\n"},
		{ShellRequest{Argv: []string{"sh"}, Cwd: filepath.Join(dir, "none")}, 126, `boxfork: the directory "` + filepath.Join(dir, "none") + `" is not in the sandbox; make it first, or start in a directory that the sandbox has` + "\n"},
		{ShellRequest{Argv: []string{dir}}, 126, `boxfork: "` + dir + `" is a directory and not a program` + "\n"},
	} {
		sh, err := e.m.Shell(context.Background(), sb.ID, tc.req)
		if err != nil {
			t.Fatalf("%+v: %v, want a session that opens", tc.req, err)
		}
		got := read(sh)
		code, werr := sh.Wait(context.Background())
		sh.Close()
		if got != tc.says || code != tc.code || werr != nil {
			t.Errorf("%+v: %q, status %d (%v)\nwant %q and %d", tc.req, got, code, werr, tc.says, tc.code)
		}
	}
	if len(started) != 0 {
		t.Fatalf("the engine started %+v for programs that cannot start", started)
	}
	// A program that the look finds no fault with starts as it would.
	session(t, e.m, sb.ID, ShellRequest{Argv: []string{"sh", "-c", "true"}, Cwd: dir})
	if len(started) != 1 || started[0].WorkingDir != dir || !slices.Equal(started[0].Argv, []string{"sh", "-c", "true"}) {
		t.Fatalf("the engine started %+v", started)
	}
	// Where the look cannot run, no fault is known: the helper did not
	// start, or it is of an earlier build, which refuses the op.
	for what, out := range map[string]string{
		"a helper that did not start":  engineWords,
		"a helper of an earlier build": `{"ok":false,"code":"invalid","message":"unknown op \"look\""}` + "\n",
	} {
		started = nil
		e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream { return fakeHelper(strings.NewReader(out)) }
		session(t, e.m, sb.ID, ShellRequest{Argv: []string{missing}})
		if len(started) != 1 || started[0].Argv[0] != missing {
			t.Errorf("%s: the engine started %+v, want the program", what, started)
		}
	}
}

// The words of a sandbox reach no client as they came: each path that puts
// words of the helper or of the engine into an error, an event or an answer
// takes out the characters that act on a terminal or turn text around, and
// cuts the words. The table is each such path, driven by a helper that
// something in the sandbox replaced.
func TestWordsOfTheSandboxAreClean(t *testing.T) {
	junk := "\x1b]0;PWNED\x07\x1b[31mred ‮evil​\u009b" + strings.Repeat("B", 1<<20)
	frame := func(typ byte, v any) []byte {
		p, _ := json.Marshal(v)
		var b bytes.Buffer
		guest.WriteFrame(&b, typ, p)
		return b.Bytes()
	}
	started := frame(guest.FrameStarted, guest.Started{PID: 7})
	type said struct {
		stdout []byte
		stderr string
	}
	for _, tc := range []struct {
		what string
		said said
		spec guest.RunSpec
		// file is a file call rather than a command.
		file bool
	}{
		{"the words in place of the first frame", said{[]byte(junk), ""}, guest.RunSpec{Cmd: "true"}, false},
		{"the error output of a helper that ended before its first frame", said{nil, junk}, guest.RunSpec{Cmd: "true"}, false},
		{"the error output of a helper that ended after its first frame", said{started, junk}, guest.RunSpec{Cmd: "true"}, false},
		{"the error of an exit frame", said{frame(guest.FrameExit, guest.Exit{ExitCode: 0, Error: junk}), ""}, guest.RunSpec{Argv: []string{"x"}}, false},
		{"the interpreter of an exit frame", said{frame(guest.FrameExit, guest.Exit{ExitCode: 126, Error: "x", Why: &guest.Why{Reason: guest.ReasonNoInterpreter, Interpreter: junk}}), ""}, guest.RunSpec{Argv: []string{"x"}}, false},
		{"the user of an exit frame", said{frame(guest.FrameExit, guest.Exit{ExitCode: 126, Error: "x", Why: &guest.Why{Reason: guest.ReasonDirDenied, User: junk}}), ""}, guest.RunSpec{Argv: []string{"x"}, Cwd: "/root"}, false},
		{"a reason of an exit frame that this build does not know", said{frame(guest.FrameExit, guest.Exit{ExitCode: 126, Error: junk, Why: &guest.Why{Reason: junk}}), ""}, guest.RunSpec{Argv: []string{"x"}}, false},
		{"the signal of an exit frame", said{frame(guest.FrameExit, guest.Exit{ExitCode: 137, Signal: junk}), ""}, guest.RunSpec{Cmd: "true"}, false},
		{"an exit frame that is not JSON", said{append(slices.Clone(started), []byte{guest.FrameExit, 0, 0, 0, 3, 0x1b, '[', '2'}...), ""}, guest.RunSpec{Cmd: "true"}, false},
		{"the words in place of a file answer", said{[]byte(junk), ""}, guest.RunSpec{}, true},
		{"the error output of a helper that ended before its file answer", said{nil, junk}, guest.RunSpec{}, true},
		{"the message of a file answer", said{[]byte(`{"ok":false,"code":"not_found","message":` + string(mustJSON(junk)) + "}\n"), ""}, guest.RunSpec{}, true},
	} {
		for _, idle := range []time.Duration{0, -1} {
			if tc.file && idle == 0 {
				continue
			}
			e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
			sb := mustCreate(t, e.m, CreateRequest{})
			e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
				if len(spec.Argv) > 1 && spec.Argv[1] == "serve" {
					// The kept connection: a helper that says hello and
					// then what the case says, for the command.
					return keptSaying(tc.said.stdout, tc.said.stderr)
				}
				s := fakeHelper(bytes.NewReader(tc.said.stdout))
				s.Stderr = func() string { return tc.said.stderr }
				return s
			}
			var texts []string
			var status []int
			if tc.file {
				_, err := e.m.Stat(context.Background(), sb.ID, "/etc/hostname")
				texts = append(texts, errText(err))
			} else {
				res, err := e.m.Run(context.Background(), sb.ID, tc.spec, nil, 1<<20)
				texts = append(texts, errText(err), res.Error, res.Signal)
				if err == nil && res.Error != "" {
					status = append(status, res.ExitCode)
				}
				if idle != 0 {
					p, err := e.m.Exec(context.Background(), sb.ID, tc.spec)
					if err == nil {
						for {
							ev, err := p.Next()
							if err != nil {
								texts = append(texts, errText(err))
								break
							}
							if ev.Exit != nil {
								texts = append(texts, ev.Exit.Error, ev.Exit.Signal)
								if ev.Exit.Error != "" {
									status = append(status, ev.Exit.ExitCode)
								}
							}
						}
						p.Close()
					}
				}
			}
			for _, text := range texts {
				if bad := unclean(text); bad != "" {
					t.Errorf("%s, kept %v: %s in %q", tc.what, idle == 0, bad, text[:min(len(text), 120)])
				}
			}
			for _, code := range status {
				if code == 0 {
					t.Errorf("%s, kept %v: an error with the status 0, which says success", tc.what, idle == 0)
				}
			}
		}
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// unclean says what keeps text from being clean: a control or a format
// character, or more than a message needs.
func unclean(text string) string {
	if len(text) > maxHelperSentence+200 {
		return fmt.Sprintf("%d bytes", len(text))
	}
	for _, r := range text {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) {
			return fmt.Sprintf("the character %U", r)
		}
	}
	return ""
}

// keptSaying is the helper of a kept connection that says hello and then,
// for the command that comes, what stdout holds as frames of `run` (each
// put in a frame of `serve` for that command), and then ends with stderr.
func keptSaying(stdout []byte, stderr string) *engine.ExecStream {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	var done atomic.Bool
	go func() {
		hello, _ := json.Marshal(guest.Hello{Version: guest.Version})
		guest.WriteMux(outW, guest.FrameHello, 0, hello)
		typ, id, _, err := guest.ReadMux(inR)
		if err == nil && typ == guest.FrameSpec {
			r := bytes.NewReader(stdout)
			for {
				ft, p, err := guest.ReadFrame(r)
				if err != nil {
					break
				}
				guest.WriteMux(outW, ft, id, p)
			}
		}
		done.Store(true)
		outW.Close()
	}()
	return &engine.ExecStream{
		Stdin:  inW,
		Stdout: outR,
		Stderr: func() string {
			if done.Load() {
				return stderr
			}
			return ""
		},
		Closer: closerFunc(func() error { inW.Close(); outR.Close(); return nil }),
	}
}

// A command whose program, or whose directory, is not in the sandbox says
// which, in the same words over each connection, with the status that a
// shell gives.
func TestACommandThatCannotStartSaysWhatIsNotInTheSandbox(t *testing.T) {
	for _, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		sb := mustCreate(t, e.m, CreateRequest{Image: "ubuntu:24.04"})
		for _, tc := range []struct {
			spec guest.RunSpec
			want string
			code int
		}{
			{guest.RunSpec{Argv: []string{"no-such-program-here", "x"}}, `the program "no-such-program-here" is not in the sandbox: no directory of the PATH of the sandbox holds it; install it in the sandbox, or give its full path`, 127},
			{guest.RunSpec{Argv: []string{"/no/such/program"}}, `the program "/no/such/program" is not in the sandbox`, 127},
			{guest.RunSpec{Cmd: "ls", Cwd: "/no/such/dir"}, `the directory "/no/such/dir" is not in the sandbox`, 126},
			{guest.RunSpec{Argv: []string{"ls"}, Cwd: "/no/such/dir"}, `the directory "/no/such/dir" is not in the sandbox`, 126},
		} {
			res, err := e.m.Run(context.Background(), sb.ID, tc.spec, nil, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(res.Error, tc.want) || res.ExitCode != tc.code {
				t.Errorf("kept %v, %+v: error %q, exit %d; want %q and %d", idle == 0, tc.spec, res.Error, res.ExitCode, tc.want, tc.code)
			}
			if strings.Contains(res.Error, "fork/exec") || strings.Contains(res.Error, "/no/such/program\" is not in the sandbox: ") {
				t.Errorf("kept %v, %+v: %q names the start of a process, or the PATH for a path", idle == 0, tc.spec, res.Error)
			}
		}
	}
}

// A program that is there and cannot start is not called missing: the
// message names the interpreter of a script (127, as a shell gives), a
// directory that is a file, a directory as the program, and a file that
// may not be executed (126). No limit of processes is named.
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
			code int
		}{
			{guest.RunSpec{Argv: []string{script}}, `is a script whose interpreter "/no/such/interpreter" is not in the sandbox`, 127},
			{guest.RunSpec{Argv: []string{plain}}, "is in the sandbox, but it is not executable", 126},
			{guest.RunSpec{Argv: []string{dir}}, `"` + dir + `" is a directory and not a program`, 126},
			{guest.RunSpec{Cmd: "ls", Cwd: plain}, `"` + plain + `" is a file and not a directory`, 126},
		} {
			res, err := e.m.Run(context.Background(), sb.ID, tc.spec, nil, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(res.Error, tc.want) || res.ExitCode != tc.code || strings.Contains(res.Error, "not in the sandbox: ") || strings.Contains(res.Error, "limit of processes") {
				t.Errorf("kept %v, %+v: %q (%d), want %q and %d", idle == 0, tc.spec, res.Error, res.ExitCode, tc.want, tc.code)
			}
		}
	}
}

// A message of the helper about a file keeps the path it names, which can
// be longer than the words of a failure: in the process isolation mode it
// names the folder of the sandbox.
func TestAMessageAboutAFileKeepsItsPath(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	msg := "/tmp/local.txt is outside the paths this sandbox may write: it writes only in its own folder, /" + strings.Repeat("d", 300) + "/e81c14987b168ebc6d5410173b13ac0d"
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		return fakeHelper(strings.NewReader(`{"ok":false,"code":"permission_denied","message":` + string(mustJSON(msg)) + "}\n"))
	}
	_, err := e.m.Stat(context.Background(), sb.ID, "/tmp/local.txt")
	var fe *FSError
	if !errors.As(err, &fe) || fe.Message != msg {
		t.Fatalf("%v (%T), want the whole message", err, err)
	}
}

// A port bridge whose first line is not an answer of the helper, and one
// whose helper ended with no answer, is a helper that the sandbox could not
// start, with what was said in its place.
func TestABridgeWithNoAnswerOfItsHelperIsAHelperThatDidNotStart(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	for _, tc := range []struct{ out, stderr, want string }{
		{"OCI runtime exec failed: /var/lib/docker/runtimes/runsc did not terminate successfully: exit status 128\r\n", "", `"/var/lib/docker/runtimes/runsc did not terminate successfully: exit status 128"`},
		{"", "Error: crun: resource temporarily unavailable", `said: "crun: resource temporarily unavailable"`},
	} {
		var closed atomic.Bool
		bridgeHook(e, func() *engine.ExecStream {
			// What the engine or the helper wrote, on the output and on
			// the error output, and then the end.
			said := []struct {
				b      string
				stderr bool
			}{{tc.out, false}, {tc.stderr, true}}
			return hostileStream(func(p []byte) (int, bool, error) {
				for len(said) > 0 && said[0].b == "" {
					said = said[1:]
				}
				if len(said) == 0 {
					return 0, false, io.EOF
				}
				next := said[0]
				said = said[1:]
				return copy(p, next.b), next.stderr, nil
			}, &closed)
		})
		_, err := e.m.Bridge(context.Background(), sb.ID, 8080)
		var ns *NotStartedError
		if !errors.As(err, &ns) || !strings.Contains(ns.Msg, tc.want) {
			t.Errorf("%q, %q: %v (%T), want a NotStartedError with %q", tc.out, tc.stderr, err, err, tc.want)
		}
	}
}

// A first answer or frame that is not one of the helper, though it starts
// as one, is a helper that did not start: the words of the sandbox in it
// are said, cleaned, and the answer is not a failure of the daemon.
func TestAFirstAnswerThatIsNotJSONIsAHelperThatDidNotStart(t *testing.T) {
	e := setup(t, 0, func(c *Config) { c.ConnectionIdle = -1 })
	sb := mustCreate(t, e.m, CreateRequest{})
	var badStart bytes.Buffer
	guest.WriteFrame(&badStart, guest.FrameStarted, []byte("{\"pid\":\x1b[31m"))
	for what, tc := range map[string]struct {
		out  []byte
		call func() error
	}{
		"a file call": {[]byte("{\"ok\":\"\x1b]0;x\"\n"), func() error { _, err := e.m.Stat(context.Background(), sb.ID, "/x"); return err }},
		"a command": {badStart.Bytes(), func() error {
			_, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Cmd: "true"}, nil, 1<<20)
			return err
		}},
	} {
		e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream { return fakeHelper(bytes.NewReader(tc.out)) }
		err := tc.call()
		var ns *NotStartedError
		if !errors.As(err, &ns) || unclean(ns.Msg) != "" {
			t.Errorf("%s: %v (%T), want a clean NotStartedError", what, err, err)
		}
	}
}

// A program that the kernel did not start for want of a process names the
// limit of processes of the sandbox where the engine says that the sandbox
// is at it, on each connection, and no limit where it is not.
func TestACommandRefusedForWantOfAProcessNamesTheLimitOnlyAtIt(t *testing.T) {
	var exit bytes.Buffer
	p, _ := json.Marshal(guest.Exit{ExitCode: 126, Error: `the program "true" could not be executed. The kernel said: "resource temporarily unavailable"`})
	guest.WriteFrame(&exit, guest.FrameExit, p)
	for _, idle := range []time.Duration{0, -1} {
		for _, count := range []int{3, 253} {
			e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
			e.eng.PidsOf = func(string) (int, int, error) { return count, 256, nil }
			sb := mustCreate(t, e.m, CreateRequest{})
			e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
				if len(spec.Argv) > 1 && spec.Argv[1] == "serve" {
					return keptSaying(exit.Bytes(), "")
				}
				return fakeHelper(bytes.NewReader(exit.Bytes()))
			}
			res, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Argv: []string{"true"}}, nil, 1<<20)
			want := `the program "true" could not be executed. The kernel said: "resource temporarily unavailable"`
			if count == 253 {
				want += ". The sandbox is at its limit of processes: it has 253, and its limit is 256. End some of its processes, or start the daemon with a higher --pids-limit"
			}
			if err != nil || res.ExitCode != 126 || res.Error != want {
				t.Errorf("kept %v, %d processes: %+v, %v\nwant %q", idle == 0, count, res, err, want)
			}
		}
	}
}

// A look that does not answer in its time, and a look whose cause this
// build cannot say, give no fault: the engine starts the program.
func TestALookThatSaysNothingUsableStartsTheProgram(t *testing.T) {
	e := setup(t, 0, nil)
	e.eng.DirectStart = true
	e.m.lookWait = 200 * time.Millisecond
	sb := mustCreate(t, e.m, CreateRequest{})
	var started []engine.ExecSpec
	e.eng.SetTTYHook(func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		started = append(started, spec)
		return nil
	})
	unknown := `{"ok":true,"why":{"reason":"a_cause_of_a_newer_build"}}` + "\n"
	for what, hang := range map[string]bool{"a look that hangs": true, "a cause this build cannot say": false} {
		started = nil
		e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
			if !hang {
				return fakeHelper(strings.NewReader(unknown))
			}
			// A helper that never answers: its stream ends only when the
			// daemon closes it.
			r, w := io.Pipe()
			s := fakeHelper(r)
			s.Closer = closerFunc(func() error { w.Close(); return nil })
			return s
		}
		begin := time.Now()
		session(t, e.m, sb.ID, ShellRequest{Argv: []string{"no-such-program-of-boxfork"}})
		if len(started) != 1 {
			t.Errorf("%s: the engine started %+v, want the program", what, started)
		}
		if took := time.Since(begin); took > 5*time.Second {
			t.Errorf("%s: the session took %v to open", what, took)
		}
	}
}
