package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"boxfork/internal/sandbox"
)

// The test engine's session is a scripted program: it echoes what is typed
// and ends on the line "exit <code>". So a run whose input is that line
// shows what a person sees at the end of a program: the output, the status
// and the lines that say where the work is.

// The first run of an image and a setup line does the setup, keeps the
// result as a snapshot of its own, starts the program, and gives the
// program's status.
func TestRunDoesTheSetupAndKeepsItAsASnapshot(t *testing.T) {
	c := newCLI(t)
	o := c.runWith("exit 7\n", "run", "--no-copy", "--image", "python:3.12",
		"--setup", "echo installed-here", "--", "the-program")
	if o.status != 7 {
		t.Fatalf("status %d, want the program's 7\nstdout: %q\nstderr: %q", o.status, o.stdout, o.stderr)
	}
	// The output of the setup is progress, so it goes to the error output:
	// the output of the command belongs to the program that ran.
	if !strings.Contains(o.stderr, "installed-here") {
		t.Errorf("the output of the setup did not reach the person; stderr: %q", o.stderr)
	}
	if strings.Contains(o.stdout, "installed-here") {
		t.Errorf("the output of the setup is in the output of the command; stdout: %q", o.stdout)
	}
	// One sandbox, from the image, and it is kept.
	list := c.d.Manager.List()
	if len(list) != 1 || list[0].Image != "python:3.12" {
		t.Fatalf("sandboxes after a run: %+v", list)
	}
	id := list[0].ID
	if !strings.Contains(o.stderr, id) {
		t.Errorf("the end did not name the sandbox that is kept; stderr: %q", o.stderr)
	}
	// One snapshot, marked as the cache of this setup, and the mark is not a
	// name that a person gives.
	snaps := c.d.Manager.ListSnapshots()
	if len(snaps) != 1 {
		t.Fatalf("snapshots after a run: %+v", snaps)
	}
	if got := snaps[0].Metadata["boxfork.run.setup"]; got == "" {
		t.Errorf("the snapshot has no mark of the setup: %v", snaps[0].Metadata)
	}
	if got := snaps[0].Metadata["boxfork.run.recipe"]; got != "" {
		t.Errorf("a run without a recipe named one: %q", got)
	}
}

// The second run of the same image and setup line creates its sandbox from
// the snapshot that the first run kept, and does no setup.
func TestRunUsesTheSnapshotOfTheSetupAgain(t *testing.T) {
	c := newCLI(t)
	args := []string{"run", "--no-copy", "--image", "python:3.12", "--setup", "echo installed-here", "--", "the-program"}
	first := c.runWith("exit 0\n", args...)
	if first.status != 0 {
		t.Fatalf("the first run: %+v", first)
	}
	second := c.runWith("exit 0\n", args...)
	if second.status != 0 {
		t.Fatalf("the second run: %+v", second)
	}
	if strings.Contains(second.stderr, "installed-here") {
		t.Errorf("the second run did the setup again; stderr: %q", second.stderr)
	}
	if snaps := c.d.Manager.ListSnapshots(); len(snaps) != 1 {
		t.Errorf("the second run made a second cache: %+v", snaps)
	}
	list := c.d.Manager.List()
	if len(list) != 2 {
		t.Fatalf("sandboxes after two runs: %+v", list)
	}
	snap := c.d.Manager.ListSnapshots()[0].ID
	for _, sb := range list {
		if sb.Snapshot != snap && sb.ID == list[1].ID {
			t.Errorf("the second run did not start from the cache: %+v", sb)
		}
	}
}

// --fresh ignores the cache and keeps a new one.
func TestRunFreshDoesTheSetupAgain(t *testing.T) {
	c := newCLI(t)
	args := []string{"run", "--no-copy", "--image", "python:3.12", "--setup", "echo installed-here", "--", "the-program"}
	if o := c.runWith("exit 0\n", args...); o.status != 0 {
		t.Fatalf("the first run: %+v", o)
	}
	o := c.runWith("exit 0\n", append([]string{"run", "--fresh"}, args[1:]...)...)
	if o.status != 0 {
		t.Fatalf("the run with --fresh: %+v", o)
	}
	if !strings.Contains(o.stderr, "installed-here") {
		t.Errorf("--fresh did not do the setup again; stderr: %q", o.stderr)
	}
	if snaps := c.d.Manager.ListSnapshots(); len(snaps) != 2 {
		t.Errorf("--fresh kept no new cache: %+v", snaps)
	}
}

