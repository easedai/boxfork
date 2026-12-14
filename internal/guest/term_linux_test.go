package guest

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startTerm runs the helper's term command on a new terminal, as an exec of
// Docker runs it: the leader of a session of its own, with the terminal as
// its controlling terminal and as its three descriptors. env is added to
// the environment of the helper. What the terminal shows is read away.
func startTerm(t *testing.T, env []string, argv ...string) *exec.Cmd {
	t.Helper()
	master, slave, err := openTerminal(TermSize{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], append([]string{"term", "--"}, argv...)...)
	cmd.Env = append(append(os.Environ(), sessionChildMark+"=1"), env...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = terminalAttr()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	slave.Close()
	go io.Copy(io.Discard, master)
	t.Cleanup(func() {
		cmd.Process.Kill()
		master.Close()
	})
	return cmd
}

// waitFor waits for a file to hold want.
func waitFor(t *testing.T, path, want string, limit time.Duration) string {
	t.Helper()
	var got []byte
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		got, _ = os.ReadFile(path)
		if strings.Contains(string(got), want) {
			return string(got)
		}
	}
	t.Fatalf("%s holds %q after %v, want %q", path, got, limit, want)
	return ""
}

// exitOf waits for a command to end and gives its status.
func exitOf(t *testing.T, cmd *exec.Cmd, limit time.Duration) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return statusOf(t, err)
	case <-time.After(limit):
		t.Fatalf("%v did not end within %v", cmd.Args, limit)
		return 0
	}
}

// The hangup of the daemon reaches the leader of the terminal, and the
// leader gives its program what a terminal whose far end went away gives
// the leader of its session: SIGHUP and then SIGCONT. It ends with the
// status of its program.
func TestTheLeaderOfATerminalPassesTheHangUpToItsProgram(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	cmd := startTerm(t, nil, "sh", "-c",
		`trap 'echo hup >>`+log+`' HUP; trap 'echo cont >>`+log+`; exit 7' CONT; echo up >`+log+`; while :; do sleep 0.1; done`)
	waitFor(t, log, "up", 5*time.Second)
	cmd.Process.Signal(syscall.SIGHUP)
	if got := waitFor(t, log, "cont", 5*time.Second); !strings.Contains(got, "up\nhup\ncont\n") {
		t.Fatalf("the program got %q, want SIGHUP and then SIGCONT", got)
	}
	if code := exitOf(t, cmd, 5*time.Second); code != 7 {
		t.Fatalf("the leader ended with %d, want the status of its program, 7", code)
	}
}

// A program that a signal ended gives the leader the status that a shell
// gives it, 128 and the number of the signal, as Docker gave it for a
// program it started itself.
func TestTheLeaderOfATerminalEndsWithTheStatusOfItsProgram(t *testing.T) {
	cmd := startTerm(t, nil, "sh", "-c", `kill -KILL $$`)
	if code := exitOf(t, cmd, 5*time.Second); code != 128+int(syscall.SIGKILL) {
		t.Fatalf("the leader ended with %d, want %d", code, 128+int(syscall.SIGKILL))
	}
	cmd = startTerm(t, nil, "no-such-program-here")
	if code := exitOf(t, cmd, 5*time.Second); code != 127 {
		t.Fatalf("a program that is not there gives %d, want 127", code)
	}
}

// The hangup of a session on a terminal ends the program of the session
// through the leader of its terminal, and a job that left for a session of
// its own carries on, as it does on Linux: it carries the mark all the
// same.
func TestTheHangUpOfATerminalLeavesAJobInASessionOfItsOwn(t *testing.T) {
	leaderPath = os.Args[0]
	t.Cleanup(func() { leaderPath = Path })
	const mark = SessionMark + "=" + TermMark + "keepsjob"
	dir := t.TempDir()
	kept := filepath.Join(dir, "kept")
	cmd := startTerm(t, []string{mark}, "sh", "-c",
		`setsid sh -c 'echo $$ >`+kept+`; exec sleep 60' </dev/null >/dev/null 2>&1 & exec sleep 60`)
	job := pidIn(t, kept)
	t.Cleanup(func() { syscall.Kill(job, syscall.SIGKILL) })
	n, err := hangUpIn("/proc", os.Getpid(), mark, func(pid int) error { return syscall.Kill(pid, syscall.SIGHUP) })
	if err != nil || n != 1 {
		t.Fatalf("the hangup reached %d processes (%v), want the leader of the terminal alone", n, err)
	}
	if code := exitOf(t, cmd, 5*time.Second); code != 128+int(syscall.SIGHUP) {
		t.Fatalf("the leader ended with %d, want the status of a program that SIGHUP ended", code)
	}
	if gone(job, time.Second) {
		t.Fatal("the job in a session of its own ended with the terminal")
	}
}

// On Kubernetes the session command keeps the rules of the terminal that it
// gives its program. An engine that goes away hangs that terminal up: the
// program gets SIGHUP and then SIGCONT, not SIGKILL, and a job that left
// for a session of its own carries on.
func TestASessionOnATerminalHangsUpWhenItsEngineGoesAway(t *testing.T) {
	dir := t.TempDir()
	log, kept := filepath.Join(dir, "log"), filepath.Join(dir, "kept")
	d := startSession(t, SessionSpec{
		Argv: []string{"sh", "-c", `setsid sh -c 'echo $$ >` + kept + `; exec sleep 60' </dev/null >/dev/null 2>&1 &
trap 'echo hup >>` + log + `' HUP; trap 'echo cont >>` + log + `; exit 3' CONT; echo up >` + log + `; while :; do sleep 0.1; done`},
		Env:  map[string]string{SessionMark: TermMark + "enginegone"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	job := pidIn(t, kept)
	t.Cleanup(func() { syscall.Kill(job, syscall.SIGKILL) })
	waitFor(t, log, "up", 5*time.Second)
	d.in.Close()
	if got := waitFor(t, log, "cont", sessionEndWait); !strings.Contains(got, "up\nhup\ncont\n") {
		t.Fatalf("the program got %q, want SIGHUP and then SIGCONT", got)
	}
	d.waitEnd(sessionEndWait + time.Second)
	if gone(job, time.Second) {
		t.Fatal("the job in a session of its own ended with the terminal")
	}
}

// The second image of the session command leads the terminal of its
// program, so its command line says so, and the hangup of the daemon finds
// it there.
func TestTheSessionCommandOnATerminalIsTheLeaderOfItsTerminal(t *testing.T) {
	leaderPath = os.Args[0]
	t.Cleanup(func() { leaderPath = Path })
	d := startSession(t, SessionSpec{
		Argv: []string{"sleep", "60"},
		Env:  map[string]string{SessionMark: TermMark + "leads"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	// The first image answers the second line, and runs the second one
	// right after it.
	var raw []byte
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		raw, _ = os.ReadFile(filepath.Join("/proc", strconv.Itoa(d.cmd.Process.Pid), "cmdline"))
		if isTermLeader(raw) {
			return
		}
	}
	t.Fatalf("the command line of the helper is %q; the hangup does not take it for the leader of a terminal", raw)
}
