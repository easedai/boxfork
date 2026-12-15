package guest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// The rules of a terminal, as Linux keeps them for a terminal whose far end
// is a person (decision 45):
//
//   - The far end goes away: the window closes, the connection breaks. The
//     leader of the session on the terminal gets SIGHUP and then SIGCONT,
//     and the group in the foreground at that moment gets SIGHUP. The
//     terminal is dead from then on: a program that reads it reads its end.
//     A shell sends SIGHUP to each job that it did not disown, and ends.
//   - The leader of the session ends, for any reason. The process group in
//     the foreground of the terminal gets SIGHUP, and a process group of
//     the session that has a stopped process and no parent in the session
//     outside the group gets SIGHUP and then SIGCONT.
//   - A stop signal of the terminal (SIGTSTP, SIGTTIN, SIGTTOU) does not
//     stop a group that has no parent in the session outside the group: a
//     program that leads the session stops only where a shell can continue
//     it.
//
// Nothing else gets a signal: a job in the background of a shell that
// exits, a job that the shell disowned, a program under nohup, and a
// program in a session of its own (setsid, tmux, screen) carry on.
//
// The engines do not all keep these rules. A real terminal of Linux keeps
// them where the daemon holds its far end, as the process isolation mode
// does. Docker holds the far end of the terminal of an exec in its own
// process and keeps it open after the client goes away, and the kernel of
// gVisor does not signal the foreground when the leader of a session ends.
// So the helper keeps them: `guest term` leads the session of the
// terminal of an exec on Docker, and `guest session` keeps them for the
// terminal that it gives its program on Kubernetes.
//
// The helper signals processes and not numbers. A process group gets a
// signal through the processes in it that the helper reads at that moment,
// each one alive, in the session and with the terminal as its controlling
// terminal: the number of a group whose processes ended can belong to a
// new process.

// TermUsage is the usage line of the term command.
const TermUsage = "usage: guest term -- <command> [argument...]"

// leaderWait bounds the life of a leader of the helper after a hangup. It
// waits that long for its program, so that the groups of the terminal get
// what the end of a leader gives them, and then ends. On Docker the end of
// the leader ends the exec, and Docker then closes the far end of the
// terminal: a program that ignores SIGHUP and reads the terminal then reads
// its end, as on Linux.
const leaderWait = 2 * time.Second

// leaderPath is the helper as a terminal leader runs: the hangup knows a
// leader by its command line. Tests set the test binary.
var leaderPath = Path

// isTermLeader reports whether a command line, as /proc/<pid>/cmdline
// holds it, is that of a terminal leader of the helper: `guest term`, or
// the second image of `guest session` for a program with a terminal.
func isTermLeader(cmdline []byte) bool {
	args := bytes.Split(bytes.TrimSuffix(cmdline, []byte{0}), []byte{0})
	if len(args) < 2 || string(args[0]) != leaderPath {
		return false
	}
	switch string(args[1]) {
	case "term":
		return true
	case "session":
		return len(args) == 3 && string(args[2]) == "term"
	}
	return false
}

// runTerm implements `guest term -- <command>`: an exec of Docker on a
// terminal runs it, and it runs the command as its child on that terminal,
// in a process group of its own and in the foreground. The helper stays the
// leader of the session and keeps the rules of the terminal for it:
//
//   - On SIGHUP, which the hangup of the daemon sends when the client of the
//     session went away, it hangs the terminal up (termLeader.hangUp). It then
//     waits for the command for leaderWait at most, and ends.
//   - When the command ends, the groups of the terminal get what they get
//     when the leader of a session ends.
//   - A stop of the command by a stop signal of the terminal is continued.
//
// It ends with the status of the command: 128 and the number of the signal
// for a command that a signal ended, as a shell gives it.
func runTerm(args []string, errOut io.Writer) int {
	if len(args) < 2 || args[0] != "--" || args[1] == "" {
		fmt.Fprintln(errOut, TermUsage)
		return 2
	}
	argv := args[1:]
	path, code, err := programPath(argv[0])
	if err != nil {
		fmt.Fprintf(errOut, "guest term: %s: %v\n", argv[0], err)
		return code
	}
	self := os.Getpid()
	l := &termLeader{t: terminal{dir: "/proc", sid: self, self: self}}
	cmd := exec.Command(path, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// The terminal is descriptor 0 of the command. The command leads a group
	// of its own in the foreground, as a shell puts a job there.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Foreground: true, Ctty: 0}
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(errOut, "guest term: %s: %v\n", argv[0], err)
		return 126
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-hup:
			l.hangUp(cmd.Process)
			select {
			case <-done:
			case <-time.After(leaderWait):
				takeForeground()
				os.Exit(128 + int(syscall.SIGHUP))
			}
		case <-done:
		}
	}()
	err = waitProgram(cmd, func(sig syscall.Signal) { l.continueGroup(cmd.Process.Pid, sig) }, l.leaderGone)
	close(done)
	code = exitCode(cmd.ProcessState, err)
	takeForeground()
	return code
}