// A setup that fails stops the run, and nothing of it is kept: no cache
// that would make the next run start from a sandbox where the program is
// not installed, and no sandbox.
func TestRunKeepsNothingWhenTheSetupFails(t *testing.T) {
	c := newCLI(t)
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--setup", "echo no-space >&2; exit 9", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("status %d, want 1\nstdout: %q\nstderr: %q", o.status, o.stdout, o.stderr)
	}
	if !strings.Contains(o.stderr, "no-space") {
		t.Errorf("the error output of the setup did not reach the person: %q", o.stderr)
	}
	if !strings.Contains(o.stderr, "9") {
		t.Errorf("the message does not give the status of the setup: %q", o.stderr)
	}
	if snaps := c.d.Manager.ListSnapshots(); len(snaps) != 0 {
		t.Errorf("a failed setup was kept as a cache: %+v", snaps)
	}
	if list := c.d.Manager.List(); len(list) != 0 {
		t.Errorf("a failed setup left a sandbox: %+v", list)
	}
}

// An image with no setup line needs no cache at all: the image is the
// cache.
func TestRunWithoutASetupKeepsNoSnapshot(t *testing.T) {
	c := newCLI(t)
	o := c.runWith("exit 0\n", "run", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("a run without a setup: %+v", o)
	}
	if snaps := c.d.Manager.ListSnapshots(); len(snaps) != 0 {
		t.Errorf("a run without a setup kept a snapshot: %+v", snaps)
	}
	if list := c.d.Manager.List(); len(list) != 1 || list[0].Image != "python:3.12" {
		t.Fatalf("sandboxes: %+v", list)
	}
}

// --no-network takes the network from the program and not from the setup,
// which fetches what it installs. A first run does the setup in a sandbox
// with the network, keeps it as the cache, and starts the program in a new
// sandbox from that cache without the network, as each later run starts it.
func TestRunWithoutTheNetworkDoesTheSetupWithTheNetwork(t *testing.T) {
	c, s := newStub(t, nil)
	o := c.run("run", "--no-network", "--dir", project(t), "codex", "--", "--help")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	type create struct {
		Image, Snapshot string
		Network         *bool `json:"network"`
		body            string
	}
	var creates []create
	var setupIn, filesIn, sessionIn []string
	for _, r := range s.all() {
		id, _, _ := strings.Cut(strings.TrimPrefix(r.path, "/v1/sandboxes/"), "/")
		switch {
		case r.method == "POST" && r.path == "/v1/sandboxes":
			made := create{body: r.body}
			if err := json.Unmarshal([]byte(r.body), &made); err != nil {
				t.Fatal(err)
			}
			creates = append(creates, made)
		case strings.HasSuffix(r.path, "/exec"):
			setupIn = append(setupIn, id)
		case r.method == "PUT":
			filesIn = append(filesIn, id)
		case strings.HasSuffix(r.path, "/shell"):
			sessionIn = append(sessionIn, id)
		}
	}
	if len(creates) != 2 {
		t.Fatalf("the run created %d sandboxes, want one for the setup and one for the program: %+v", len(creates), creates)
	}
	if setup := creates[0]; setup.Image != "node:22" || (setup.Network != nil && !*setup.Network) {
		t.Errorf("the sandbox of the setup was asked for as %s, want node:22 with the network", setup.body)
	}
	if program := creates[1]; program.Snapshot != "snap_stub0" || program.Network == nil || *program.Network {
		t.Errorf("the sandbox of the program was asked for as %s, want the snapshot snap_stub0 without the network", program.body)
	}
	if !reflect.DeepEqual(setupIn, []string{"sbx_stub0"}) || !reflect.DeepEqual(s.kills(), []string{"sbx_stub0"}) {
		t.Errorf("the setup ran in %v and the run removed %v, want the setup in sbx_stub0 and that sandbox removed", setupIn, s.kills())
	}
	inProgram := []string{"sbx_stub1", "sbx_stub1", "sbx_stub1", "sbx_stub1"}
	if !reflect.DeepEqual(filesIn, inProgram) || !reflect.DeepEqual(sessionIn, inProgram[:1]) {
		t.Errorf("the four files went to %v and the session to %v, want all in sbx_stub1", filesIn, sessionIn)
	}
	if !strings.Contains(o.stderr, "the setup ran with a network; your program runs with none, in the sandbox sbx_stub1") {
		t.Errorf("the run does not say that the setup had the network and the program has none: %q", o.stderr)
	}
	if !strings.Contains(o.stderr, "boxfork kill sbx_stub1") {
		t.Errorf("the end does not name the sandbox of the program: %q", o.stderr)
	}
}

