package guest

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// The terminal of the tables below: the helper, process 50, leads session
// 50 on terminal 34816.
var tty50 = terminal{sid: 50, tty: 34816, self: 50}

// The processes of a terminal whose leader is gone, as the kernel of Linux
// signals them. The table is the one a shell leaves when it is killed: the
// helper; the shell, which ended and waits to be collected; a job in the
// foreground with two processes and one in the background; and a job that
// left for a session of its own.
func TestTheForegroundOfATerminalGetsTheHangUpWhenItsLeaderIsGone(t *testing.T) {
	procs := []proc{
		{pid: 50, ppid: 0, pgrp: 50, sid: 50, tty: 34816, tpgid: 105, state: 'S'},
		{pid: 100, ppid: 50, pgrp: 100, sid: 50, tty: 34816, tpgid: 105, state: 'Z'},
		{pid: 101, ppid: 1, pgrp: 101, sid: 50, tty: 34816, tpgid: 105, state: 'S'},
		{pid: 105, ppid: 1, pgrp: 105, sid: 50, tty: 34816, tpgid: 105, state: 'S'},
		{pid: 106, ppid: 105, pgrp: 105, sid: 50, tty: 34816, tpgid: 105, state: 'S'},
		{pid: 110, ppid: 1, pgrp: 110, sid: 110, tty: 0, tpgid: -1, state: 'S'},
	}
	hup, hupCont := afterLeader(procs, tty50, false)
	if !slices.Equal(hup, []int{105, 106}) || len(hupCont) != 0 {
		t.Fatalf("SIGHUP went to %v and SIGHUP with SIGCONT to %v; want SIGHUP to the foreground, 105 and 106, alone", hup, hupCont)
	}
}

// A group with a stopped process gets SIGHUP and then SIGCONT once nobody of
// the session outside the group is left to continue it, and not before.
// Each process of such a group gets them, also one that runs.
func TestAStoppedGroupGetsTheHangUpOnceItIsOrphaned(t *testing.T) {
	procs := []proc{
		{pid: 50, ppid: 0, pgrp: 50, sid: 50, tty: 34816, tpgid: 50, state: 'S'},
		// Orphaned: their parent is the first process of the sandbox.
		{pid: 120, ppid: 1, pgrp: 120, sid: 50, tty: 34816, tpgid: 50, state: 'T'},
		{pid: 121, ppid: 120, pgrp: 120, sid: 50, tty: 34816, tpgid: 50, state: 'S'},
		// Held: its parent, a shell of the same session in another group,
		// still runs and can continue it.
		{pid: 130, ppid: 131, pgrp: 130, sid: 50, tty: 34816, tpgid: 50, state: 'T'},
		{pid: 131, ppid: 1, pgrp: 131, sid: 50, tty: 34816, tpgid: 50, state: 'S'},
		// Stopped, but in another session.
		{pid: 140, ppid: 1, pgrp: 140, sid: 140, tty: 0, tpgid: -1, state: 'T'},
	}
	hup, hupCont := afterLeader(procs, tty50, false)
	if len(hup) != 0 || !slices.Equal(hupCont, []int{120, 121}) {
		t.Fatalf("SIGHUP went to %v and SIGHUP with SIGCONT to %v; want SIGHUP and SIGCONT to the orphaned group, 120 and 121, alone", hup, hupCont)
	}
}

// Where the kernel already signalled the groups, as Linux does for a leader
// of its own, the processes no longer have the terminal and nothing is sent
// twice. So is a terminal whose foreground is the leader's own group.
func TestNothingIsSentWhereNoGroupHasTheTerminal(t *testing.T) {
	kernelDidIt := []proc{
		{pid: 101, ppid: 1, pgrp: 101, sid: 100, tty: 0, tpgid: -1, state: 'S'},
	}
	if hup, hupCont := afterLeader(kernelDidIt, terminal{sid: 100, tty: 34816, self: 50}, false); len(hup)+len(hupCont) != 0 {
		t.Fatalf("SIGHUP went to %v and %v of a session whose processes have no terminal", hup, hupCont)
	}
	ownGroup := []proc{
		{pid: 50, ppid: 0, pgrp: 50, sid: 50, tty: 34816, tpgid: 50, state: 'S'},
		{pid: 51, ppid: 1, pgrp: 51, sid: 50, tty: 34816, tpgid: 50, state: 'S'},
	}
	if hup, hupCont := afterLeader(ownGroup, tty50, false); len(hup)+len(hupCont) != 0 {
		t.Fatalf("SIGHUP went to %v and %v; the foreground is the group of the leader of the terminal", hup, hupCont)
	}
}

