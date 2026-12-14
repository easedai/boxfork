#!/usr/bin/env python3
# Drives "boxfork shell" through a real pseudo-terminal, so that
# scripts/proof/shell.sh can check what a person at a terminal sees. It does
# no checks of its own: it prints lines of "<key>=<value>" on its standard
# output, and shell.sh checks them.
#
#   BOXFORK_URL=http://127.0.0.1:7070 BOXFORK_API_KEY=abx_... \
#     python3 -I shell_pty.py <check> <sandbox>
#
# The checks are size, notty, errfile, closedout, resize, winch, interrupt,
# restore, exitcode, killed, jobs_exit, jobs_gone, jobs_shellkill,
# nested_sh, nested_su, hupless, ctrlz_program, ctrlz_shell and writer. The
# client runs in a session of its own with the pseudo-terminal
# as its controlling terminal, as it does for a person, so a change of the
# size gives it SIGWINCH from the kernel.
#
# Needs the boxfork command, in $BOXFORK or on the path. Exits 1 if a check
# could not be carried out, and says why on its standard error.

import fcntl
import os
import pty
import re
import select
import shutil
import struct
import subprocess
import sys
import tempfile
import termios
import time

BOXFORK = os.environ.get("BOXFORK", "boxfork")
# Each wait is bounded: a check that hangs is a failure, not a run that
# never ends.
WAIT = float(os.environ.get("PTY_WAIT", "60"))
# A prompt of sh or bash at the end of what the terminal showed.
PROMPT = r"[$#] [^\n]*$"


def set_size(fd, cols, rows):
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", rows, cols, 0, 0))


def own_terminal():
    """Make this process a session of its own, on the terminal it was given.

    It runs in the child, between the fork and the program, so that the
    pseudo-terminal is the client's controlling terminal. The kernel then
    gives it SIGWINCH when the terminal changes size.
    """
    os.setsid()
    fcntl.ioctl(0, termios.TIOCSCTTY, 0)


class Session:
    """One "boxfork shell" on a pseudo-terminal of its own."""

    def __init__(self, args, cols, rows, keep_slave=False):
        self.master, self.slave = pty.openpty()
        set_size(self.slave, cols, rows)
        self.proc = subprocess.Popen(
            [BOXFORK, "shell"] + args,
            stdin=self.slave, stdout=self.slave, stderr=self.slave,
            close_fds=True, preexec_fn=own_terminal,
        )
        if not keep_slave:
            # With the slave closed here, a read of the master ends when the
            # client does.
            os.close(self.slave)
            self.slave = -1
        self.seen = ""

    def add(self, chunk):
        """Keep what the terminal showed, with every line ending as "\\n".

        A terminal ends a line with a carriage return and a line feed, and
        it uses a carriage return of its own to go back to the start of a
        line. Both become a line feed here, so that a check can look for a
        line the sandbox printed.
        """
        text = chunk.decode("utf-8", "replace")
        self.seen += text.replace("\r\n", "\n").replace("\r", "\n")

    def send(self, text):
        os.write(self.master, text.encode())

    def line(self, text):
        self.send(text + "\n")

    def read_until(self, pattern, wait=None):
        """Read until the pattern is in what the terminal showed."""
        rx = re.compile(pattern)
        end = time.monotonic() + (WAIT if wait is None else wait)
        while not rx.search(self.seen):
            left = end - time.monotonic()
            if left <= 0:
                raise TimeoutError("waited for %r; the terminal showed %r" % (pattern, self.seen[-800:]))
            ready, _, _ = select.select([self.master], [], [], min(left, 0.5))
            if not ready:
                continue
            try:
                chunk = os.read(self.master, 65536)
            except OSError:
                chunk = b""
            if not chunk:
                raise TimeoutError("the terminal ended before %r; it showed %r" % (pattern, self.seen[-800:]))
            self.add(chunk)
        return self.seen

    def drain(self, seconds):
        """Read whatever arrives for a moment."""
        end = time.monotonic() + seconds
        while time.monotonic() < end:
            ready, _, _ = select.select([self.master], [], [], 0.1)
            if not ready:
                continue
            try:
                chunk = os.read(self.master, 65536)
            except OSError:
                return
            if not chunk:
                return
            self.add(chunk)

    def wait(self, wait=None):
        """Wait for the client to end and return its exit status."""
        end = time.monotonic() + (WAIT if wait is None else wait)
        while self.proc.poll() is None:
            if time.monotonic() > end:
                self.proc.kill()
                self.proc.wait()
                raise TimeoutError("boxfork shell did not end; it showed %r" % self.seen[-800:])
            self.drain(0.2)
        self.drain(0.5)
        return self.proc.returncode

    def close(self):
        if self.proc.poll() is None:
            self.proc.kill()
            self.proc.wait()
        for fd in (self.master, self.slave):
            if fd < 0:
                continue
            try:
                os.close(fd)
            except OSError as err:
                # The purpose here is that the descriptor is closed, and a
                # descriptor that is closed already meets it.
                sys.stderr.write("closing a terminal: %s\n" % err)


