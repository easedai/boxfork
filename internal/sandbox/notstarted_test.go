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

// limitSaid checks the error of a helper that a sandbox at its limit of
// processes could not start: the limit is the sentence, the words follow
// it, and no size of a frame is in it.
func limitSaid(t *testing.T, what string, err error, words string) {
	t.Helper()
	var ns *NotStartedError
	if !errors.As(err, &ns) {
		t.Fatalf("%s: %v (%T), want a NotStartedError", what, err, err)
	}
	if !strings.HasPrefix(ns.Msg, "the sandbox could not start a process: it is at its limit of processes (4096). End some of its processes") || !strings.HasSuffix(ns.Msg, `The engine or the sandbox said: "`+words+`"`) || strings.Contains(ns.Msg, "frame") {
		t.Fatalf("%s: %q", what, ns.Msg)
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
			limitSaid(t, fmt.Sprintf("%s, kept %v", what, idle == 0), call(), "procReady not received")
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
		limitSaid(t, what, call(), "fork: resource temporarily unavailable")
	}
}

// A helper that the engine started and that ended before its first frame,
// saying why on its error output, is a helper that the sandbox could not
// start: in the process isolation mode a sandbox at its limit of processes
// gives the helper no thread, and its runtime ends with a trace.
func TestAHelperThatEndsBeforeItsFirstFrameSaysWhatItSaid(t *testing.T) {
	const crash = "runtime: failed to create new OS thread (have 2 already; errno=11)\nruntime: may need to increase max user processes (ulimit -u)\nfatal error: newosproc\n\nruntime stack:\nruntime.throw(...)"
	e := setup(t, 0, func(c *Config) { c.ConnectionIdle = -1 })
	sb := mustCreate(t, e.m, CreateRequest{})
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		s := fakeHelper(strings.NewReader(""))
		s.Stderr = func() string { return crash }
		return s
	}
	for what, call := range helperCalls(e, sb.ID) {
		limitSaid(t, what, call(), "runtime: failed to create new OS thread (have 2 already; errno=11)")
	}
	// Words about another cause name no limit.
	e.eng.ExecHook = func(engine.ExecSpec) *engine.ExecStream {
		s := fakeHelper(strings.NewReader(""))
		s.Stderr = func() string { return "Error: crun: exec format error" }
		return s
	}
	err := helperCalls(e, sb.ID)["a command"]()
	var ns *NotStartedError
	if !errors.As(err, &ns) || ns.Msg != `the sandbox could not start the helper of boxfork, so nothing ran. The engine or the sandbox said: "crun: exec format error"` {
		t.Fatalf("%v (%T)", err, err)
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
	_, err := e.m.Bridge(context.Background(), sb.ID, 8080)
	limitSaid(t, "a bridge", err, "procReady not received")
}

// A session is not refused for a fault of its program, and the daemon does
// not look at what it writes: the program of a session of a sandbox of this
// build starts through the start command of the helper, which says why a
// program could not start. The program of a sandbox of an earlier build,
// whose helper has no such command, starts as before.
func TestASessionStartsThroughTheHelperOfASandboxOfThisBuild(t *testing.T) {
	e := setup(t, 0, nil)
	sb := mustCreate(t, e.m, CreateRequest{})
	var got []engine.ExecSpec
	e.eng.TTYHook = func(_ string, spec engine.ExecSpec, _, _ uint16) *engine.ExecStream {
		got = append(got, spec)
		return nil
	}
	req := ShellRequest{Argv: []string{"make", "all"}, Cwd: "/work"}
	for _, terminal := range []bool{false, true} {
		req.Terminal = terminal
		session(t, e.m, sb.ID, req)
	}
	want := []string{guest.Path, "start", "--cwd", "/work", "--", "make", "all"}
	if len(got) != 2 || !slices.Equal(got[0].Start, want) || !slices.Equal(got[1].Start, want) || !slices.Equal(got[0].Argv, req.Argv) {
		t.Fatalf("the sessions were started as %+v, want through %v", got, want)
	}

	// A sandbox that an earlier build started: its record has no helper.
	e.m.mu.Lock()
	e.m.boxes[sb.ID].Helper = ""
	e.m.mu.Unlock()
	got = nil
	session(t, e.m, sb.ID, req)
	if len(got) != 1 || got[0].Start != nil || got[0].WorkingDir != "/work" {
		t.Fatalf("a session of a sandbox of an earlier build was started as %+v", got)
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
	if len(text) > maxFileMessage+200 {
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
			{guest.RunSpec{Argv: []string{"no-such-program-here", "x"}}, `the program "no-such-program-here" is not in the sandbox: the image ubuntu:24.04 does not have it`, 127},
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
// message names the interpreter of a script, a directory that is a file,
// a directory as the program, and a file that may not be executed, each
// with 126. The hint of the limit of processes comes only with words about
// processes.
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
			{guest.RunSpec{Argv: []string{dir}}, `"` + dir + `" is a directory and not a program`},
			{guest.RunSpec{Cmd: "ls", Cwd: plain}, `"` + plain + `" is a file and not a directory`},
		} {
			res, err := e.m.Run(context.Background(), sb.ID, tc.spec, nil, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(res.Error, tc.want) || res.ExitCode != 126 || strings.Contains(res.Error, "not in the sandbox: ") || strings.Contains(res.Error, "limit of processes") {
				t.Errorf("kept %v, %+v: %q (%d), want %q and 126", idle == 0, tc.spec, res.Error, res.ExitCode, tc.want)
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
		{"", "Error: crun: resource temporarily unavailable", "it is at its limit of processes"},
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
// limit of processes of the sandbox, on each connection.
func TestACommandRefusedForWantOfAProcessNamesTheLimit(t *testing.T) {
	var exit bytes.Buffer
	p, _ := json.Marshal(guest.Exit{ExitCode: 126, Error: `the program "true" could not start: resource temporarily unavailable`})
	guest.WriteFrame(&exit, guest.FrameExit, p)
	for _, idle := range []time.Duration{0, -1} {
		e := setup(t, 0, func(c *Config) { c.ConnectionIdle = idle })
		sb := mustCreate(t, e.m, CreateRequest{})
		e.eng.ExecHook = func(spec engine.ExecSpec) *engine.ExecStream {
			if len(spec.Argv) > 1 && spec.Argv[1] == "serve" {
				return keptSaying(exit.Bytes(), "")
			}
			return fakeHelper(bytes.NewReader(exit.Bytes()))
		}
		res, err := e.m.Run(context.Background(), sb.ID, guest.RunSpec{Argv: []string{"true"}}, nil, 1<<20)
		if err != nil || res.ExitCode != 126 || !strings.HasPrefix(res.Error, `the program "true" could not start: resource temporarily unavailable. The sandbox is at its limit of processes (4096)`) {
			t.Errorf("kept %v: %+v, %v", idle == 0, res, err)
		}
	}
}
