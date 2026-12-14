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
	"syscall"
	"unsafe"
)

// The rules of a terminal, as Linux keeps them for a terminal whose far end
// is a person (decision 44):
//
//   - The far end goes away: the window closes, the connection breaks. The
//     leader of the session on the terminal gets SIGHUP and then SIGCONT.
//     A shell then sends SIGHUP to each job that it did not disown, and
//     ends.
//   - The leader of the session ends, for any reason. The process group in
//     the foreground of the terminal gets SIGHUP, and a process group of
//     the session that has a stopped process and no parent in the session
//     outside the group gets SIGHUP and then SIGCONT.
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

// TermUsage is the usage line of the term command.
const TermUsage = "usage: guest term -- <command> [argument...]"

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
//     session went away, the command gets SIGHUP and then SIGCONT.
//   - When the command ends, the groups of the terminal get what they get
//     when the leader of a session ends.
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
		for {
			select {
			case <-hup:
				// The far end of the terminal went away: the leader of the
				// session gets SIGHUP and then SIGCONT, as from the kernel.
				cmd.Process.Signal(syscall.SIGHUP)
				cmd.Process.Signal(syscall.SIGCONT)
			case <-done:
				return
			}
		}
	}()
	err = cmd.Wait()
	close(done)
	code = exitCode(cmd.ProcessState, err)
	self := os.Getpid()
	leaderGone("/proc", self, self)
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

// leaderGone sends what the groups of a terminal get when the leader of its
// session ends: SIGHUP to the group in the foreground, and SIGHUP and then
// SIGCONT to each orphaned group with a stopped process. sid is the
// session, which is the process ID of its leader; self is the caller,
// whose own group is left alone.
//
// Where the kernel did this itself, as Linux does for a leader of its own,
// the groups are no longer on the terminal or no longer stopped when the
// caller reads the process table, and nothing is sent twice.
func leaderGone(dir string, sid, self int) {
	procs, err := procTable(dir)
	if err != nil {
		return
	}
	hup, hupCont := afterLeader(procs, sid, self)
	for _, g := range hup {
		syscall.Kill(-g, syscall.SIGHUP)
	}
	for _, g := range hupCont {
		syscall.Kill(-g, syscall.SIGHUP)
		syscall.Kill(-g, syscall.SIGCONT)
	}
}

// proc is what the rules of a terminal read of one process, from the stat
// file of /proc.
type proc struct {
	pid, ppid, pgrp, sid, tty, tpgid int
	state                            byte
}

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
	return proc{pid: pid, state: f[0][0], ppid: n[0], pgrp: n[1], sid: n[2], tty: n[3], tpgid: n[4]}, true
}

// afterLeader decides which groups of session sid get a signal now that
// its leader is gone: hup gets SIGHUP, and hupCont SIGHUP and then
// SIGCONT. The group of self gets nothing.
func afterLeader(procs []proc, sid, self int) (hup, hupCont []int) {
	byPID := make(map[int]proc, len(procs))
	own := -1
	for _, p := range procs {
		byPID[p.pid] = p
		if p.pid == self {
			own = p.pgrp
		}
	}
	// The foreground: a process of the session that still has the terminal
	// says which group has it.
	fg := 0
	for _, p := range procs {
		if p.sid == sid && p.tty != 0 && p.tpgid > 0 {
			fg = p.tpgid
			break
		}
	}
	// A group is orphaned when no process of it has a parent in the session
	// outside the group: nobody of the session is left to continue it.
	stopped := map[int]bool{}
	held := map[int]bool{}
	for _, p := range procs {
		if p.sid != sid || p.pgrp == own {
			continue
		}
		if p.state == 'T' {
			stopped[p.pgrp] = true
		}
		if q, ok := byPID[p.ppid]; ok && q.sid == sid && q.pgrp != p.pgrp {
			held[p.pgrp] = true
		}
	}
	for g := range stopped {
		if !held[g] {
			hupCont = append(hupCont, g)
		}
	}
	slices.Sort(hupCont)
	if fg > 0 && fg != own && !slices.Contains(hupCont, fg) {
		hup = append(hup, fg)
	}
	return hup, hupCont
}