def marked(key, value):
    """A command of the shell that prints the line "<key>:<value>".

    printf joins the key and the colon in the sandbox, so the echo of the
    command, which the terminal shows first, never holds the line.
    """
    return 'printf "%%s:%%s\\n" %s "%s"' % (key, value)


def read_marked(session, key):
    """Wait for the whole line "<key>:<value>" and return the last value.

    The line is looked for wherever it starts. A shell draws its prompt and
    the line it was given again when the size of its terminal changes, also
    in the moment it takes that line, and what the command prints then
    follows the line drawn again, with no line break between them.
    """
    rx = re.escape(key) + r":([^\n]*)\n"
    session.read_until(rx)
    return re.findall(rx, session.seen)[-1].rstrip(" \t")


def ask(session, key, command):
    """Have the shell print one marked line, and return its value.

    What the terminal showed before is forgotten first, so that the answer
    is this one and not an answer of the same shape from an earlier ask.
    """
    session.seen = ""
    session.line(marked(key, "$(%s)" % command))
    return read_marked(session, key)


def ask_until(session, key, command, want, tries=40, pause=0.5):
    """Ask again, a bounded number of times, until the answer is want."""
    got = ""
    for _ in range(tries):
        got = ask(session, key, command)
        if got == want:
            return got
        time.sleep(pause)
    return got


def out(key, value):
    print("%s=%s" % (key, value))


def check_size(sandbox):
    """The size the client asked for is the size inside, on a real terminal."""
    # This program's terminal is 80 by 24; the flags ask for another size,
    # and that is the size the sandbox must have.
    session = Session(["--cols", "100", "--rows", "40", sandbox], 80, 24)
    try:
        session.read_until(PROMPT)
        out("tty", ask(session, "T", "tty"))
        out("size", ask(session, "S", "stty size"))
        out("kernel", ask(session, "K", "uname -r"))
        out("term", ask(session, "E", "echo $TERM"))
        out("isatty", ask(session, "A", "test -t 0 && echo yes || echo no"))
        session.line("exit 0")
        out("status", session.wait())
    finally:
        session.close()


def check_resize(sandbox):
    """A change of the client's terminal reaches the sandbox."""
    # No size in the flags: the client reads it from its own terminal.
    session = Session([sandbox], 90, 30)
    try:
        session.read_until(PROMPT)
        out("before", ask(session, "S", "stty size"))
        set_size(session.master, 120, 45)
        # The kernel gives the client SIGWINCH; the sandbox has the new size
        # a moment later.
        out("after", ask_until(session, "S", "stty size", "45 120"))
        session.line("exit 0")
        out("status", session.wait())
    finally:
        session.close()


def check_winch(sandbox):
    """The program in the sandbox gets SIGWINCH itself."""
    session = Session([sandbox], 90, 30)
    try:
        session.read_until(PROMPT)
        # A shell that waits in a builtin runs its trap when the signal
        # arrives.
        session.line("trap '%s' WINCH; %s; while :; do read -t 1 x; done" % (marked("W", "$(stty size)"), marked("R", "ready")))
        read_marked(session, "R")
        set_size(session.master, 111, 41)
        out("winch", read_marked(session, "W"))
    finally:
        session.close()