// On the daemon itself the one sandbox that stays is the one of the
// program, from the cache and without the network. The sandbox of the setup
// goes before it is made, so a run that asks for the one GPU of the daemon
// gets that GPU for the program as well.
func TestRunWithoutTheNetworkKeepsTheSandboxOfTheProgramOnly(t *testing.T) {
	c := newCLI(t)
	o := c.runWith("exit 0\n", "run", "--no-network", "--gpu", "1", "--no-copy", "--image", "python:3.12",
		"--setup", "echo installed-here", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if !strings.Contains(o.stderr, "installed-here") {
		t.Errorf("the setup did not run: %q", o.stderr)
	}
	snaps := c.d.Manager.ListSnapshots()
	if len(snaps) != 1 {
		t.Fatalf("snapshots after the run: %+v", snaps)
	}
	list := c.d.Manager.List()
	if len(list) != 1 || list[0].Network || list[0].Snapshot != snaps[0].ID || len(list[0].GPUs) != 1 {
		t.Fatalf("sandboxes after the run: %+v, want one from %s without the network and with one GPU", list, snaps[0].ID)
	}
}

// A daemon that cannot keep a sandbox off the network refuses the sandbox
// of the program. The run then says so, keeps the cache of the setup that
// finished, and leaves no sandbox.
func TestRunWithoutTheNetworkKeepsTheSetupWhereNoSandboxIsOffTheNetwork(t *testing.T) {
	c, s := newStub(t, func(s *stub) { s.noOffline = true })
	o := c.run("run", "--no-network", "--no-copy", "--image", "python:3.12", "--setup", "pip install the-tool", "--", "the-tool")
	if o.status != 1 {
		t.Fatalf("status %d, want 1\nstdout: %q\nstderr: %q", o.status, o.stdout, o.stderr)
	}
	if !strings.Contains(o.stderr, "a sandbox without the network cannot be made on this daemon") {
		t.Errorf("the run does not pass the refusal of the daemon on: %q", o.stderr)
	}
	if made, killed := s.ids(), s.kills(); !reflect.DeepEqual(made, []string{"sbx_stub0"}) || !reflect.DeepEqual(killed, made) {
		t.Errorf("the run made %v and removed %v, want the sandbox of the setup made and removed one time", made, killed)
	}
	for _, r := range s.all() {
		if r.method == "DELETE" && strings.HasPrefix(r.path, "/v1/snapshots/") {
			t.Errorf("the run deleted the cache of a setup that finished: %s", r.path)
		}
		if strings.HasSuffix(r.path, "/shell") {
			t.Errorf("a session was opened, and no sandbox of the program exists")
		}
	}
}

// A signal while the daemon removes the sandbox of the setup does not cut
// the removal. The daemon finishes a removal whose client went away, so a run
// that gave up on the answer said that the sandbox could not be removed and
// was left to expire, after a second removal that the daemon answered with
// 404. The run waits for the answer, keeps the cache of the setup that
// finished, starts no sandbox for the program, and says that it was asked to
// stop.
//
// The removal takes a second in the stub. The signal goes within that
// second, and the run gives up on the answer at once or never.
func TestASignalWhileTheSandboxOfTheSetupGoesLetsTheRemovalFinish(t *testing.T) {
	defaultSignals(t, syscall.SIGINT)
	c, s := newStub(t, func(s *stub) { s.killTakes = time.Second })
	r := c.start("run", "--no-network", "--no-copy", "--image", "python:3.12", "--setup", "pip install the-tool", "--", "the-tool")
	if !await(t, func() bool { return len(s.kills()) > 0 }) {
		t.Fatal("the sandbox of the setup was not removed")
	}
	if err := r.cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	o := r.waitAtMost("SIGINT while the sandbox of the setup goes")
	if o.status != 1 || !strings.Contains(o.stderr, "boxfork run was asked to stop") {
		t.Errorf("status %d, %q; want 1 and that boxfork run was asked to stop", o.status, o.stderr)
	}
	for _, not := range []string{"could not be removed", "left to expire", "context canceled"} {
		if strings.Contains(o.stderr, not) {
			t.Errorf("the run says %q:\n%s", not, o.stderr)
		}
	}
	if made, killed := s.ids(), s.kills(); !reflect.DeepEqual(made, []string{"sbx_stub0"}) || !reflect.DeepEqual(killed, made) {
		t.Errorf("the run made %v and removed %v, want the sandbox of the setup made and removed one time", made, killed)
	}
	if len(s.snaps()) != 1 {
		t.Errorf("snapshots %v, want the cache of the setup", s.snaps())
	}
	for _, r := range s.all() {
		if r.method == "DELETE" && strings.HasPrefix(r.path, "/v1/snapshots/") {
			t.Errorf("the run deleted the cache of a setup that finished: %s", r.path)
		}
	}
}

// A sandbox that the daemon does not know is gone, which is what the removal
// asks for. The clean-up of a run whose setup failed in such a sandbox said
// that the sandbox could not be removed and was left to expire.
func TestTheCleanUpOfARunTakesASandboxThatIsGoneAsRemoved(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.vanished = true
		s.setupExit = 1
	})
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--setup", "install it", "--", "the-program")
	if o.status != 1 {
		t.Fatalf("status %d after a setup that failed, want 1:\n%s", o.status, o.stderr)
	}
	if made, killed := s.ids(), s.kills(); !reflect.DeepEqual(killed, made) {
		t.Errorf("the run made %v and asked to remove %v, want each one time", made, killed)
	}
	for _, not := range []string{"could not be removed", "left to expire"} {
		if strings.Contains(o.stderr, not) {
			t.Errorf("the run says %q of a sandbox that is gone:\n%s", not, o.stderr)
		}
	}
}