// The foreground is the number of a group whose processes ended, which the
// kernel gave to a new process: a command that leads a group of its own.
// That process is not on the terminal and gets nothing.
func TestTheNumberOfAGroupThatEndedSignalsNothing(t *testing.T) {
	procs := []proc{
		{pid: 50, ppid: 0, pgrp: 50, sid: 50, tty: 34816, tpgid: 300, state: 'S'},
		{pid: 300, ppid: 7, pgrp: 300, sid: 7, tty: 0, tpgid: -1, state: 'S'},
		{pid: 301, ppid: 300, pgrp: 300, sid: 7, tty: 0, tpgid: -1, state: 'T'},
	}
	if hup, hupCont := afterLeader(procs, tty50, false); len(hup)+len(hupCont) != 0 {
		t.Fatalf("SIGHUP went to %v and %v, processes that were never on the terminal", hup, hupCont)
	}
	if fg := foreground(procs, tty50); len(fg) != 0 {
		t.Fatalf("a hangup goes to %v, processes that were never on the terminal", fg)
	}
}

// On Kubernetes the session is the process ID of the program, which can
// belong to a new process once the program was collected. A new process of
// that number in a session of its own has no terminal and gets nothing,
// also when it is stopped and nothing of its session can continue it; the
// processes of the terminal still get their signal.
func TestTheNumberOfALeaderThatWasCollectedSignalsNothing(t *testing.T) {
	gone := terminal{sid: 200, tty: 34817, self: 10}
	procs := []proc{
		{pid: 10, ppid: 1, pgrp: 10, sid: 1, tty: 0, tpgid: -1, state: 'S'},
		{pid: 200, ppid: 9, pgrp: 200, sid: 200, tty: 0, tpgid: -1, state: 'T'},
		{pid: 201, ppid: 1, pgrp: 201, sid: 200, tty: 34817, tpgid: 201, state: 'S'},
	}
	hup, hupCont := afterLeader(procs, gone, false)
	if !slices.Equal(hup, []int{201}) || len(hupCont) != 0 {
		t.Fatalf("SIGHUP went to %v and SIGHUP with SIGCONT to %v; want 201, the foreground of the terminal, alone", hup, hupCont)
	}
}

// At a hangup, the group in the foreground at that moment gets the signal.
// A nested shell in the foreground of a program that passes SIGHUP on to
// nobody has a job in the foreground: that job is the one.
func TestAHangUpReachesTheForegroundOfThatMoment(t *testing.T) {
	procs := []proc{
		{pid: 50, ppid: 0, pgrp: 50, sid: 50, tty: 34816, tpgid: 80, state: 'S'},
		{pid: 60, ppid: 50, pgrp: 60, sid: 50, tty: 34816, tpgid: 80, state: 'S'},
		{pid: 70, ppid: 60, pgrp: 70, sid: 50, tty: 34816, tpgid: 80, state: 'S'},
		{pid: 80, ppid: 70, pgrp: 80, sid: 50, tty: 34816, tpgid: 80, state: 'S'},
		{pid: 81, ppid: 70, pgrp: 81, sid: 50, tty: 34816, tpgid: 80, state: 'S'},
	}
	if fg := foreground(procs, tty50); !slices.Equal(fg, []int{80}) {
		t.Fatalf("a hangup goes to %v, want the job in the foreground, 80", fg)
	}
}

// The fields of a stat file, also for a program whose name holds a space
// and a bracket.
func TestTheRulesOfATerminalReadTheStatFile(t *testing.T) {
	p, ok := parseStat(42, []byte("42 (a b) c) T 7 40 30 34816 40 4194560 0 0"))
	want := proc{pid: 42, ppid: 7, pgrp: 40, sid: 30, tty: 34816, tpgid: 40, state: 'T'}
	if !ok || p != want {
		t.Fatalf("read %+v, %v; want %+v", p, ok, want)
	}
	if _, ok := parseStat(42, []byte("42 (cut")); ok {
		t.Fatal("a stat file without its fields was read")
	}
}