// programPath finds a program as a shell does: on the PATH for a name
// without a slash. A failure gives the status a shell gives: 127 for a
// program that is not there, and 126 for one that cannot run.
func programPath(name string) (string, int, error) {
	p, err := exec.LookPath(name)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return "", 127, err
		}
		return "", 126, err
	}
	return p, 0, nil
}

// exitCode is the status of a program that ended, as a shell gives it.
func exitCode(st *os.ProcessState, err error) int {
	if st == nil {
		return 126
	}
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return st.ExitCode()
}

// takeForeground gives the terminal on descriptor 0 to the group of this
// process before it ends. A kernel that signals the foreground when the
// leader of a session ends, as Linux does, then signals this group alone:
// the groups of the terminal got their signal from leaderGone already.
func takeForeground() {
	// The group of this process is in the background, and a change of the
	// foreground from there stops the group with SIGTTOU unless the signal
	// is ignored.
	signal.Ignore(syscall.SIGTTOU)
	pgrp := int32(syscall.Getpgrp())
	syscall.Syscall(syscall.SYS_IOCTL, 0, uintptr(syscall.TIOCSPGRP), uintptr(unsafe.Pointer(&pgrp)))
}

// terminal is what a leader of the helper knows of the terminal that it
// keeps the rules for: the session on it, which is the process ID of its
// leader; the terminal itself, as tty_nr of /proc/<pid>/stat gives it; and
// the caller, which gets nothing.
type terminal struct {
	dir            string
	sid, tty, self int
}