// The sandbox of the setup of a run --no-network that the daemon does not
// know is gone as well, so the run goes on to the program. It stopped with
// the message that the sandbox of the setup could not be removed.
func TestRunWithoutTheNetworkGoesOnWhenTheSandboxOfTheSetupIsGone(t *testing.T) {
	c, s := newStub(t, func(s *stub) { s.vanished = true })
	o := c.run("run", "--no-network", "--no-copy", "--image", "python:3.12", "--setup", "pip install the-tool", "--", "the-tool")
	if o.status != 0 || strings.Contains(o.stderr, "removing the sandbox") {
		t.Fatalf("status %d, want the 0 of the program:\n%s", o.status, o.stderr)
	}
	var sessionIn []string
	for _, r := range s.all() {
		if strings.HasSuffix(r.path, "/shell") {
			sessionIn = append(sessionIn, r.path)
		}
	}
	if !reflect.DeepEqual(sessionIn, []string{"/v1/sandboxes/sbx_stub1/shell"}) {
		t.Errorf("the sessions were %v, want the program in sbx_stub1", sessionIn)
	}
}

// The tests below are of a daemon of the process isolation mode. A sandbox
// there is a folder and a user of its own, and it runs the programs of the
// container the daemon runs in. They use the stub, whose sandboxes report
// that mode and a folder as their workdir: the test daemon has the paths of
// this machine, and a run must write nothing outside the folder of its
// sandbox.

// processStub is the stub as a daemon of the process isolation mode.
func processStub(t *testing.T, set func(*stub)) (*cli, *stub) {
	t.Helper()
	return newStub(t, func(s *stub) {
		s.process = true
		if set != nil {
			set(s)
		}
	})
}

