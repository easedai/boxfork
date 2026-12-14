package main

import (
	"strings"
	"testing"
)

// A program that the sandbox does not have is one error, the same for a
// session, a run and a command: boxfork and the program on the standard
// error output, and nothing of the container runtime. A session and a run
// end with the status that a shell and docker exec give, 127 for a program
// that is not there and 126 for one that cannot start; a command with the
// status 1 of its table. The test engine refuses a program whose name starts
// with "not-installed", and a directory that starts with "/not-there", as
// Docker does.
func TestAProgramThatIsNotInTheSandboxIsAnErrorOfBoxfork(t *testing.T) {
	c := newCLI(t)
	sb := c.ok("create", "--image", "ubuntu:24.04")
	for _, tc := range []struct {
		args   []string
		status int
		want   string
	}{
		{[]string{"shell", "--no-tty", sb, "--", "not-installed-make"}, 127, `boxfork: the program "not-installed-make" is not in the sandbox: the image ubuntu:24.04 does not have it`},
		{[]string{"shell", "--tty", sb, "--", "not-installed-make"}, 127, `boxfork: the program "not-installed-make" is not in the sandbox`},
		{[]string{"shell", "--no-tty", "--cwd", "/not-there/src", sb, "--", "ls"}, 126, `boxfork: the directory "/not-there/src" is not in the sandbox`},
		{[]string{"exec", sb, "no-such-program-of-boxfork", "arg"}, 1, `boxfork: the command could not be started: the program "no-such-program-of-boxfork" is not in the sandbox`},
		{[]string{"exec", "--cwd", "/no/such/directory/of/boxfork", sb, "ls"}, 1, `boxfork: the command could not be started: the directory "/no/such/directory/of/boxfork" is not in the sandbox`},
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

// A run whose program never started removes its sandbox, as a run that
// fails before its program does, and says why.
func TestARunWhoseProgramIsNotInTheSandboxLeavesNoSandbox(t *testing.T) {
	c := newCLI(t)
	o := c.run("run", "--no-copy", "--image", "python:3.12", "--", "not-installed-prog")
	if o.status != 127 || !strings.Contains(o.stderr, `boxfork: the program "not-installed-prog" is not in the sandbox`) {
		t.Fatalf("status %d\nstderr: %s", o.status, o.stderr)
	}
	if strings.Contains(o.stderr, "kept") || strings.Contains(o.stderr, "OCI") || strings.Contains(o.stderr, "refused") {
		t.Errorf("the message keeps a sandbox, names the runtime, or calls a program that is not there a refusal:\n%s", o.stderr)
	}
	if left := c.d.Manager.List(); len(left) != 0 {
		t.Errorf("the run left %d sandboxes: %+v", len(left), left)
	}
}
