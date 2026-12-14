package guest

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

// StartCommand is the command of the helper that starts the program of a
// terminal session on an engine that would otherwise start it itself:
//
//	guest start [--cwd <directory>] -- <program> [argument...]
//
// It enters the directory, finds the program as a shell does, and replaces
// itself with the program (execve). So the program has the process, its
// number, its terminal and its signals that the engine gave the helper.
// Where the program cannot start, it writes one sentence after "boxfork: "
// on its error output and ends with the status that a shell gives: 127 for
// a program that is not there, and 126 for one that cannot be executed or
// a directory that cannot be used. The daemon passes the output and the
// status on as those of the program: nothing of them is read.
const StartCommand = "start"

// StartArgv is the command line of the helper that starts argv in dir.
func StartArgv(dir string, argv []string) []string {
	out := []string{Path, StartCommand}
	if dir != "" {
		out = append(out, "--cwd", dir)
	}
	return append(append(out, "--"), argv...)
}

func runStart(args []string, errOut io.Writer) int {
	dir, argv, ok := splitStart(args)
	if !ok {
		fmt.Fprintln(errOut, "usage: guest start [--cwd <directory>] -- <program> [argument...]")
		return 2
	}
	search := os.Getenv("PATH")
	fail := func(why Why, err error) int {
		msg, code := NotStarted(why, argv[0], dir, InstallInSandbox, err)
		fmt.Fprintln(errOut, "boxfork: "+msg)
		return code
	}
	if dir != "" {
		if err := syscall.Chdir(dir); err != nil {
			why := lookDir(dir)
			if why == (Why{}) {
				fmt.Fprintf(errOut, "boxfork: the program %q cannot start in the directory %q: %s\n", argv[0], dir, oneLine(err.Error()))
				return 126
			}
			return fail(why, err)
		}
	}
	// As execvp: each file of the name on the PATH in turn, until the
	// kernel runs one. The directory is entered already.
	var first error
	for _, p := range candidates(argv[0], search, "") {
		err := syscall.Exec(p, argv, os.Environ())
		if first == nil {
			first = err
		}
		if err != syscall.EACCES && err != syscall.ENOENT {
			break
		}
	}
	return fail(Look(argv[0], search, ""), first)
}

// splitStart reads the command line of StartCommand.
func splitStart(args []string) (dir string, argv []string, ok bool) {
	if len(args) >= 2 && args[0] == "--cwd" {
		dir, args = args[1], args[2:]
	}
	if len(args) < 2 || args[0] != "--" {
		return "", nil, false
	}
	return dir, args[1:], true
}