// A recipe runs against such a daemon: the sandbox has the one image of the
// mode, nothing is installed and no snapshot is kept, the project goes to
// work in the folder of the sandbox, the program starts there, and the end
// prints the command that gets the work from there.
func TestRunInTheProcessModePutsTheProjectInTheFolderOfTheSandbox(t *testing.T) {
	c, s := processStub(t, nil)
	o := c.run("run", "--dir", project(t), "claude")
	if o.status != 0 {
		t.Fatalf("a run of a recipe against a daemon of the process isolation mode: %+v", o)
	}
	var made struct {
		Image string `json:"image"`
	}
	if err := json.Unmarshal([]byte(s.body("/v1/sandboxes")), &made); err != nil {
		t.Fatal(err)
	}
	if made.Image != sandbox.ProcessImage {
		t.Errorf("the sandbox was asked for the image %q, want %q, the one image of the mode", made.Image, sandbox.ProcessImage)
	}
	if got := s.setups(); len(got) != 0 {
		t.Errorf("a run ran a setup line in the sandbox, and such a sandbox installs nothing as root: %q", got)
	}
	if got := s.snaps(); len(got) != 0 {
		t.Errorf("a run with no setup kept a snapshot: %q", got)
	}
	if got := s.looked(); !reflect.DeepEqual(got, []string{"claude"}) {
		t.Errorf("the run looked for %q on the PATH of the sandbox, want the program of the recipe", got)
	}
	work := stubFolder("sbx_stub0") + "/work"
	paths := s.paths()
	sort.Strings(paths)
	want := []string{work + "/.hidden", work + "/main.py", work + "/pkg/lib.py", work + "/run.sh"}
	if !reflect.DeepEqual(paths, want) {
		t.Errorf("the files went to %v, want %v", paths, want)
	}
	var session struct {
		Cwd  string   `json:"cwd"`
		Argv []string `json:"argv"`
	}
	if err := json.Unmarshal([]byte(s.body("/shell")), &session); err != nil {
		t.Fatal(err)
	}
	if session.Cwd != work || !reflect.DeepEqual(session.Argv, []string{"claude"}) {
		t.Errorf("the session starts %v in %q, want claude in %q", session.Argv, session.Cwd, work)
	}
	if !strings.Contains(o.stderr, "boxfork cp sbx_stub0:"+work+" work-sbx_stub0") {
		t.Errorf("the end does not print the command that gets the work from %s: %q", work, o.stderr)
	}
}

// A program that the container does not have stops the run before the
// project is copied. The message names the program and what to install,
// and nothing of the run is left.
func TestRunInTheProcessModeSaysWhichProgramIsMissing(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"a recipe", []string{"claude"}, []string{`the program "claude" is not in the sandbox: no directory of the PATH of the sandbox holds it`, "install Claude Code in the container that the daemon runs in", "npm install -g @anthropic-ai/claude-code@latest"}},
		{"a program of its own", []string{"--image", sandbox.ProcessImage, "--", "the-tool", "--flag"}, []string{`the program "the-tool" is not in the sandbox: no directory of the PATH of the sandbox holds it`, "install it in the container that the daemon runs in"}},
		// A shell finds its own command cd, and answers with the name and
		// not with a path; the session finds no program of that name.
		{"a command of the shell", []string{"--image", sandbox.ProcessImage, "--", "cd", "/"}, []string{`the program "cd" is not in the sandbox: no directory of the PATH of the sandbox holds it`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := processStub(t, func(s *stub) {
				s.missing = map[string]bool{"claude": true, "the-tool": true}
				s.own = map[string]bool{"cd": true}
			})
			o := c.run(append([]string{"run", "--dir", project(t)}, tc.args...)...)
			// 127, the status that a shell gives a program that is not there.
			if o.status != 127 {
				t.Fatalf("status %d, want 127\nstdout: %q\nstderr: %q", o.status, o.stdout, o.stderr)
			}
			for _, want := range tc.want {
				if !strings.Contains(o.stderr, want) {
					t.Errorf("the message does not say %q: %q", want, o.stderr)
				}
			}
			if got := s.paths(); len(got) != 0 {
				t.Errorf("the project was copied for a program that is not there: %v", got)
			}
			for _, r := range s.all() {
				if strings.HasSuffix(r.path, "/shell") {
					t.Errorf("a session was opened for a program that is not there")
				}
			}
			if made, killed := s.ids(), s.kills(); len(made) != 1 || !reflect.DeepEqual(made, killed) {
				t.Errorf("the run made %v and removed %v: a run whose program never started leaves nothing", made, killed)
			}
		})
	}
}