def check_interrupt(sandbox):
    """Ctrl-C ends the program in the sandbox, not the client."""
    session = Session([sandbox], 100, 40)
    try:
        session.read_until(PROMPT)
        session.seen = ""
        # The program prints the mark itself. The shell gives the terminal to
        # the program before it starts it, so from the mark on, Ctrl-C goes
        # to the program. A mark that the shell prints before it starts the
        # program leaves a moment in which the key goes to the shell. Bash
        # then draws its prompt again without waiting for the program, the
        # program takes the terminal from it, and bash ends at its next read
        # of the terminal: the session ends with "exit".
        session.line("sh -c '%s; exec sleep 600'" % marked("B", "begin"))
        read_marked(session, "B")
        # A new prompt within seconds means the shell is back, so the sleep
        # of ten minutes is gone. Nothing is typed before that prompt: a
        # shell that handles the interrupt drops what was typed.
        session.seen = ""
        start = time.monotonic()
        session.send("\x03")
        session.read_until(PROMPT)
        out("back_in_seconds", "%.1f" % (time.monotonic() - start))
        out("client_running", "yes" if session.proc.poll() is None else "no")
        # The session still carries what is typed.
        out("alive", ask(session, "A", "echo alive"))
        session.line("exit 0")
        out("status", session.wait())
    finally:
        session.close()


def check_restore(sandbox):
    """The client puts the settings of its terminal back when it ends."""
    session = Session(["--cols", "100", "--rows", "40", sandbox], 80, 24, keep_slave=True)
    try:
        before = termios.tcgetattr(session.slave)
        session.read_until(PROMPT)
        during = termios.tcgetattr(session.slave)
        # The check means something only if raw mode was really entered: the
        # echo of the client's own terminal is off while the session is open.
        out("raw_during", "yes" if not during[3] & termios.ECHO else "no")
        session.line("exit 0")
        out("status", session.wait())
        after = termios.tcgetattr(session.slave)
        out("restored", "yes" if after == before else "no")
    finally:
        session.close()


def check_exitcode(sandbox):
    """The status of the client is the status of the program."""
    session = Session(["--cols", "100", "--rows", "40", sandbox], 80, 24)
    try:
        session.read_until(PROMPT)
        session.line("exit 42")
        out("status", session.wait())
    finally:
        session.close()


def check_killed(sandbox):
    """A sandbox that is killed under an open session ends it."""
    session = Session(["--cols", "100", "--rows", "40", sandbox], 80, 24)
    try:
        session.read_until(PROMPT)
        subprocess.run([BOXFORK, "kill", sandbox], check=True, stdout=subprocess.DEVNULL)
        out("status", session.wait(wait=60))
        # Either end is a clean one. The engine may still keep the exec of
        # the container it removed, and then it reports that the program was
        # killed; where it does not, the client says the session was cut
        # short. Both tell the person the session is over.
        if "ended before the program did" in session.seen:
            out("end", "cut-short")
        else:
            out("end", "killed")
    finally:
        session.close()


def check_notty(sandbox):
    """--no-tty at a keyboard leaves the terminal of the person alone.

    The program in the sandbox has no terminal, so the line discipline of
    the person must stay: it echoes what is typed, and Ctrl-D ends the
    input. "ssh -T" leaves the terminal alone for the same reason.
    """
    session = Session(["--no-tty", sandbox], 80, 24, keep_slave=True)
    try:
        before = termios.tcgetattr(session.slave)
        # A command of the shell that prints nothing. What the terminal
        # shows of it is thus the echo of the line discipline.
        session.send(": marker9\n")
        session.read_until("marker9", wait=20)
        during = termios.tcgetattr(session.slave)
        out("echo_during", "yes" if during[3] & termios.ECHO else "no")
        out("cooked_during", "yes" if during == before else "no")
        # Ctrl-D at the start of a line is the end of the input, which the
        # shell in the sandbox reads as the end of its own.
        session.send("\x04")
        out("status", session.wait(wait=30))
        out("restored", "yes" if termios.tcgetattr(session.slave) == before else "no")
    finally:
        session.close()


