package guest

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// A program that does not start fails with words of the kernel that name
// the wrong thing: a script whose interpreter is not there gives "no such
// file or directory" for the script, which is there, and a directory to
// start in that is a file gives the same as one that is not there. The
// helper starts the program, so it knows that the start failed and what
// the kernel said. It then looks at the directory and the program (Look)
// to say the true cause. The look comes after the failure and starts
// nothing; where it finds no fault, the words of the kernel are the cause.

// Why says why a program cannot start in a directory. The zero value is a
// program that the look found no fault with.
type Why struct {
	// Missing is MissingProgram or MissingDir: that path is not there.
	Missing string `json:"missing,omitempty"`
	// Reason is one of the Reason values: the path is there and cannot be
	// used.
	Reason string `json:"reason,omitempty"`
	// Interpreter names the interpreter that a script asks for and that is
	// not there, for ReasonNoInterpreter.
	Interpreter string `json:"interpreter,omitempty"`
	// Arch is the CPU of a program for ReasonOtherCPU, such as "amd64".
	Arch string `json:"arch,omitempty"`
	// User is the user that may not enter the directory, for
	// ReasonDirDenied.
	User string `json:"user,omitempty"`
}

// The reasons of a Why.
const (
	// ReasonNotADir: the directory to start in is a file.
	ReasonNotADir = "not_a_directory"
	// ReasonDirDenied: the user of the program may not enter the
	// directory to start in.
	ReasonDirDenied = "directory_denied"
	// ReasonNoInterpreter: the program is a script, and its interpreter
	// is not there.
	ReasonNoInterpreter = "no_interpreter"
	// ReasonNotExecutable: the program is a file that its user may not
	// execute.
	ReasonNotExecutable = "not_executable"
	// ReasonIsDir: the path of the program is a directory.
	ReasonIsDir = "is_a_directory"
	// ReasonOtherCPU: the program is for another CPU than the sandbox's.
	ReasonOtherCPU = "other_cpu"
)

// Look says why name cannot start in dir, with search as the PATH. It
// gives the zero Why where it finds no fault: the cause is then another,
// which the kernel said.
func Look(name, search, dir string) Why {
	if w := lookDir(dir); w != (Why{}) {
		return w
	}
	if strings.Contains(name, "/") {
		p := name
		if !filepath.IsAbs(p) && dir != "" {
			p = filepath.Join(dir, p)
		}
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			return Why{Reason: ReasonIsDir}
		}
	}
	progs := candidates(name, search, dir)
	if len(progs) == 0 {
		return Why{Missing: MissingProgram}
	}
	var runnable []string
	for _, p := range progs {
		if syscall.Access(p, accessX) == nil {
			runnable = append(runnable, p)
		}
	}
	if len(runnable) == 0 {
		return Why{Reason: ReasonNotExecutable}
	}
	return lookFile(runnable[0], search)
}

// Status is the exit status that a shell gives a program that cannot
// start for this reason: 127 for one that is not there or whose
// interpreter is not there, and 126 for one that cannot be executed, also
// where its directory cannot be used and where the look found no fault.
func (w Why) Status() int {
	if w.Missing == MissingProgram || w.Reason == ReasonNoInterpreter {
		return 127
	}
	return 126
}

// LookFirst is Look before a start, where nothing has failed yet: it says
// only what keeps the start from working on each machine. A program for
// another CPU is left out, because the machine can run it with an
// emulator; the kernel then decides.
func LookFirst(name, search, dir string) Why {
	if w := Look(name, search, dir); w.Reason != ReasonOtherCPU {
		return w
	}
	return Why{}
}

// Words say w for a person, of the program name in dir. The zero Why has
// no words: the words of the kernel say that cause (see NotStarted).
func (w Why) Words(name, dir string) string {
	q := strconv.Quote
	switch {
	case w.Missing == MissingDir:
		return "the directory " + q(dir) + " is not in the sandbox; make it first, or start in a directory that the sandbox has"
	case w.Reason == ReasonNotADir:
		return q(dir) + " is a file and not a directory, so the program cannot start in it"
	case w.Reason == ReasonDirDenied:
		return "the program cannot start in the directory " + q(dir) + ": the user " + q(w.User) + " may not enter it (permission denied)"
	case w.Missing == MissingProgram:
		return "the program " + q(name) + " is not in the sandbox"
	case w.Reason == ReasonIsDir:
		return q(name) + " is a directory and not a program"
	case w.Reason == ReasonNoInterpreter:
		return "the program " + q(name) + " is a script whose interpreter " + q(w.Interpreter) + " is not in the sandbox"
	case w.Reason == ReasonNotExecutable:
		return "the program " + q(name) + " is in the sandbox, but it is not executable: it has no permission to execute"
	case w.Reason == ReasonOtherCPU:
		return "the program " + q(name) + " is for the CPU " + w.Arch + ", and the sandbox runs on " + runtime.GOARCH
	}
	return ""
}