// procsWith writes a fake /proc: the environ and the command line of each
// process.
func procsWith(t *testing.T, procs map[string][2][]string) string {
	t.Helper()
	dir := t.TempDir()
	join := func(parts []string) []byte {
		var b []byte
		for _, s := range parts {
			b = append(b, s...)
			b = append(b, 0)
		}
		return b
	}
	for name, p := range procs {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "environ"), join(p[0]), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "cmdline"), join(p[1]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The hangup of a session on a terminal goes to the leader of its terminal
// alone: the leader hangs the terminal up as Linux does, and a job that a
// person kept, under nohup, setsid or disown, carries the mark and must not
// get the signal from the daemon.
func TestTheHangUpOfATerminalGoesToItsLeaderAlone(t *testing.T) {
	const tty = "MARK=" + TermMark + "one"
	procs := map[string][2][]string{
		"17": {{tty}, {leaderPath, "term", "--", "/bin/bash"}},
		"18": {{tty}, {"/bin/bash"}},
		"19": {{tty}, {"sleep", "600"}},
		"20": {{tty}, {"tmux", "term"}},
		"21": {{"MARK=" + TermMark + "two"}, {leaderPath, "term", "--", "/bin/sh"}},
		// The second image of the session command of Kubernetes, for a
		// program with a terminal, leads its terminal as well.
		"22": {{tty}, {leaderPath, "session", "term"}},
		// Without a terminal it does not.
		"23": {{tty}, {leaderPath, "session"}},
	}
	var killed []int
	n, err := hangUpIn(procsWith(t, procs), 42, tty, func(pid int) error {
		killed = append(killed, pid)
		return nil
	})
	slices.Sort(killed)
	if err != nil || n != 2 || !slices.Equal(killed, []int{17, 22}) {
		t.Fatalf("the hangup went to %v (%d, %v), want the leaders 17 and 22 alone", killed, n, err)
	}
}

// A leader that is gone hung its terminal up already, and a terminal of a
// real kernel has none: the hangup of a session on a terminal then signals
// nothing, also where processes still carry its mark.
func TestTheHangUpOfATerminalWithoutALeaderSignalsNothing(t *testing.T) {
	const tty = "MARK=" + TermMark + "one"
	procs := map[string][2][]string{
		"18": {{tty}, {"/bin/bash"}},
		"19": {{tty}, {"sleep", "600"}},
	}
	n, err := hangUpIn(procsWith(t, procs), 42, tty, func(pid int) error {
		t.Errorf("the hangup went to %d", pid)
		return nil
	})
	if err != nil || n != 0 {
		t.Fatalf("the hangup reported %d, %v; want 0", n, err)
	}
}

// A session that is not on a terminal has no leader, and each of its
// processes gets the hangup, as before: a leader of another session in its
// table changes nothing.
func TestTheHangUpOfASessionWithoutATerminalReachesEachOfItsProcesses(t *testing.T) {
	const pipe = "MARK=term_one"
	procs := map[string][2][]string{
		"18": {{pipe}, {"/bin/bash"}},
		"19": {{pipe}, {"sleep", "600"}},
		"20": {{"MARK=" + TermMark + "x"}, {leaderPath, "term", "--", "/bin/sh"}},
	}
	var killed []int
	n, err := hangUpIn(procsWith(t, procs), 42, pipe, func(pid int) error {
		killed = append(killed, pid)
		return nil
	})
	slices.Sort(killed)
	if err != nil || n != 2 || !slices.Equal(killed, []int{18, 19}) {
		t.Fatalf("the hangup went to %v (%d, %v), want 18 and 19", killed, n, err)
	}
}

// After a hangup the group that has the foreground when the leader ends
// gets nothing: Linux signals the group that had it at the hangup. Here a
// nested shell, 70, took the terminal back from its job, which the hangup
// ended. The shell reads the end of the terminal and ends, and its job in
// the background, 81, runs on. A stopped group still gets its signals.
func TestAfterAHangUpTheForegroundOfTheEndGetsNothing(t *testing.T) {
	procs := []proc{
		{pid: 50, ppid: 0, pgrp: 50, sid: 50, tty: 34816, tpgid: 70, state: 'S'},
		{pid: 70, ppid: 1, pgrp: 70, sid: 50, tty: 34816, tpgid: 70, state: 'S'},
		{pid: 81, ppid: 70, pgrp: 81, sid: 50, tty: 34816, tpgid: 70, state: 'S'},
		{pid: 90, ppid: 1, pgrp: 90, sid: 50, tty: 34816, tpgid: 70, state: 'T'},
	}
	hup, hupCont := afterLeader(procs, tty50, true)
	if len(hup) != 0 || !slices.Equal(hupCont, []int{90}) {
		t.Fatalf("SIGHUP went to %v and SIGHUP with SIGCONT to %v; want SIGHUP and SIGCONT to the orphaned group, 90, alone", hup, hupCont)
	}
	if hup, _ := afterLeader(procs, tty50, false); !slices.Equal(hup, []int{70}) {
		t.Fatalf("without a hangup SIGHUP went to %v, want the foreground, 70", hup)
	}
}

// linuxTSTP is SIGTSTP of Linux, whose status files the helper reads.
const linuxTSTP = syscall.Signal(20)

// The pending stop signal is the record of a stop that came before: a
// stopped process takes no signal, so the stop signal of the terminal waits
// in it, and in no process that it stopped.
func TestAStopOfTheTerminalContinuesOnlyWhatItStopped(t *testing.T) {
	tstp := uint64(1) << (uint(linuxTSTP) - 1)
	cases := []struct {
		name  string
		st    sigState
		first bool
		want  int
	}{
		{"stopped before, the stop waits in it", sigState{state: 'T', pending: tstp}, true, stoppedBefore},
		{"stopped by the stop", sigState{state: 'T'}, true, stoppedNow},
		{"about to stop", sigState{state: 'S', pending: tstp}, true, stoppedNow},
		{"in the middle of its stop", sigState{state: 'R'}, true, notYet},
		{"ignores the stop", sigState{state: 'S', ignored: tstp}, true, notStopped},
		{"stopped later with the stop still pending", sigState{state: 'T', pending: tstp}, false, stoppedNow},
	}
	for _, c := range cases {
		if got := stopOf(c.st, linuxTSTP, c.first, false); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

func TestTheSignalsOfAProcessReadTheStatusFile(t *testing.T) {
	raw := "Name:\tsleep\nState:\tT (stopped)\nSigQ:\t0/31503\nSigPnd:\t0000000000000000\nShdPnd:\t0000000000080000\nSigBlk:\t0000000000000000\nSigIgn:\t0000000000000004\nSigCgt:\t0000000000000000\n"
	st, err := parseSigState(raw)
	if err != nil {
		t.Fatal(err)
	}
	// SIGTSTP is 20 and SIGQUIT 3 on Linux, whose status files these are.
	if st.state != 'T' || st.pending != 1<<19 || st.ignored != 1<<2 {
		t.Fatalf("read %c, pending %x, ignored %x", st.state, st.pending, st.ignored)
	}
	if _, err := parseSigState("Name:\tsleep\nState:\tS (sleeping)\n"); err == nil {
		t.Fatal("a status file without the signals gave no error")
	}
}

// A hangup keeps the foreground and the processes of the session that wait
// for it: here the job 80 in the foreground of a nested shell, 70, under
// sh -c, 60, under the leader, 50. The job of the nested shell in the
// background, 81, and a job under nohup, 90, are not held. gVisor forgets
// the foreground once the leader ended, so the record comes from the
// hangup.
func TestAHangUpHoldsTheForegroundAndTheShellsThatWaitForIt(t *testing.T) {
	t50 := terminal{sid: 50, tty: 34816, self: 9}
	procs := []proc{
		{pid: 50, ppid: 1, pgrp: 50, sid: 50, tty: 34816, tpgid: 80, state: 'S', start: 100},
		{pid: 60, ppid: 50, pgrp: 60, sid: 50, tty: 34816, tpgid: 80, state: 'S', start: 200},
		{pid: 70, ppid: 60, pgrp: 70, sid: 50, tty: 34816, tpgid: 80, state: 'S', start: 300},
		{pid: 80, ppid: 70, pgrp: 80, sid: 50, tty: 34816, tpgid: 80, state: 'S', start: 400},
		{pid: 81, ppid: 70, pgrp: 81, sid: 50, tty: 34816, tpgid: 80, state: 'S', start: 410},
		{pid: 90, ppid: 50, pgrp: 90, sid: 50, tty: 34816, tpgid: 80, state: 'S', start: 500},
	}
	held := heldAt(procs, t50, 50, foreground(procs, t50))
	var pids []int
	for _, h := range held {
		pids = append(pids, h.pid)
	}
	slices.Sort(pids)
	if !slices.Equal(pids, []int{50, 60, 70, 80}) {
		t.Fatalf("the hangup held %v, want the foreground and the shells that wait for it, 50, 60, 70 and 80", pids)
	}
	// Later the leader, sh -c and the job ended. A new process of the
	// session got the number 60, and only 70 is still the process of before.
	later := []proc{
		{pid: 60, ppid: 70, pgrp: 60, sid: 50, tty: 34816, tpgid: 0, state: 'S', start: 900},
		{pid: 70, ppid: 1, pgrp: 70, sid: 50, tty: 34816, tpgid: 0, state: 'S', start: 300},
		{pid: 81, ppid: 70, pgrp: 81, sid: 50, tty: 34816, tpgid: 0, state: 'S', start: 410},
	}
	if left := stillHeld(later, t50, held); len(left) != 1 || left[0].pid != 70 {
		t.Fatalf("still held %v, want the nested shell, 70", left)
	}
}

// After the bound of a hangup, what was on the terminal at the hangup, and a
// child in the group of one, can get SIGKILL: here the leader, 50, its
// script job 51 in its group, and its child 52; not the job in the
// background, 53, in a group of its own, and not a process that left the
// terminal, 54, or that is a new process with the number of one, 55.
func TestTheCandidatesOfTheKillAreTheRecordAndItsChildrenInItsGroup(t *testing.T) {
	t50 := terminal{sid: 50, tty: 34816, self: 9}
	at := []proc{
		{pid: 50, ppid: 1, pgrp: 50, sid: 50, tty: 34816, tpgid: 50, state: 'S', start: 100},
		{pid: 51, ppid: 50, pgrp: 50, sid: 50, tty: 34816, tpgid: 50, state: 'S', start: 110},
		{pid: 55, ppid: 50, pgrp: 50, sid: 50, tty: 34816, tpgid: 50, state: 'S', start: 150},
	}
	held := heldAt(at, t50, 50, foreground(at, t50))
	later := []proc{
		{pid: 50, ppid: 1, pgrp: 50, sid: 50, tty: 34816, tpgid: 0, state: 'S', start: 100},
		{pid: 51, ppid: 50, pgrp: 50, sid: 50, tty: 34816, tpgid: 0, state: 'S', start: 110},
		{pid: 52, ppid: 51, pgrp: 50, sid: 50, tty: 34816, tpgid: 0, state: 'S', start: 120},
		{pid: 53, ppid: 50, pgrp: 53, sid: 50, tty: 34816, tpgid: 0, state: 'S', start: 130},
		{pid: 54, ppid: 50, pgrp: 50, sid: 54, tty: 0, tpgid: -1, state: 'S', start: 140},
		{pid: 55, ppid: 1, pgrp: 50, sid: 50, tty: 34816, tpgid: 0, state: 'S', start: 999},
	}
	got := candidatesAt(later, t50, held)
	slices.Sort(got)
	if !slices.Equal(got, []int{50, 51, 52}) {
		t.Fatalf("the candidates are %v, want 50, 51 and 52", got)
	}
}

// A process holds the terminal where one of its descriptors is the end of
// the terminal that the program has, or /dev/tty. nohup takes its program
// off the terminal.
func TestAProcessHoldsTheTerminalByItsDescriptors(t *testing.T) {
	if !holdsTerminal([]string{"/dev/null", "/dev/pts/3"}, "/dev/pts/3") {
		t.Fatal("a reader of the terminal does not hold it")
	}
	if !holdsTerminal([]string{"/dev/tty"}, "/dev/pts/3") {
		t.Fatal("a process with /dev/tty open does not hold the terminal")
	}
	if holdsTerminal([]string{"/dev/null", "/root/nohup.out", "pipe:[42]", "/dev/pts/4"}, "/dev/pts/3") {
		t.Fatal("a process under nohup, or on another terminal, holds the terminal")
	}
}

// The start time of a process, field 22 of its stat file, tells it from a
// later process with its number.
func TestTheStartTimeOfAProcessReadsTheStatFile(t *testing.T) {
	p, ok := parseStat(1, []byte("1 (x) S 0 1 1 0 -1 4194560 0 0 0 0 0 0 0 0 20 0 1 0 12345 100"))
	if !ok || p.start != 12345 {
		t.Fatalf("read %+v, %v; want the start time 12345", p, ok)
	}
}

// The program whose stop waitid gave is continued, also when the stop
// signal waits on it again: a second Ctrl-Z in one moment is not a stop
// from before. The helper left the program stopped for good.
func TestASecondCtrlZDoesNotLeaveTheProgramStopped(t *testing.T) {
	tstp := uint64(1) << (uint(linuxTSTP) - 1)
	if got := stopOf(sigState{state: 'T', pending: tstp}, linuxTSTP, true, true); got != stoppedNow {
		t.Fatalf("the program with a second stop pending: %d, want %d, continued", got, stoppedNow)
	}
}