def check_err_file(sandbox):
    """The documented example at a keyboard: the error output in a file.

    "boxfork shell --no-tty <sandbox> -- make 2> errors.txt", typed as the
    guide and the CLI reference print it. The input of the client is a
    terminal and its error output is a file, so --no-tty is what keeps the
    two outputs of the program apart. The program here stands for make: it
    writes one line to each of its two outputs. Without the flag the session
    has a terminal, that terminal joins the two outputs, and the file stays
    empty.
    """
    work = tempfile.mkdtemp()
    out_path = os.path.join(work, "out.txt")
    err_path = os.path.join(work, "errors.txt")
    master, slave = pty.openpty()
    set_size(slave, 80, 24)
    before = termios.tcgetattr(slave)
    program = 'printf "O:%s\\n" out; printf "E:%s\\n" err >&2; exit 2'
    with open(out_path, "wb") as out_file, open(err_path, "wb") as err_file:
        proc = subprocess.Popen(
            [BOXFORK, "shell", "--no-tty", sandbox, "--", "/bin/sh", "-c", program],
            stdin=slave, stdout=out_file, stderr=err_file,
            close_fds=True, preexec_fn=own_terminal,
        )
    try:
        end = time.monotonic() + WAIT
        while proc.poll() is None:
            if time.monotonic() > end:
                raise TimeoutError("boxfork shell did not end")
            time.sleep(0.1)
        out("status", proc.returncode)
        out("raw_at_the_end", "no" if termios.tcgetattr(slave) == before else "yes")
        with open(err_path) as f:
            out("err", f.read().replace("\r", "").replace("\n", " ").strip())
        with open(out_path) as f:
            out("out", f.read().replace("\r", "").replace("\n", " ").strip())
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
        for fd in (master, slave):
            os.close(fd)
        shutil.rmtree(work, ignore_errors=True)


def check_closed_output(sandbox):
    """The client ends when the reader of its output goes away.

    "boxfork shell sbx | head -1" on a program that draws all the time. The
    client must put the settings of the terminal back and end: it must not
    wait for a write of its own that can never finish.
    """
    master, slave = pty.openpty()
    read_fd, write_fd = os.pipe()
    set_size(slave, 80, 24)
    before = termios.tcgetattr(slave)
    # The error output stays on the terminal, as it does for a person who
    # writes "boxfork shell sbx | head -1": only the output is the pipe.
    proc = subprocess.Popen(
        [BOXFORK, "shell", sandbox],
        stdin=slave, stdout=write_fd, stderr=slave,
        close_fds=True, preexec_fn=own_terminal,
    )
    os.close(write_fd)
    try:
        seen = ""
        end = time.monotonic() + WAIT
        while not re.search(PROMPT, seen):
            if time.monotonic() > end:
                raise TimeoutError("no prompt on the output; it showed %r" % seen[-800:])
            seen += os.read(read_fd, 65536).decode("utf-8", "replace").replace("\r\n", "\n")
        # The program writes all the time from here.
        os.write(master, b"yes\n")
        os.read(read_fd, 65536)
        # And the reader of the output goes away, as "head -1" does.
        os.close(read_fd)
        read_fd = -1
        ended = time.monotonic() + 15
        while proc.poll() is None:
            if time.monotonic() > ended:
                raise TimeoutError("boxfork shell still runs 15s after its output was closed")
            time.sleep(0.1)
        out("status", proc.returncode)
        out("restored", "yes" if termios.tcgetattr(slave) == before else "no")
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
        for fd in (master, slave, read_fd):
            if fd >= 0:
                os.close(fd)


def in_sandbox(sandbox, script):
    """Run a line of sh in the sandbox with boxfork exec, past the session."""
    return subprocess.run([BOXFORK, "exec", sandbox, script], capture_output=True, text=True, timeout=WAIT).stdout


