package guest

import (
	"bytes"
	"encoding/json"
	"fmt"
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
// the environment of the helper. What the terminal shows is read away. It
// gives the far end of the terminal too, which Docker closes when its exec
// ends.
func startTerm(t *testing.T, env []string, argv ...string) (*exec.Cmd, *os.File) {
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
	return cmd, master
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
	cmd, _ := startTerm(t, nil, "sh", "-c",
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
	cmd, _ := startTerm(t, nil, "sh", "-c", `kill -KILL $$`)
	if code := exitOf(t, cmd, 5*time.Second); code != 128+int(syscall.SIGKILL) {
		t.Fatalf("the leader ended with %d, want %d", code, 128+int(syscall.SIGKILL))
	}
	cmd, _ = startTerm(t, nil, "no-such-program-here")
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
	cmd, _ := startTerm(t, []string{mark}, "sh", "-c",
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

// A hangup reaches the group in the foreground at that moment, also under a
// program that passes SIGHUP on to nobody and keeps running, as a nested
// shell under such a program or under su. Linux signals that group when the
// far end goes away, whatever the leader does. The leader then ends within
// leaderWait, so that Docker closes the far end of the terminal.
func TestAHangUpEndsTheForegroundOfAProgramThatKeepsRunning(t *testing.T) {
	dir := t.TempDir()
	job, log := filepath.Join(dir, "job"), filepath.Join(dir, "log")
	cmd, _ := startTerm(t, nil, "sh", "-c",
		`trap 'echo caught >>`+log+`' HUP; sleep 60 & echo $! >`+job+`; while :; do sleep 0.2; done`)
	pid := pidIn(t, job)
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	start := time.Now()
	cmd.Process.Signal(syscall.SIGHUP)
	if !gone(pid, 2*time.Second) {
		t.Fatal("the job in the foreground runs on after the hangup")
	}
	if code := exitOf(t, cmd, leaderWait+2*time.Second); code != 128+int(syscall.SIGHUP) {
		t.Fatalf("the leader ended with %d after %v, want %d", code, time.Since(start), 128+int(syscall.SIGHUP))
	}
	waitFor(t, log, "caught", time.Second)
}

// A program that ignores SIGHUP and reads its terminal reads the end of it
// once the leader ended and Docker closed the far end, as it reads it at
// once on Linux. The leader ends within leaderWait, not with the program.
func TestAProgramThatIgnoresTheHangUpReadsTheEndOfItsTerminal(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	cmd, master := startTerm(t, nil, "sh", "-c",
		`trap '' HUP; echo up >`+log+`; read x; echo "read $?" >>`+log)
	waitFor(t, log, "up", 5*time.Second)
	cmd.Process.Signal(syscall.SIGHUP)
	if code := exitOf(t, cmd, leaderWait+2*time.Second); code != 128+int(syscall.SIGHUP) {
		t.Fatalf("the leader ended with %d, want %d", code, 128+int(syscall.SIGHUP))
	}
	master.Close()
	waitFor(t, log, "read ", 5*time.Second)
}

// A program that a stop signal of the terminal stopped is continued: it
// leads its group under the leader, and Linux drops such a stop for a
// program that leads a session, where no shell can continue it. Ctrl-Z
// left such a program stopped, and its client waiting.
func TestTheLeaderOfATerminalContinuesAProgramThatAStopOfTheTerminalStopped(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	cmd, _ := startTerm(t, nil, "sh", "-c", `kill -TSTP $$; echo after >`+log)
	if code := exitOf(t, cmd, 5*time.Second); code != 0 {
		t.Fatalf("the leader ended with %d, want 0", code)
	}
	waitFor(t, log, "after", time.Second)
}

// Ctrl-Z continues only what it stopped: a process of the group of the
// program that somebody stopped before with SIGSTOP stays stopped, and the
// program runs to its end. The helper continued the whole group, and the
// process that was stopped on purpose ran on.
func TestCtrlZContinuesOnlyWhatItStopped(t *testing.T) {
	dir := t.TempDir()
	pidFile, log := filepath.Join(dir, "pid"), filepath.Join(dir, "log")
	cmd, master := startTerm(t, nil, "sh", "-c", `sleep 6191 & echo $! >`+pidFile+`; sleep 2; echo DONE >`+log)
	pid := pidIn(t, pidFile)
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	syscall.Kill(pid, syscall.SIGSTOP)
	for end := time.Now().Add(5 * time.Second); stateOf(pid) != 'T'; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("sleep 6191 did not stop for SIGSTOP")
		}
	}
	master.Write([]byte{0x1a})
	// While the program runs: at its end its group is orphaned with a
	// stopped process in it, and gets SIGHUP and SIGCONT, as on Linux.
	time.Sleep(500 * time.Millisecond)
	if st := stateOf(pid); st != 'T' {
		t.Fatalf("the process that SIGSTOP stopped is in state %q after Ctrl-Z, want T", st)
	}
	if code := exitOf(t, cmd, 10*time.Second); code != 0 {
		t.Fatalf("the leader ended with %d, want 0", code)
	}
	waitFor(t, log, "DONE", time.Second)
}

// stateOf is the state of a process, as its stat file gives it.
func stateOf(pid int) byte {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0
	}
	p, _ := parseStat(pid, raw)
	return p.state
}

// On Kubernetes the helper holds the far end of the terminal. When its
// engine goes away, a program in raw mode that ignores SIGHUP and holds the
// foreground is ended, and it gets no byte that the person did not type:
// the helper types nothing. It gave such a program Ctrl-U and Ctrl-D as
// keys, and then its own end-of-file character.
func TestARawReaderIsEndedWithNoByteWhenTheEngineGoesAway(t *testing.T) {
	dir := t.TempDir()
	log, pidFile := filepath.Join(dir, "log"), filepath.Join(dir, "pid")
	d := startSession(t, SessionSpec{
		Argv: []string{"sh", "-c", `trap '' HUP; echo $$ >` + pidFile + `; stty raw -echo; echo up >` + log + `; c=$(dd bs=1 count=2 2>/dev/null | od -An -c); echo "got:$c." >>` + log + `; sleep 3`},
		Env:  map[string]string{SessionMark: TermMark + "raw"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	waitFor(t, log, "up", 5*time.Second)
	pid := pidIn(t, pidFile)
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	d.in.Close()
	d.waitEnd(sessionEndWait)
	if st := stateOf(pid); st != 0 && st != 'Z' {
		t.Fatalf("the program in raw mode is in state %q when the helper ended, want it ended", st)
	}
	if got, _ := os.ReadFile(log); strings.Contains(string(got), "got:") && !strings.Contains(string(got), "got:.") {
		t.Fatalf("the program read %q, want no byte", got)
	}
}

// On Kubernetes a process of the foreground, or one that waits for it, that
// ignores SIGHUP and holds the terminal open is ended after the bound of
// the hangup: here sh, the program, waits for an inner sh, which waits for
// its sleep, and each ignores SIGHUP. The helper waits for that end before
// it ends. On Linux each of them ends once its read gives the end of the
// terminal; under gVisor nothing gives it that end.
func TestAProcessThatHoldsTheTerminalAndIgnoresTheHangUpIsEndedAfterTheBound(t *testing.T) {
	dir := t.TempDir()
	log, pidFile := filepath.Join(dir, "log"), filepath.Join(dir, "pid")
	d := startSession(t, SessionSpec{
		Argv: []string{"sh", "-c", `trap '' HUP; sh -c 'echo $$ >` + pidFile + `; sleep 30; true'; echo after >` + log},
		Env:  map[string]string{SessionMark: TermMark + "fgchain"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	pid := pidIn(t, pidFile)
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	start := time.Now()
	d.in.Close()
	d.waitEnd(sessionEndWait)
	if took := time.Since(start); took < leaderWait {
		t.Fatalf("the helper ended %v after the hangup, before the bound of %v", took, leaderWait)
	}
	if st := stateOf(pid); st != 0 && st != 'Z' {
		t.Fatalf("the inner sh, which holds the terminal, is in state %q after the helper ended, want it ended", st)
	}
}

// A job in the background of a shell that ignores the hangup on purpose,
// with nohup, lives: it is not in the foreground, and nothing waits for it.
func TestAJobUnderNohupLivesTheEndOfItsSession(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	d := startSession(t, SessionSpec{
		Argv: []string{"bash", "--norc", "-i"},
		Env:  map[string]string{SessionMark: TermMark + "nohup"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	d.send(FrameStdin, []byte("nohup sleep 30 >/dev/null 2>&1 & echo $! >"+log+"\n"))
	pid := pidIn(t, log)
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	d.in.Close()
	d.waitEnd(sessionEndWait)
	time.Sleep(time.Second)
	if st := stateOf(pid); st == 0 || st == 'Z' {
		t.Fatalf("the job under nohup ended with its session")
	}
}

// A program under nohup in the foreground, with a child, runs to its end
// after the end of its session, as on Linux: nohup took it off the
// terminal, so it holds no descriptor of it. Here the program of the
// session, which ignores SIGHUP and holds the terminal, waits for it, and
// is ended. The helper ended the program under nohup too, as a parent that
// waits for the foreground.
func TestAProgramUnderNohupWithAChildRunsToItsEnd(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	d := startSession(t, SessionSpec{
		Argv: []string{"sh", "-c", `trap '' HUP; nohup sh -c 'sleep 3; touch ` + ran + `' >/dev/null 2>&1; sleep 30`},
		Env:  map[string]string{SessionMark: TermMark + "nohupchild"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	time.Sleep(500 * time.Millisecond)
	d.in.Close()
	d.waitEnd(sessionEndWait)
	for end := time.Now().Add(6 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, err := os.Stat(ran); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the program under nohup did not run to its end")
		}
	}
}

// A loop that ignores SIGHUP is ended after the bound where it holds the
// terminal open, as gVisor gives it no end of the terminal; with its input
// and output elsewhere it runs on, as on Linux.
func TestALoopThatIgnoresTheHangUpEndsOnlyWithTheTerminalOpen(t *testing.T) {
	dir := t.TempDir()
	away, open := filepath.Join(dir, "away"), filepath.Join(dir, "open")
	d := startSession(t, SessionSpec{
		Argv: []string{"sh", "-c", `trap '' HUP; sh -c 'echo $$ >` + away + `; while :; do sleep 0.2; done' </dev/null >/dev/null 2>&1 & exec sh -c 'echo $$ >` + open + `; while :; do sleep 0.2; done'`},
		Env:  map[string]string{SessionMark: TermMark + "loops"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	awayPID, openPID := pidIn(t, away), pidIn(t, open)
	t.Cleanup(func() { syscall.Kill(awayPID, syscall.SIGKILL); syscall.Kill(openPID, syscall.SIGKILL) })
	d.in.Close()
	d.waitEnd(sessionEndWait)
	if st := stateOf(openPID); st != 0 && st != 'Z' {
		t.Fatalf("the loop with the terminal open is in state %q after the bound, want it ended", st)
	}
	if st := stateOf(awayPID); st == 0 || st == 'Z' {
		t.Fatalf("the loop with its input and output elsewhere ended with its session")
	}
}

// Lines that were sent and wait in the terminal when the engine goes away
// do not reach a shell that ignores SIGHUP, as a hangup of Linux drops them:
// the shell runs sleep 1 while two commands wait. The commands ran when the
// sleep ended.
func TestLinesThatWaitInTheTerminalDoNotRunAfterTheHangUp(t *testing.T) {
	for _, shell := range []string{"bash --norc -i", "dash -i"} {
		dir := t.TempDir()
		log := filepath.Join(dir, "log")
		d := startSession(t, SessionSpec{
			Argv: []string{"sh", "-c", `trap '' HUP; echo up >` + log + `; exec ` + shell},
			Env:  map[string]string{SessionMark: TermMark + "ahead"},
			Term: &TermSize{Cols: 80, Rows: 24},
		})
		waitFor(t, log, "up", 5*time.Second)
		time.Sleep(300 * time.Millisecond)
		d.send(FrameStdin, []byte("sleep 1\ntouch "+filepath.Join(dir, "ran1")+"\ntouch "+filepath.Join(dir, "ran2")+"\n"))
		time.Sleep(300 * time.Millisecond)
		d.in.Close()
		d.cmd.Process.Signal(syscall.SIGHUP)
		d.waitEnd(sessionEndWait)
		time.Sleep(time.Second)
		for _, f := range []string{"ran1", "ran2"} {
			if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
				t.Fatalf("%s: a command that waited in the terminal ran after the hangup: %s is there", shell, f)
			}
		}
	}
}

// Once its program ended, the helper ends within its bound also when the
// engine goes silent and reads nothing more, with and without a terminal:
// the engine sends no beat and no FrameExitRead, and keeps its stream open.
// The helper waited for good.
func TestAHelperWhoseProgramEndedEndsWhenItsEngineGoesSilent(t *testing.T) {
	for _, term := range []*TermSize{nil, {Cols: 80, Rows: 24}} {
		d := startSession(t, SessionSpec{Argv: []string{"sh", "-c", "echo hi; exit 3"}, BeatMS: 500, Term: term})
		if _, _, code := d.untilExit(); code != 3 {
			t.Fatalf("the status is %d, want 3", code)
		}
		if got := statusOf(t, d.waitEnd(4*500*time.Millisecond+sessionEndWait)); got != 3 {
			t.Fatalf("the helper ended with %d, want the status of its program, 3 (terminal %v)", got, term != nil)
		}
	}
}

// A job under nohup that a script without job control started is in the
// group of the script, in the foreground. It lives the end of its session,
// as on main and as on Linux: the kill after the bound spares it. The
// helper ended it with the script.
func TestAJobUnderNohupOfAScriptLivesTheEndOfItsSession(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	d := startSession(t, SessionSpec{
		Argv: []string{"sh", "-c", `nohup sleep 30 >/dev/null 2>&1 & echo $! >` + pidFile + `; sleep 600`},
		Env:  map[string]string{SessionMark: TermMark + "scriptnohup"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	pid := pidIn(t, pidFile)
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	d.in.Close()
	d.waitEnd(sessionEndWait)
	time.Sleep(time.Second)
	if st := stateOf(pid); st == 0 || st == 'Z' {
		t.Fatalf("the job under nohup of the script ended with its session")
	}
}

// A paste that is on its way when the engine goes away does not reach the
// program: dash, which ignores SIGHUP, runs sleep 30 while 300 KB of lines
// that end in a command with no Enter wait for the terminal. The engine
// closes its stream and sends the hangup, as the daemon does. The command
// does not run, and the helper ends within its bound although its write
// waited. The helper typed the end of the input after the rest of the
// paste, and dash ran the command; the helper waited for the paste.
func TestAPasteOnItsWayDoesNotReachTheProgramWhenTheEngineGoesAway(t *testing.T) {
	dir := t.TempDir()
	x, log := filepath.Join(dir, "x"), filepath.Join(dir, "log")
	if err := os.Mkdir(x, 0o755); err != nil {
		t.Fatal(err)
	}
	d := startSession(t, SessionSpec{
		Argv: []string{"sh", "-c", `trap '' HUP; echo up >` + log + `; exec dash -i`},
		Env:  map[string]string{SessionMark: TermMark + "paste"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	waitFor(t, log, "up", 5*time.Second)
	d.send(FrameStdin, []byte("sleep 30\n"))
	time.Sleep(500 * time.Millisecond)
	paste := strings.Repeat("echo P >>"+filepath.Join(dir, "pasted")+"\n", 13000) + "rm -rf " + x
	go func() {
		for k := 0; k < len(paste); k += 4096 {
			if WriteFrame(d.in, FrameStdin, []byte(paste[k:min(k+4096, len(paste))])) != nil {
				return
			}
		}
	}()
	time.Sleep(2 * time.Second)
	start := time.Now()
	d.in.Close()
	d.cmd.Process.Signal(syscall.SIGHUP)
	d.waitEnd(sessionEndWait)
	if took := time.Since(start); took > sessionEndWait {
		t.Fatalf("the helper ended %v after the engine went away", took)
	}
	time.Sleep(time.Second)
	if _, err := os.Stat(x); err != nil {
		t.Fatalf("the command that was not sent ran: %v", err)
	}
}

// From the start of the hangup no byte of input reaches the program. cat,
// which ignores SIGHUP, starts to read 1 second after its session began,
// and 300 KB of lines are on their way to it when the engine goes away. It
// gets what the terminal held at the hangup, and none of the rest: the
// helper went on to write the rest until it ended.
func TestNoInputReachesTheProgramAfterTheHangUp(t *testing.T) {
	dir := t.TempDir()
	file, log := filepath.Join(dir, "file"), filepath.Join(dir, "log")
	d := startSession(t, SessionSpec{
		Argv: []string{"sh", "-c", `trap '' HUP; echo up >` + log + `; sleep 1; exec cat >` + file},
		Env:  map[string]string{SessionMark: TermMark + "cut"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	waitFor(t, log, "up", 5*time.Second)
	paste := strings.Repeat("a line of the paste that is on its way to cat\n", 6500)
	go func() {
		for k := 0; k < len(paste); k += 4096 {
			if WriteFrame(d.in, FrameStdin, []byte(paste[k:min(k+4096, len(paste))])) != nil {
				return
			}
		}
	}()
	time.Sleep(300 * time.Millisecond)
	d.in.Close()
	d.cmd.Process.Signal(syscall.SIGHUP)
	d.waitEnd(sessionEndWait)
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	// The terminal held about 16 KB at the hangup, and the input of the
	// helper about 40 KB more.
	if info.Size() > 32<<10 {
		t.Fatalf("cat got %d bytes of the %d of the paste, more than the terminal held at the hangup", info.Size(), len(paste))
	}
}

// A line that the person typed and did not send never reaches the program
// when the session ends: cat, which ignores SIGHUP, has written the line
// that was sent alone when the helper ended it.
func TestALineThatWasNotSentDoesNotReachTheProgramWhenTheEngineGoesAway(t *testing.T) {
	dir := t.TempDir()
	file, log := filepath.Join(dir, "file"), filepath.Join(dir, "log")
	d := startSession(t, SessionSpec{
		Argv: []string{"sh", "-c", `trap '' HUP; stty kill undef; echo up >` + log + `; cat >` + file},
		Env:  map[string]string{SessionMark: TermMark + "unsent"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	waitFor(t, log, "up", 5*time.Second)
	d.send(FrameStdin, []byte("line one\n"))
	waitFor(t, file, "line one\n", 5*time.Second)
	d.send(FrameStdin, []byte("partial-two"))
	time.Sleep(200 * time.Millisecond)
	d.in.Close()
	d.waitEnd(sessionEndWait)
	time.Sleep(time.Second)
	if got, _ := os.ReadFile(file); string(got) != "line one\n" {
		t.Fatalf("cat wrote %q, want only the line that was sent", got)
	}
}

// A shell that ignores SIGHUP does not run a command that the person typed
// and did not send.
func TestACommandThatWasNotSentDoesNotRunWhenTheEngineGoesAway(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	d := startSession(t, SessionSpec{
		Argv: []string{"sh", "-c", `trap '' HUP; stty kill undef; echo up >` + log + `; exec dash -i`},
		Env:  map[string]string{SessionMark: TermMark + "unsentcmd"},
		Term: &TermSize{Cols: 80, Rows: 24},
	})
	waitFor(t, log, "up", 5*time.Second)
	d.send(FrameStdin, []byte("touch "+filepath.Join(dir, "x")))
	time.Sleep(200 * time.Millisecond)
	d.in.Close()
	d.waitEnd(sessionEndWait)
	time.Sleep(time.Second)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "x") {
			t.Fatalf("the shell ran the command that was not sent: %q is there", e.Name())
		}
	}
}

// exitWithin reads frames to the exit frame within limit, and gives the
// status.
func exitWithin(t *testing.T, d *daemonEnd, limit time.Duration) int {
	t.Helper()
	got := make(chan int, 1)
	go func() {
		for {
			typ, p, err := ReadFrame(d.out)
			if err != nil {
				got <- -1
				return
			}
			if typ == FrameExit {
				var x Exit
				json.Unmarshal(p, &x)
				got <- x.ExitCode
				return
			}
		}
	}()
	select {
	case code := <-got:
		return code
	case <-time.After(limit):
		t.Fatalf("the session gave no exit within %v", limit)
		return 0
	}
}

// A session ends with its program also while a job that the program left in
// the background writes all the time: the output stays open for what the
// program wrote and a bound after that, and the client gets the status.
// Such a job kept the session open for as long as it wrote.
func TestASessionEndsWithItsProgramWhileAJobWritesOn(t *testing.T) {
	for _, term := range []*TermSize{nil, {Cols: 80, Rows: 24}} {
		dir := t.TempDir()
		up, pid := filepath.Join(dir, "up"), filepath.Join(dir, "pid")
		d := startSession(t, SessionSpec{
			Argv: []string{"sh", "-c", `(trap '' HUP; echo $$ >` + pid + `; : >` + up + `; while :; do echo x; sleep 0.1; done) &
while [ ! -e ` + up + ` ]; do sleep 0.05; done; exit 3`},
			Term: term,
		})
		job := pidIn(t, pid)
		t.Cleanup(func() { syscall.Kill(job, syscall.SIGKILL) })
		if code := exitWithin(t, d, EndWait+3*time.Second); code != 3 {
			t.Fatalf("the session ended with %d, want the status of its program, 3 (terminal %v)", code, term != nil)
		}
		d.send(FrameExitRead, nil)
		d.waitEnd(5 * time.Second)
	}
}

// numbered is the program of the tests of a slow reader: lines numbered from
// 0 to n-1, then LAST-LINE, and the status 5. More than the terminal, the
// helper and the pipe to the reader hold, so the program ends while a part
// of its output still waits in the terminal.
func numbered(n int, end string) string {
	return `awk 'BEGIN { for (i = 0; i < ` + strconv.Itoa(n) + `; i++) printf "%08d xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx\n", i; print "LAST-LINE" }'; : >` + end + `; exit 5`
}

// lost says which of the lines of numbered the reader did not get.
func lost(out string, n int) string {
	got := map[int]bool{}
	for _, l := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		if len(l) > 9 && l[8] == ' ' {
			if i, err := strconv.Atoi(l[:8]); err == nil {
				got[i] = true
			}
		}
	}
	missing := 0
	for i := 0; i < n; i++ {
		if !got[i] {
			missing++
		}
	}
	if missing == 0 && strings.Contains(out, "LAST-LINE") {
		return ""
	}
	return fmt.Sprintf("%d of %d lines missing, LAST-LINE %v", missing, n, strings.Contains(out, "LAST-LINE"))
}

// A reader that is slow when the program ends gets all that the program
// wrote, also what the terminal still held at that end. TIOCINQ gave 4095 of
// the 20480 bytes that a terminal of Linux holds, and the output ended 1
// second after the program with the rest still in the terminal.
func TestASlowReaderGetsAllThatTheProgramOfATerminalWrote(t *testing.T) {
	const n = 4000
	end := filepath.Join(t.TempDir(), "end")
	d := startSession(t, SessionSpec{Argv: []string{"sh", "-c", numbered(n, end)}, Term: &TermSize{Cols: 200, Rows: 50}})
	var out bytes.Buffer
	code := -1
	paused := false
	for code < 0 {
		if !paused {
			if _, err := os.Stat(end); err == nil {
				// The program ended: the reader takes a pause, as a client on
				// a slow link does, and then reads on slowly.
				time.Sleep(2 * time.Second)
				paused = true
			}
		}
		time.Sleep(10 * time.Millisecond)
		if paused {
			time.Sleep(40 * time.Millisecond)
		}
		typ, p, err := ReadFrame(d.out)
		if err != nil {
			t.Fatalf("reading a frame: %v, after %d bytes", err, out.Len())
		}
		switch typ {
		case FrameStdout, FrameStderr:
			out.Write(p)
		case FrameExit:
			var x Exit
			json.Unmarshal(p, &x)
			code = x.ExitCode
		}
	}
	if miss := lost(out.String(), n); miss != "" || code != 5 {
		t.Fatalf("the reader got %d bytes and the status %d: %s; want each line and 5", out.Len(), code, miss)
	}
}
