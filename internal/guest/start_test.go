package guest

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// startCmd is the helper's start command, as an engine runs it for the
// program of a session.
func startCmd(dir string, argv ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], StartArgv(dir, argv)[1:]...)
	cmd.Env = append(os.Environ(), sessionChildMark+"=1")
	return cmd
}

// started runs the start command and gives what it wrote on each output
// and its status.
func started(t *testing.T, dir string, argv ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := startCmd(dir, argv...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("running the start command: %v", err)
	}
	return out.String(), errOut.String(), cmd.ProcessState.ExitCode()
}

// A program that starts is the process that the engine started: the helper
// replaces itself with it. Its output and its status are its own, also
// where it writes the words of a runtime that could not start a process.
func TestTheStartCommandBecomesTheProgram(t *testing.T) {
	cmd := startCmd("", "sh", "-c", `echo "pid $$"; echo 'Error: crun: x' >&2; echo 'OCI runtime exec failed: x'; exit 7`)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("the program ended with %v, want its own status 7", err)
	}
	if want := "pid " + strconv.Itoa(cmd.Process.Pid) + "\nOCI runtime exec failed: x\n"; out.String() != want {
		t.Errorf("the program wrote %q, want %q: the process of the helper and its output", out.String(), want)
	}
	if errOut.String() != "Error: crun: x\n" {
		t.Errorf("the program wrote %q on its error output, want only its own words", errOut.String())
	}
	dir := t.TempDir()
	if stdout, stderr, code := started(t, dir, "pwd"); code != 0 || stderr != "" {
		t.Errorf("pwd in %s: %d, %q, %q", dir, code, stdout, stderr)
	} else if got, _ := filepath.EvalSymlinks(strings.TrimSpace(stdout)); got != mustEval(t, dir) {
		t.Errorf("pwd in %s said %q", dir, stdout)
	}
}

func mustEval(t *testing.T, p string) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// A program that cannot start gets one sentence of its true cause on the
// error output, after "boxfork: ", and the status that a shell gives: 127
// for a program that is not there, and 126 for one that cannot be executed
// or a directory that cannot be used. Nothing goes to the output.
func TestTheStartCommandSaysWhyAProgramDidNotStart(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, mode os.FileMode, body []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, body, mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	other := []byte("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\xb7\x00")
	otherArch := "arm64"
	if runtime.GOARCH == "arm64" {
		other[18], otherArch = 0x3e, "amd64"
	}
	other = append(other, make([]byte, 200)...)
	write("noexec.sh", 0o644, []byte("echo hi\n"))
	write("badshebang.sh", 0o755, []byte("#!/no/such/interpreter -x\necho hi\n"))
	write("foreign", 0o755, other)
	write("afile", 0o644, nil)
	if err := os.Mkdir(filepath.Join(dir, "adir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		what string
		dir  string
		argv []string
		code int
		says string
	}{
		{"a program on no directory of the PATH", "", []string{"no-such-program-of-boxfork", "x"}, 127,
			`the program "no-such-program-of-boxfork" is not in the sandbox: no directory of the PATH of the sandbox holds it; install it in the sandbox, or give its full path`},
		{"a path to no file", "", []string{filepath.Join(dir, "nothing")}, 127, `the program "` + filepath.Join(dir, "nothing") + `" is not in the sandbox`},
		{"a relative path to no file", dir, []string{"./nothing"}, 127, `the program "./nothing" is not in the sandbox`},
		{"a file without the right to execute", dir, []string{"./noexec.sh"}, 126, `the program "./noexec.sh" is in the sandbox, but it is not executable: it has no permission to execute`},
		{"a directory", dir, []string{"./adir"}, 126, `"./adir" is a directory and not a program`},
		{"a script whose interpreter is not there", dir, []string{"./badshebang.sh"}, 126, `the program "./badshebang.sh" is a script whose interpreter "/no/such/interpreter" is not in the sandbox`},
		{"a program for another CPU", dir, []string{"./foreign"}, 126, `the program "./foreign" is for the CPU ` + otherArch + `, and the sandbox runs on ` + runtime.GOARCH},
		{"a directory that is not there", filepath.Join(dir, "no-dir"), []string{"pwd"}, 126, `the directory "` + filepath.Join(dir, "no-dir") + `" is not in the sandbox; make it first, or start in a directory that the sandbox has`},
		{"a directory that is a file", filepath.Join(dir, "afile"), []string{"pwd"}, 126, `"` + filepath.Join(dir, "afile") + `" is a file and not a directory, so the program cannot start in it`},
	} {
		stdout, stderr, code := started(t, tc.dir, tc.argv...)
		if want := "boxfork: " + tc.says + "\n"; code != tc.code || stderr != want || stdout != "" {
			t.Errorf("%s: status %d, output %q, error output %q\n  want %d and %q", tc.what, code, stdout, stderr, tc.code, want)
		}
	}
}

// A directory that the user may not enter is said as such, with the user.
// Root may enter each directory, so the program starts there.
func TestTheStartCommandNamesTheUserThatMayNotEnterADirectory(t *testing.T) {
	shut := filepath.Join(t.TempDir(), "shut")
	if err := os.Mkdir(shut, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(shut, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(shut, 0o700)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	_, stderr, code := started(t, shut, "pwd")
	if os.Geteuid() == 0 {
		if code != 0 || stderr != "" {
			t.Errorf("root in a directory of mode 0: status %d, %q; want the program to start", code, stderr)
		}
		return
	}
	want := `boxfork: the program cannot start in the directory "` + shut + `": the user "` + me.Username + `" may not enter it (permission denied)` + "\n"
	if code != 126 || stderr != want {
		t.Errorf("status %d, %q; want 126 and %q", code, stderr, want)
	}
}

// The first line of a script that goes on past what the look reads names
// no interpreter: a part of a path is not the path. The kernel decides,
// and where it refuses, its words are the cause.
func TestALongFirstLineIsLeftToTheKernel(t *testing.T) {
	dir := t.TempDir()
	long := "#!/" + strings.Repeat("x", 300) + "\necho hi\n"
	p := filepath.Join(dir, "long.sh")
	if err := os.WriteFile(p, []byte(long), 0o755); err != nil {
		t.Fatal(err)
	}
	if why := Look(p, "", ""); why != (Why{}) {
		t.Errorf("the look named %+v from a part of the line", why)
	}
	_, stderr, code := started(t, dir, "./long.sh")
	if code != 126 || !strings.HasPrefix(stderr, `boxfork: the program "./long.sh" could not start: `) || strings.Contains(stderr, "interpreter") {
		t.Errorf("status %d, %q; want 126 and the words of the kernel", code, stderr)
	}
}

// A command line that is not the one of the command is refused, and
// nothing starts.
func TestTheStartCommandRefusesAWrongLine(t *testing.T) {
	for _, args := range [][]string{{"start"}, {"start", "--"}, {"start", "sh"}, {"start", "--cwd", "/"}, {"start", "--cwd", "/", "sh"}} {
		cmd := exec.Command(os.Args[0], args...)
		cmd.Env = append(os.Environ(), sessionChildMark+"=1")
		var errOut bytes.Buffer
		cmd.Stderr = &errOut
		cmd.Run()
		if code := cmd.ProcessState.ExitCode(); code != 2 || !strings.Contains(errOut.String(), "usage: guest start") {
			t.Errorf("%q: status %d, %q", args, code, errOut.String())
		}
	}
}