// ttyOf is the controlling terminal of a process, 0 for none or for a
// process that is gone.
func ttyOf(dir string, pid int) int {
	raw, err := os.ReadFile(filepath.Join(dir, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0
	}
	p, _ := parseStat(pid, raw)
	return p.tty
}

// termLeader is a leader of the helper: the terminal that it keeps the
// rules for, and whether the far end of that terminal went away. Its hangup
// and the end of its program come from two goroutines.
type termLeader struct {
	mu     sync.Mutex
	t      terminal
	hungUp bool
	// held is what the hangup found in the foreground, and the processes
	// of the session that wait for it: see heldAt.
	held []heldProc
}

// terminal gives the terminal, read where it is not known yet. A leader
// that leads the session itself reads its own: the engine can give it the
// terminal after the leader started, as gVisor does.
func (l *termLeader) terminal() (terminal, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.t.tty == 0 && l.t.sid == l.t.self {
		l.t.tty = ttyOf(l.t.dir, l.t.self)
	}
	return l.t, l.hungUp
}

// hangUp is what the kernel does when the far end of the terminal goes
// away: the leader of the session gets SIGHUP and then SIGCONT, and so does
// the group in the foreground at that moment. A nested shell in the
// foreground then ends its job in the foreground, and a parent of it that
// passes SIGHUP on to nobody does not keep it running.
func (l *termLeader) hangUp(leader *os.Process) {
	t, _ := l.terminal()
	l.mu.Lock()
	l.hungUp = true
	l.mu.Unlock()
	// The foreground first: a shell that gets SIGHUP gives the terminal back
	// to its own group before it ends, and the job that had it would be
	// missed.
	var fg []int
	if procs, err := procTable(t.dir); err == nil {
		fg = foreground(procs, t)
		l.mu.Lock()
		l.held = heldAt(procs, t, leader.Pid, fg)
		l.mu.Unlock()
	}
	// Through the process, which knows when it was collected: its number is
	// then nobody's to signal.
	leader.Signal(syscall.SIGHUP)
	leader.Signal(syscall.SIGCONT)
	for _, pid := range fg {
		if pid != leader.Pid {
			syscall.Kill(pid, syscall.SIGHUP)
			syscall.Kill(pid, syscall.SIGCONT)
		}
	}
}

// heldProc is a process that a hangup found, with its start time: a later
// process with its number is not it.
type heldProc struct {
	pid   int
	start uint64
}

// heldAt gives the leader of the terminal, the processes of the group in
// the foreground at a hangup, fg, and each process of the session that is a
// parent of one of them: a nested shell, su, or a program that runs a
// shell, which wait for the foreground. A job in the background of a nested
// shell is not one of them.
func heldAt(procs []proc, t terminal, leader int, fg []int) []heldProc {
	byPID := make(map[int]proc, len(procs))
	for _, p := range procs {
		byPID[p.pid] = p
	}
	seen := map[int]bool{}
	var held []heldProc
	for _, start := range append([]int{leader}, fg...) {
		for pid := start; ; pid = byPID[pid].ppid {
			p, ok := byPID[pid]
			if !ok || p.sid != t.sid || !p.alive() || p.pid == t.self {
				break
			}
			if !seen[p.pid] {
				seen[p.pid] = true
				held = append(held, heldProc{pid: p.pid, start: p.start})
			}
		}
	}
	return held
}

// stillHeld gives the processes of held that are alive now, in the session
// and with the same start time.
func stillHeld(procs []proc, t terminal, held []heldProc) []heldProc {
	byPID := make(map[int]proc, len(procs))
	for _, p := range procs {
		byPID[p.pid] = p
	}
	var left []heldProc
	for _, h := range held {
		if p, ok := byPID[h.pid]; ok && p.alive() && p.sid == t.sid && p.start == h.start {
			left = append(left, h)
		}
	}
	return left
}

// heldLeft gives the processes that the hangup found and that are still
// there.
func (l *termLeader) heldLeft() []heldProc {
	t, _ := l.terminal()
	l.mu.Lock()
	held := l.held
	l.mu.Unlock()
	procs, err := procTable(t.dir)
	if err != nil {
		return nil
	}
	return stillHeld(procs, t, held)
}

// candidatesAt gives what can get SIGKILL after the bound of a hangup: each
// process of held that is still the process of the record, alive, in the
// session and on its terminal, and each child of one of them in its group,
// as a script without job control has, alive, in the session and on its
// terminal. A job in the background of a shell is in a group of its own.
func candidatesAt(procs []proc, t terminal, held []heldProc) []int {
	in := map[int]bool{}
	byPID := make(map[int]proc, len(procs))
	for _, p := range procs {
		byPID[p.pid] = p
	}
	onTty := func(p proc) bool {
		return p.alive() && p.sid == t.sid && t.tty != 0 && p.tty == t.tty && p.pid != t.self
	}
	for _, h := range held {
		if p, ok := byPID[h.pid]; ok && onTty(p) && p.start == h.start {
			in[p.pid] = true
		}
	}
	for grew := true; grew; {
		grew = false
		for _, p := range procs {
			if q, ok := byPID[p.ppid]; ok && !in[p.pid] && in[q.pid] && p.pgrp == q.pgrp && onTty(p) {
				in[p.pid] = true
				grew = true
			}
		}
	}
	var out []int
	for _, p := range procs {
		if in[p.pid] {
			out = append(out, p.pid)
		}
	}
	return out
}

// holdsTerminal says whether one of the descriptors of a process, as the
// links of /proc/<pid>/fd give them, is the terminal at replica, or the
// terminal of the process as /dev/tty.
func holdsTerminal(links []string, replica string) bool {
	for _, l := range links {
		if (replica != "" && l == replica) || l == "/dev/tty" {
			return true
		}
	}
	return false
}

// fdLinks reads where the descriptors of a process lead. A process that the
// helper cannot look at, of another user, gives an error.
func fdLinks(dir string, pid int) ([]string, error) {
	fdDir := filepath.Join(dir, strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil, err
	}
	var links []string
	for _, e := range entries {
		if l, err := os.Readlink(filepath.Join(fdDir, e.Name())); err == nil {
			links = append(links, l)
		}
	}
	return links, nil
}

// endHolders ends with SIGKILL, after the bound of a hangup, each candidate
// that holds the terminal open. On Linux the read of such a process gives
// the end of the terminal; gVisor gives no end. A process that nohup or
// setsid took off the terminal holds no descriptor of it, and stays, as a
// process that the helper cannot look at does.
func (l *termLeader) endHolders(replica string) {
	t, _ := l.terminal()
	l.mu.Lock()
	held := l.held
	l.mu.Unlock()
	procs, err := procTable(t.dir)
	if err != nil {
		return
	}
	for _, pid := range candidatesAt(procs, t, held) {
		if links, err := fdLinks(t.dir, pid); err == nil && holdsTerminal(links, replica) {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// leaderGone sends what the groups of the terminal get when the leader of
// its session ends: SIGHUP to the group in the foreground, and SIGHUP and
// then SIGCONT to each orphaned group with a stopped process.
//
// After a hangup the foreground got its signal at the hangup, as Linux
// gives it to the group that had the foreground then: a shell that took the
// terminal back since, such as a nested shell whose job ended, gets none,
// and its own jobs carry on.
//
// Where the kernel did this itself, as Linux does for a leader of its own,
// the processes no longer have the terminal or are no longer stopped when
// the caller reads the process table, and nothing is sent twice.
func (l *termLeader) leaderGone() {
	t, hungUp := l.terminal()
	procs, err := procTable(t.dir)
	if err != nil {
		return
	}
	hup, hupCont := afterLeader(procs, t, hungUp)
	for _, pid := range hup {
		syscall.Kill(pid, syscall.SIGHUP)
	}
	for _, pid := range hupCont {
		syscall.Kill(pid, syscall.SIGHUP)
		syscall.Kill(pid, syscall.SIGCONT)
	}
}

// continueGroup continues the processes of the group of pid that the stop
// signal sig of the terminal stopped, and no other: a process that somebody
// stopped before, with SIGSTOP for example, stays stopped. The program of a
// session leads a group with no parent in the session outside it on Linux,
// and Linux drops such a stop for it: no shell is there to continue the
// program. gVisor does not drop it, and on Docker the helper is that parent.
//
// The record of what the stop stopped is the signal itself: a process that
// was stopped already when sig came holds sig as pending, because a stopped
// process takes no signal, and a process that sig stopped took it. A
// process of the group that runs still and holds sig is about to stop, and
// SIGCONT drops the pending stop. The helper passes no input on Docker, so
// a record of the input cannot say this there.
func (l *termLeader) continueGroup(pid int, sig syscall.Signal) {
	t, _ := l.terminal()
	before := map[int]bool{}
	done := map[int]bool{}
	// A process that runs still and does not hold sig can be in the middle
	// of its stop: it is read again for a short time.
	for pass := 0; pass < stopPasses; pass++ {
		if pass > 0 {
			time.Sleep(stopPass)
		}
		procs, err := procTable(t.dir)
		if err != nil {
			return
		}
		pgrp := -1
		for _, p := range procs {
			if p.pid == pid {
				pgrp = p.pgrp
			}
		}
		left := false
		for _, p := range onTerminal(procs, t) {
			if p.pgrp != pgrp || done[p.pid] || before[p.pid] {
				continue
			}
			st, err := readSigState(t.dir, p.pid)
			if err != nil {
				continue
			}
			switch stopOf(st, sig, pass == 0, p.pid == pid) {
			case stoppedBefore:
				before[p.pid] = true
			case stoppedNow:
				syscall.Kill(p.pid, syscall.SIGCONT)
				done[p.pid] = true
			case notYet:
				left = true
			}
		}
		if !left {
			return
		}
	}
}

// stopPasses reads of the group, stopPass apart, look for a process that is
// in the middle of its stop.
const (
	stopPasses = 4
	stopPass   = 25 * time.Millisecond
)

// sigState is what /proc/<pid>/status says of the signals of a process.
type sigState struct {
	state            byte
	pending, ignored uint64
}

// readSigState reads the state, the pending signals of the process and of
// its first thread, and the ignored signals.
func readSigState(dir string, pid int) (sigState, error) {
	raw, err := os.ReadFile(filepath.Join(dir, strconv.Itoa(pid), "status"))
	if err != nil {
		return sigState{}, err
	}
	return parseSigState(string(raw))
}

func parseSigState(raw string) (sigState, error) {
	var st sigState
	seen := 0
	for _, line := range strings.Split(raw, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch key {
		case "State":
			if value != "" {
				st.state = value[0]
				seen++
			}
		case "SigPnd", "ShdPnd", "SigIgn":
			mask, err := strconv.ParseUint(value, 16, 64)
			if err != nil {
				return st, fmt.Errorf("%s of a status file: %w", key, err)
			}
			if key == "SigIgn" {
				st.ignored = mask
			} else {
				st.pending |= mask
			}
			seen++
		}
	}
	if seen != 4 {
		return st, errors.New("a status file without State, SigPnd, ShdPnd and SigIgn")
	}
	return st, nil
}

// The verdicts of stopOf.
const (
	notStopped = iota
	stoppedBefore
	stoppedNow
	notYet
)

// stopOf says what the stop signal sig of the terminal did to a process. On
// the first read a stopped process that holds sig was stopped before it
// came. A process that runs and holds sig is about to stop for it. A
// process that runs without sig either took it in its own way or is in the
// middle of its stop, which a later read shows.
//
// reported is the process whose stop waitid gave for sig: that stop came
// from the terminal, and sig can be pending on it again, as after two
// Ctrl-Z in one moment.
func stopOf(st sigState, sig syscall.Signal, first, reported bool) int {
	bit := uint64(1) << (uint(sig) - 1)
	if st.ignored&bit != 0 {
		return notStopped
	}
	pending := st.pending&bit != 0
	stopped := st.state == 'T'
	switch {
	case reported && stopped:
		return stoppedNow
	case stopped && pending && first:
		return stoppedBefore
	case stopped && pending:
		// It stopped meanwhile, and sig is still pending: SIGCONT drops it.
		return stoppedNow
	case stopped:
		return stoppedNow
	case pending:
		return stoppedNow
	default:
		return notYet
	}
}

// proc is what the rules of a terminal read of one process, from the stat
// file of /proc.
type proc struct {
	pid, ppid, pgrp, sid, tty, tpgid int
	state                            byte
	// start is the start time of the process, field 22; 0 where the file
	// does not give it.
	start uint64
}

// alive says whether the process runs or is stopped: an ended process
// that waits to be collected is not, and its number is the only thing
// left of it.
func (p proc) alive() bool { return p.state != 'Z' && p.state != 'X' }

// procTable reads each process under dir.
func procTable(dir string) ([]proc, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var procs []proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name(), "stat"))
		if err != nil {
			// It ended between the listing and the read.
			continue
		}
		if p, ok := parseStat(pid, raw); ok {
			procs = append(procs, p)
		}
	}
	return procs, nil
}

// parseStat reads "pid (name) S ppid pgrp session tty_nr tpgid ...". The
// name may hold spaces and brackets, so the fields are what follows the
// last closing bracket.
func parseStat(pid int, raw []byte) (proc, bool) {
	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return proc{}, false
	}
	f := bytes.Fields(raw[i+1:])
	if len(f) < 6 || len(f[0]) != 1 {
		return proc{}, false
	}
	n := make([]int, 5)
	for k := range n {
		v, err := strconv.Atoi(string(f[k+1]))
		if err != nil {
			return proc{}, false
		}
		n[k] = v
	}
	p := proc{pid: pid, state: f[0][0], ppid: n[0], pgrp: n[1], sid: n[2], tty: n[3], tpgid: n[4]}
	if len(f) > 19 {
		p.start, _ = strconv.ParseUint(string(f[19]), 10, 64)
	}
	return p, true
}