# The command lines of the processes of the sandbox, one a line. The text of
# this line holds no number of a job, so it never lists itself as one.
LISTING = 'for d in /proc/[0-9]*; do tr "\\0" " " <"$d/cmdline" 2>/dev/null; echo; done'


def check_jobs(sandbox, end):
    """The jobs of a shell at the end of a session on a terminal.

    The shell starts a job in the background, one under nohup, one in a
    session of its own with setsid, and one that it disowns, each a sleep of
    its own length. For the ends other than "exit", a sleep runs in the
    foreground as well, and for "shellkill" a stopped job waits too. Then:

      exit       the shell exits
      gone       the client goes away: a kill of the client, as a closed
                 window, a lost connection or a stop of the daemon ends it
      shellkill  the shell is killed from outside the session

    shell.sh reads which of the sleeps still run.
    """
    s = Session([sandbox], 80, 24)
    try:
        s.read_until(PROMPT)
        jobs = ["sleep 6101 ", "sleep 6102 ", "sleep 6103 ", "sleep 6104 "]
        if end == "shellkill":
            # Stopped once it is the sleep: a stop before the exec stops a
            # copy of the shell.
            s.line("sleep 6106 & until grep -q 6106 /proc/$!/cmdline 2>/dev/null; do sleep 0.05; done; kill -STOP $!")
            jobs.append("sleep 6106 ")
        s.line("sleep 6101 &")
        s.line("nohup sleep 6102 >/dev/null 2>&1 &")
        s.line("setsid sleep 6103 >/dev/null 2>&1 &")
        s.line("sleep 6104 & disown")
        s.line(marked("JOBS", "started"))
        read_marked(s, "JOBS")
        if end != "exit":
            s.line("sleep 6105")
            jobs.append("sleep 6105 ")
        # Each job runs before the end, so that a job that is gone after
        # it went with the end.
        end_at = time.monotonic() + WAIT
        while not set(jobs) <= set(in_sandbox(sandbox, LISTING).splitlines()):
            if time.monotonic() > end_at:
                raise TimeoutError("the jobs %s did not all run in the sandbox" % jobs)
            time.sleep(0.2)
        if end == "exit":
            s.line("exit")
            out("status", s.wait())
            return
        if end == "gone":
            s.proc.kill()
            s.proc.wait()
            out("status", "killed")
        elif end == "shellkill":
            # The shell is the parent of the sleep in the foreground: the
            # fourth field of its stat file.
            in_sandbox(sandbox, 'for d in /proc/[0-9]*; do [ "$(tr "\\0" " " <"$d/cmdline" 2>/dev/null)" = "sleep 6105 " ] || continue; '
                       'set -- $(sed "s/.*) //" "$d/stat"); kill -9 "$2"; done')
            out("status", s.wait())
    finally:
        s.close()


def until_runs(sandbox, lines):
    """Wait until each line is a command line of the sandbox."""
    end_at = time.monotonic() + WAIT
    while not set(lines) <= set(in_sandbox(sandbox, LISTING).splitlines()):
        if time.monotonic() > end_at:
            raise TimeoutError("%s did not all run in the sandbox" % lines)
        time.sleep(0.2)


def check_nested(sandbox, how):
    """A nested shell under a program that passes SIGHUP on to nobody.

    The shell of the session runs a second shell, bash -i under sh -c (how
    "sh"), or bash under su (how "su"). The nested shell has sleep 6141 in the
    background and sleep 6142 in the foreground. Then the client goes away.
    shell.sh reads what still runs: on Linux, the job in the foreground and
    the nested shell end, and the job in the background runs on.
    """
    s = Session([sandbox], 80, 24)
    try:
        s.read_until(PROMPT)
        # su runs the shell as "bash"; with -c it would run it in a session of
        # its own, which no terminal reaches.
        inner = "bash " if how == "su" else "bash -i "
        if how == "su":
            s.line("su nobody -s /bin/bash")
        else:
            s.line("sh -c 'bash -i; true'")
        until_runs(sandbox, [inner])
        s.line("sleep 6141 >/dev/null 2>&1 &")
        s.line("sleep 6142")
        until_runs(sandbox, [inner, "sleep 6141 ", "sleep 6142 "])
        s.proc.kill()
        s.proc.wait()
        out("status", "killed")
    finally:
        s.close()