// Two programs are looked up by the session and not before it: one of the
// project, which is not copied yet when the run looks, and any program of a
// run whose --env gives PATH, a value that goes into no other request.
func TestRunInTheProcessModeLeavesTwoLookUpsToTheSession(t *testing.T) {
	for name, args := range map[string][]string{
		"a program of the project": {"--image", sandbox.ProcessImage, "--", "./run.sh"},
		"a PATH of --env":          {"--env", "PATH=/opt/tools/bin", "--image", sandbox.ProcessImage, "--", "the-tool"},
	} {
		t.Run(name, func(t *testing.T) {
			c, s := processStub(t, func(s *stub) { s.missing = map[string]bool{"./run.sh": true, "the-tool": true} })
			o := c.run(append([]string{"run", "--dir", project(t)}, args...)...)
			if o.status != 0 {
				t.Fatalf("the run: %+v", o)
			}
			if got := s.looked(); len(got) != 0 {
				t.Errorf("the run looked for %q before the session", got)
			}
			if got := s.paths(); len(got) != 4 {
				t.Errorf("the project did not go in: %v", got)
			}
		})
	}
}

// The person is told one time, at the start of a run, that a sandbox of the
// process isolation mode shares the kernel. A run on another daemon does not
// say it.
func TestRunSaysOneTimeThatTheProcessModeSharesTheKernel(t *testing.T) {
	const said = "the sandbox shares the kernel of this container, so a run here is for your own code and an agent that you trust"
	c, _ := processStub(t, nil)
	o := c.run("run", "--no-copy", "claude")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if n := strings.Count(o.stderr, said); n != 1 {
		t.Errorf("the run said it %d times, want 1: %q", n, o.stderr)
	}
	if first, _, _ := strings.Cut(o.stderr, "\n"); !strings.Contains(first, said) {
		t.Errorf("it is not the first line of the run: %q", o.stderr)
	}
	c, _ = newStub(t, nil)
	o = c.run("run", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 || strings.Contains(o.stderr, "kernel") {
		t.Errorf("a run on a daemon of another mode said it, or failed: %+v", o)
	}
}

// A setup line of the person runs in such a sandbox, before the project is
// copied, and its result is the cache of the next run of the same line, as
// on a daemon with images.
func TestRunInTheProcessModeKeepsTheSetupAsTheCache(t *testing.T) {
	const line = "pip install --user the-tool"
	args := []string{"run", "--dir", project(t), "--image", sandbox.ProcessImage, "--setup", line, "--", "the-tool"}
	c, s := processStub(t, nil)
	if o := c.run(args...); o.status != 0 {
		t.Fatalf("the first run: %+v", o)
	}
	if got := s.setups(); !reflect.DeepEqual(got, []string{line}) {
		t.Errorf("the setups that ran: %q", got)
	}
	marks := s.marks()
	mark := cacheMark(sandbox.ProcessImage, line)
	if len(marks) != 1 || marks[0][cacheKey] != mark {
		t.Fatalf("the marks of the snapshots: %v, want one with %s", marks, mark)
	}
	snapshot, firstFile := -1, -1
	for i, r := range s.all() {
		switch {
		case strings.HasSuffix(r.path, "/snapshot") && snapshot < 0:
			snapshot = i
		case r.method == "PUT" && firstFile < 0:
			firstFile = i
		}
	}
	if snapshot < 0 || firstFile < 0 || snapshot > firstFile {
		t.Errorf("the snapshot (request %d) was not taken before the project went in (request %d)", snapshot, firstFile)
	}

	// The next run of the same line starts from that snapshot.
	c, s = processStub(t, func(s *stub) {
		s.have = []sandbox.Snapshot{{ID: "snap_cache", Metadata: map[string]string{cacheKey: mark}}}
	})
	if o := c.run(args...); o.status != 0 {
		t.Fatalf("the second run: %+v", o)
	}
	var made struct {
		Snapshot string `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(s.body("/v1/sandboxes")), &made); err != nil {
		t.Fatal(err)
	}
	if made.Snapshot != "snap_cache" {
		t.Errorf("the second run started from %q, want the cache snap_cache", made.Snapshot)
	}
	if got := s.setups(); len(got) != 0 {
		t.Errorf("the second run did the setup again: %q", got)
	}
}

// A daemon of the mode from an earlier build refuses a session in the copy
// of a project. The run then says to upgrade the daemon, and not that the
// address holds no session, which a terminal there disproves.
func TestRunInTheProcessModeNamesADaemonOfAnEarlierBuild(t *testing.T) {
	c, s := processStub(t, func(s *stub) { s.unsupported = true })
	o := c.run("run", "--dir", project(t), "claude")
	if o.status != 1 {
		t.Fatalf("status %d, want 1\nstdout: %q\nstderr: %q", o.status, o.stdout, o.stderr)
	}
	if !strings.Contains(o.stderr, "of an earlier build starts no program in the copy of a project; upgrade the daemon") || strings.Contains(o.stderr, "this address holds none") {
		t.Errorf("the refusal does not say to upgrade the daemon: %q", o.stderr)
	}
	if made, killed := s.ids(), s.kills(); len(made) != 1 || !reflect.DeepEqual(made, killed) {
		t.Errorf("the run made %v and removed %v: a run whose program never started leaves nothing", made, killed)
	}
}

// A file whose name holds a control character stays in the sandbox, so it
// is work that only the sandbox holds, and --rm does not remove it.
func TestRunKeepsTheSandboxWhereANameWithAControlCharacterStayed(t *testing.T) {
	c, s := newStub(t, func(s *stub) {
		s.work = map[string]string{"/work/kept.txt": "a\n", "/work/x\x1b]0;title\x07": "b\n"}
	})
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("run", "--no-copy", "--out", out, "--rm", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	if got := s.kills(); len(got) != 0 {
		t.Errorf("--rm removed %v, and a file of the work was only in it", got)
	}
	if !strings.Contains(o.stderr, ": 1 file, 1 KiB\n") || !strings.Contains(o.stderr, "1 entry did not come back") || strings.Contains(o.stderr, "\x1b]0;") {
		t.Errorf("the run does not say what stayed, escaped: %q", o.stderr)
	}
	if names := entriesOf(t, out); !reflect.DeepEqual(names, []string{"kept.txt"}) {
		t.Errorf("the work on the disk is %v, want kept.txt alone", names)
	}
}

// --out reads the work where it is in such a sandbox, and --rm then removes
// the sandbox, as on a daemon with images.
func TestRunInTheProcessModeBringsTheWorkOutOfTheFolder(t *testing.T) {
	work := stubFolder("sbx_stub0") + "/work"
	c, s := processStub(t, func(s *stub) { s.work = map[string]string{work + "/made-by-agent.txt": "agent was here\n"} })
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("run", "--no-copy", "--out", out, "--rm", "claude")
	if o.status != 0 {
		t.Fatalf("the run: %+v", o)
	}
	got, err := os.ReadFile(filepath.Join(out, "made-by-agent.txt"))
	if err != nil || string(got) != "agent was here\n" {
		t.Errorf("the work did not come out of %s: %q, %v", work, got, err)
	}
	if killed := s.kills(); !reflect.DeepEqual(killed, []string{"sbx_stub0"}) {
		t.Errorf("--rm removed %v, want the sandbox of the run", killed)
	}
}

// A sandbox that the daemon does not know at the kill of --rm is removed:
// the run says so and keeps the status of its program.
func TestRunWithRmTakesASandboxThatIsGoneAsRemoved(t *testing.T) {
	c, _ := newStub(t, func(s *stub) { s.vanished = true })
	o := c.run("run", "--rm", "--no-copy", "--image", "python:3.12", "--", "the-program")
	if o.status != 0 || strings.Contains(o.stderr, "removing the sandbox") || !strings.Contains(o.stderr, "is removed") {
		t.Fatalf("status %d, want the 0 of the program and the line of the removal:\n%s", o.status, o.stderr)
	}
}