// NotStarted is the sentence of the helper for a program name that did not
// start in dir, and the status that a shell gives it. err is what the
// kernel said; where the look finds the cause, why says it instead. For a
// program that is not there, install says where to get it; a name with a
// slash is a path, which no PATH has.
func NotStarted(why Why, name, dir, install string, err error) (string, int) {
	if why == (Why{}) {
		// The kernel refused for a cause that the look does not name. Its
		// words can say "no such file or directory" for a file that is
		// there, so they are given as its words and not as a fact.
		msg := "the program " + strconv.Quote(name) + " could not be executed"
		if err != nil {
			msg += ". The kernel said: " + strconv.Quote(oneLine(kernelWords(err)))
		}
		return msg, why.Status()
	}
	msg := why.Words(name, dir)
	if why.Missing == MissingProgram && !strings.Contains(name, "/") && install != "" {
		msg += ": " + install
	}
	return msg, why.Status()
}

// InstallInSandbox is where a program that a sandbox does not have comes
// from, where the helper does not know the image.
const InstallInSandbox = "no directory of the PATH of the sandbox holds it; install it in the sandbox, or give its full path"

// kernelWords are the words of the kernel in err, without the call and the
// path that Go puts before them: the sentence names the program itself.
func kernelWords(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// accessX is X_OK of access(2).
const accessX = 1

// lookDir says why dir is no place to start: it is not there, it is a
// file, or the user may not enter it. An empty dir is the default of the
// engine, which is not looked at.
func lookDir(dir string) Why {
	if dir == "" {
		return Why{}
	}
	st, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Why{Missing: MissingDir}
	case errors.Is(err, syscall.ENOTDIR), err == nil && !st.IsDir():
		return Why{Reason: ReasonNotADir}
	case errors.Is(err, fs.ErrPermission), err == nil && syscall.Access(dir, accessX) != nil:
		return Why{Reason: ReasonDirDenied, User: userName()}
	}
	return Why{}
}

// userName is the name of the user this process runs as, or its number
// where the sandbox has no name for it.
func userName() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return strconv.Itoa(os.Getuid())
}

// candidates are the regular files that name can mean: name itself where
// it holds a slash, from dir where it is relative, and otherwise each file
// of that name in a directory of search.
func candidates(name, search, dir string) []string {
	if strings.Contains(name, "/") {
		p := name
		if !filepath.IsAbs(p) && dir != "" {
			p = filepath.Join(dir, p)
		}
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return []string{p}
		}
		return nil
	}
	var out []string
	for _, d := range filepath.SplitList(search) {
		if d == "" {
			d = "."
		}
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			out = append(out, p)
		}
	}
	return out
}

// headSize is what the look reads of a file: the size of the buffer in
// which Linux reads the first line of a script.
const headSize = 256

// lookFile looks into a file that the user may execute: the interpreter of
// a script, and the CPU of a program.
func lookFile(path, search string) Why {
	f, err := os.Open(path)
	if err != nil {
		return Why{}
	}
	defer f.Close()
	head := make([]byte, headSize)
	n, err := io.ReadFull(f, head)
	whole := err != nil
	head = head[:n]
	if line, ok := bytes.CutPrefix(head, []byte("#!")); ok {
		end := bytes.IndexByte(line, '\n')
		if end < 0 && !whole {
			// The first line goes on past what was read. Its interpreter
			// cannot be named from a part of it: the kernel's words say
			// what went wrong.
			return Why{}
		}
		if end >= 0 {
			line = line[:end]
		}
		return lookInterpreter(line, search)
	}
	if arch := elfArch(head); arch != "" && arch != runtime.GOARCH {
		return Why{Reason: ReasonOtherCPU, Arch: arch}
	}
	return Why{}
}

// lookInterpreter says whether the interpreter of the first line of a
// script is there. "#!/usr/bin/env python3" asks for python3 on the PATH.
func lookInterpreter(line []byte, search string) Why {
	words := strings.Fields(string(line))
	if len(words) == 0 {
		return Why{}
	}
	interp := words[0]
	if _, err := os.Stat(interp); err != nil {
		return Why{Reason: ReasonNoInterpreter, Interpreter: interp}
	}
	if filepath.Base(interp) == "env" {
		for _, w := range words[1:] {
			if strings.HasPrefix(w, "-") || strings.Contains(w, "=") {
				continue
			}
			if len(candidates(w, search, "")) == 0 {
				return Why{Reason: ReasonNoInterpreter, Interpreter: w}
			}
			break
		}
	}
	return Why{}
}

// elfArch is the CPU of an ELF file as Go names it, for the two that a
// sandbox runs on; empty for another file.
func elfArch(head []byte) string {
	if len(head) < 20 || !bytes.HasPrefix(head, []byte("\x7fELF")) {
		return ""
	}
	var order binary.ByteOrder = binary.LittleEndian
	if head[5] == 2 {
		order = binary.BigEndian
	}
	switch order.Uint16(head[18:20]) {
	case 0x3e:
		return "amd64"
	case 0xb7:
		return "arm64"
	}
	return ""
}

// pathOf is the PATH in env, a list of NAME=value.
func pathOf(env []string) string {
	search := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			search = v
		}
	}
	return search
}