def check_hupless(sandbox):
    """A shell that ignores SIGHUP, whose client goes away.

    On Linux such a shell reads the end of its terminal and ends. shell.sh
    reads that hupless-6151 ends: the shell, and on Docker the leader of its
    terminal, whose command line holds the name too.
    """
    s = Session([sandbox, "--", "bash", "-c", "exec -a hupless-6151 bash --norc -i"], 80, 24)
    try:
        s.read_until(PROMPT)
        until_runs(sandbox, ["hupless-6151 --norc -i "])
        # As a person types it: a shell started with SIGHUP ignored can set
        # a handler of its own.
        s.line("trap '' HUP")
        out("trap", ask(s, "HUPTRAP", "trap -p HUP"))
        s.proc.kill()
        s.proc.wait()
        out("status", "killed")
    finally:
        s.close()


def check_ctrlz_program(sandbox):
    """Ctrl-Z at a program that the session starts itself, not a shell.

    No shell is there to continue it, so on Linux the stop does not stop
    it: the program ends by itself, and so does the client.
    """
    s = Session([sandbox, "--", "sh", "-c", "sleep 2; echo CZ-$((6+1))"], 80, 24)
    try:
        time.sleep(1)
        s.send("\x1a")
        out("status", s.wait(20))
        out("done", "yes" if "CZ-7" in s.seen else "no")
    finally:
        s.close()


def check_ctrlz_shell(sandbox):
    """Ctrl-Z at a job of a shell: the shell keeps its own job control."""
    s = Session([sandbox], 80, 24)
    try:
        s.read_until(PROMPT)
        s.line("sleep 6160")
        until_runs(sandbox, ["sleep 6160 "])
        s.send("\x1a")
        s.read_until("Stopped")
        out("stopped", ask(s, "CZJOBS", "jobs | grep -c Stopped"))
        # The shell must see the job gone before the exit: an exit with a
        # stopped job only warns. A shell tells of the end of a job before
        # its next command.
        s.line("kill -9 %1")
        out("left", ask_until(s, "CZLEFT", "jobs -p | wc -l", "0"))
        s.line("exit")
        out("status", s.wait())
    finally:
        s.close()


def check_writer(sandbox):
    """A shell exits while a job in its background writes all the time.

    The session ends with the shell, as on Linux, and the job runs on.
    """
    s = Session([sandbox], 80, 24)
    try:
        s.read_until(PROMPT)
        s.line("(exec -a writer-6170 sh -c 'while :; do echo w; sleep 0.1; done') &")
        until_runs(sandbox, ["writer-6170 -c while :; do echo w; sleep 0.1; done "])
        start = time.monotonic()
        s.line("exit")
        out("status", s.wait(30))
        out("seconds", "%.1f" % (time.monotonic() - start))
    finally:
        s.close()


