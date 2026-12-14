package guest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The groups of a terminal whose leader is gone, as the kernel of Linux
// signals them. The process table is the one a shell leaves: session 100,
// whose leader ended; a job in the foreground and one in the background; a
// job that left for a session of its own; and the leader of the terminal,
// the helper, which stays out of it.
func TestTheForegroundOfATerminalGetsTheHangUpWhenItsLeaderIsGone(t *testing.T) {
	procs := []proc{
		{pid: 50, ppid: 0, pgrp: 50, sid: 50, tty: 34816, tpgid: 105, state: 'S'},
		{pid: 101, ppid: 1, pgrp: 101, sid: 100, tty: 34816, tpgid: 105, state: 'S'},
		{pid: 105, ppid: 1, pgrp: 105, sid: 100, tty: 34816, tpgid: 105, state: 'S'},
		{pid: 106, ppid: 105, pgrp: 105, sid: 100, tty: 34816, tpgid: 105, state: 'S'},
		{pid: 110, ppid: 1, pgrp: 110, sid: 110, tty: 0, tpgid: -1, state: 'S'},
	}
	hup, hupCont := afterLeader(procs, 100, 50)
	if !slices.Equal(hup, []int{105}) || len(hupCont) != 0 {
		t.Fatalf("SIGHUP went to the groups %v and SIGHUP with SIGCONT to %v; want SIGHUP to the foreground, 105, alone", hup, hupCont)
	}
}

// A group with a stopped process gets SIGHUP and then SIGCONT once nobody of
// the session outside the group is left to continue it, and not before.
func TestAStoppedGroupGetsTheHangUpOnceItIsOrphaned(t *testing.T) {
	procs := []proc{
		// Orphaned: its parent is the first process of the sandbox.
		{pid: 120, ppid: 1, pgrp: 120, sid: 100, tty: 34816, tpgid: 0, state: 'T'},
		// Held: its parent, a shell of the same session in another group,
		// still runs and can continue it.
		{pid: 130, ppid: 131, pgrp: 130, sid: 100, tty: 34816, tpgid: 0, state: 'T'},
		{pid: 131, ppid: 1, pgrp: 131, sid: 100, tty: 34816, tpgid: 0, state: 'S'},
		// Stopped, but in another session.
		{pid: 140, ppid: 1, pgrp: 140, sid: 140, tty: 0, tpgid: -1, state: 'T'},
	}
	hup, hupCont := afterLeader(procs, 100, 50)
	if len(hup) != 0 || !slices.Equal(hupCont, []int{120}) {
		t.Fatalf("SIGHUP went to %v and SIGHUP with SIGCONT to %v; want SIGHUP and SIGCONT to the orphaned group 120 alone", hup, hupCont)
	}
}

// Where the kernel already signalled the groups, as Linux does for a leader
// of its own, the processes no longer have the terminal and nothing is sent
// twice. So is a terminal whose foreground is the leader's own group.
func TestNothingIsSentWhereNoGroupHasTheTerminal(t *testing.T) {
	kernelDidIt := []proc{
		{pid: 101, ppid: 1, pgrp: 101, sid: 100, tty: 0, tpgid: -1, state: 'S'},
	}
	if hup, hupCont := afterLeader(kernelDidIt, 100, 50); len(hup)+len(hupCont) != 0 {
		t.Fatalf("SIGHUP went to %v and %v of a session whose processes have no terminal", hup, hupCont)
	}
	ownGroup := []proc{
		{pid: 50, ppid: 0, pgrp: 50, sid: 50, tty: 34816, tpgid: 50, state: 'S'},
		{pid: 51, ppid: 1, pgrp: 51, sid: 50, tty: 34816, tpgid: 50, state: 'S'},
	}
	if hup, hupCont := afterLeader(ownGroup, 50, 50); len(hup)+len(hupCont) != 0 {
		t.Fatalf("SIGHUP went to %v and %v; the foreground is the group of the leader of the terminal", hup, hupCont)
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