// onTerminal gives the processes of the session of t that are alive and
// have its terminal as their controlling terminal, except the caller: the
// leader of the helper on Docker is on its terminal too.
func onTerminal(procs []proc, t terminal) []proc {
	var on []proc
	for _, p := range procs {
		if t.tty != 0 && p.sid == t.sid && p.tty == t.tty && p.alive() && p.pid != t.self {
			on = append(on, p)
		}
	}
	return on
}

// foreground gives the processes of the group in the foreground of the
// terminal, as a process of the session on it says. The caller is not one
// of them, and the group of the caller holds nobody else.
func foreground(procs []proc, t terminal) []int {
	if t.tty == 0 {
		return nil
	}
	fg := 0
	for _, p := range procs {
		if p.sid == t.sid && p.tty == t.tty && p.alive() && p.tpgid > 0 {
			fg = p.tpgid
			break
		}
	}
	var pids []int
	for _, p := range onTerminal(procs, t) {
		if p.pgrp == fg {
			pids = append(pids, p.pid)
		}
	}
	return pids
}

// afterLeader decides which processes of the terminal get a signal now
// that the leader of its session is gone: hup gets SIGHUP, and hupCont
// SIGHUP and then SIGCONT. The caller gets nothing, and after a hangup the
// foreground of now gets nothing: the foreground of the hangup got its
// signal then.
func afterLeader(procs []proc, t terminal, hungUp bool) (hup, hupCont []int) {
	byPID := make(map[int]proc, len(procs))
	for _, p := range procs {
		byPID[p.pid] = p
	}
	on := onTerminal(procs, t)
	// A group is orphaned when no process of it has a parent in the session
	// outside the group: nobody of the session is left to continue it.
	stopped := map[int]bool{}
	held := map[int]bool{}
	for _, p := range on {
		if p.state == 'T' {
			stopped[p.pgrp] = true
		}
		if q, ok := byPID[p.ppid]; ok && q.alive() && q.sid == t.sid && q.pgrp != p.pgrp {
			held[p.pgrp] = true
		}
	}
	for _, p := range on {
		if stopped[p.pgrp] && !held[p.pgrp] {
			hupCont = append(hupCont, p.pid)
		}
	}
	if !hungUp {
		for _, pid := range foreground(procs, t) {
			if !slices.Contains(hupCont, pid) {
				hup = append(hup, pid)
			}
		}
	}
	slices.Sort(hup)
	slices.Sort(hupCont)
	return hup, hupCont
}