def check_unsent(sandbox, how):
    """Keys that a person typed and did not send, and then the client goes away.

    how "bash": rm -rf $HOME/unsent-x at the prompt of bash. how "dash": the
    same at the prompt of dash -i, which ignores SIGHUP. how "cat": cat that
    ignores SIGHUP gets "line one" with Enter, then "partial-two". how "raw":
    a program in raw mode that ignores SIGHUP waits for a byte. On Linux
    nothing that was not sent runs or reaches the program: shell.sh reads
    that unsent-x is there, that unsent-cat holds the sent line alone, and
    that unsent-raw got no byte.
    """
    in_sandbox(sandbox, "mkdir -p $HOME/unsent-x; rm -f $HOME/unsent-cat $HOME/unsent-raw")
    if how == "bash":
        s = Session([sandbox], 80, 24)
        s.read_until(PROMPT)
        keys = "rm -rf $HOME/unsent-x"
    elif how == "dash":
        s = Session([sandbox, "--", "dash", "-i"], 80, 24)
        s.line("trap '' HUP; " + marked("UNSENT", "dash"))
        read_marked(s, "UNSENT")
        keys = "rm -rf $HOME/unsent-x"
    elif how == "cat":
        s = Session([sandbox, "--", "sh", "-c", "trap '' HUP; echo READY-$((3+4)); exec cat >$HOME/unsent-cat"], 80, 24)
        s.read_until("READY-7")
        s.send("line one\r")
        end_at = time.monotonic() + WAIT
        while "line one" not in in_sandbox(sandbox, "cat $HOME/unsent-cat"):
            if time.monotonic() > end_at:
                raise TimeoutError("cat did not write the line that was sent")
            time.sleep(0.2)
        keys = "partial-two"
    else:
        s = Session([sandbox, "--", "sh", "-c", "trap '' HUP; stty raw -echo; echo READY-$((3+4)); "
                     "dd bs=1 count=1 2>/dev/null | od -An -c >$HOME/unsent-raw; echo end >>$HOME/unsent-raw"], 80, 24)
        s.read_until("READY-7")
        keys = ""
    try:
        s.send(keys)
        time.sleep(1)
        s.proc.kill()
        s.proc.wait()
        out("status", "killed")
    finally:
        s.close()


def check_stopped_sibling(sandbox):
    """Ctrl-Z when a process of the group of the program is stopped already.

    The program runs sleep 6191 in its own group, and somebody stops it with
    SIGSTOP. Ctrl-Z then: on Linux the stop does not stop a program that no
    shell can continue, and sleep 6191 stays stopped. shell.sh reads the
    state of sleep 6191 after Ctrl-Z, and that the program ran to its end.
    """
    s = Session([sandbox, "--", "sh", "-c", "sleep 6191 & echo $! >$HOME/stopped-sibling; sleep 4; echo DONE-$((1+1))"], 80, 24)
    try:
        until_runs(sandbox, ["sleep 6191 "])
        in_sandbox(sandbox, "kill -STOP $(cat $HOME/stopped-sibling)")
        time.sleep(0.5)
        s.send("\x1a")
        time.sleep(1.5)
        out("state", in_sandbox(sandbox, "sed 's/.*) //' /proc/$(cat $HOME/stopped-sibling)/stat | cut -c1").strip())
        out("status", s.wait(20))
        out("done", "yes" if "DONE-2" in s.seen else "no")
    finally:
        s.close()


CHECKS = {
    "nested_sh": lambda sb: check_nested(sb, "sh"),
    "nested_su": lambda sb: check_nested(sb, "su"),
    "hupless": check_hupless,
    "ctrlz_program": check_ctrlz_program,
    "ctrlz_shell": check_ctrlz_shell,
    "writer": check_writer,
    "unsent_bash": lambda sb: check_unsent(sb, "bash"),
    "unsent_dash": lambda sb: check_unsent(sb, "dash"),
    "unsent_cat": lambda sb: check_unsent(sb, "cat"),
    "unsent_raw": lambda sb: check_unsent(sb, "raw"),
    "stopped_sibling": check_stopped_sibling,
    "jobs_exit": lambda sb: check_jobs(sb, "exit"),
    "jobs_gone": lambda sb: check_jobs(sb, "gone"),
    "jobs_shellkill": lambda sb: check_jobs(sb, "shellkill"),
    "size": check_size,
    "notty": check_notty,
    "errfile": check_err_file,
    "closedout": check_closed_output,
    "resize": check_resize,
    "winch": check_winch,
    "interrupt": check_interrupt,
    "restore": check_restore,
    "exitcode": check_exitcode,
    "killed": check_killed,
}


def main(argv):
    if len(argv) != 2 or argv[0] not in CHECKS:
        sys.stderr.write("usage: shell_pty.py <%s> <sandbox>\n" % "|".join(sorted(CHECKS)))
        return 2
    try:
        CHECKS[argv[0]](argv[1])
    except Exception as err:  # the check could not be made; shell.sh says FAIL
        sys.stderr.write("shell_pty.py %s: %s\n" % (argv[0], err))
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
