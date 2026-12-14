package guest

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The look says which fault keeps a program from starting, and names what
// is missing: never "not there" for a file that is there.
func TestTheLookSaysWhichFaultKeepsAProgramFromStarting(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, mode os.FileMode, body []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, body, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	other := []byte("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\xb7\x00")
	otherArch := "arm64"
	if runtime.GOARCH == "arm64" {
		other[18], otherArch = 0x3e, "amd64"
	}
	for _, tc := range []struct {
		what      string
		name, dir string
		want      Why
	}{
		{"a program on no directory of the PATH", "no-such-program-of-boxfork", "", Why{Missing: MissingProgram}},
		{"a path to no file", filepath.Join(dir, "nothing"), "", Why{Missing: MissingProgram}},
		{"a script whose interpreter is not there", write("script", 0o755, []byte("#!/no/such/interpreter -x\necho hi\n")), "", Why{Reason: ReasonNoInterpreter, Interpreter: "/no/such/interpreter"}},
		{"a script whose interpreter env does not find", write("envscript", 0o755, []byte("#!/usr/bin/env -S no-such-interpreter-of-boxfork\n")), "", Why{Reason: ReasonNoInterpreter, Interpreter: "no-such-interpreter-of-boxfork"}},
		{"a file without the right to execute", write("plain", 0o644, []byte("echo hi\n")), "", Why{Reason: ReasonNotExecutable}},
		{"a program for another CPU", write("foreign", 0o755, other), "", Why{Reason: ReasonOtherCPU, Arch: otherArch}},
		{"a script of one line, without its end", write("oneline", 0o755, []byte("#!/no/such/interpreter")), "", Why{Reason: ReasonNoInterpreter, Interpreter: "/no/such/interpreter"}},
		{"a script whose first line goes on past what the look reads", write("longline", 0o755, []byte("#!/"+strings.Repeat("y", 300)+"\n")), "", Why{}},
		{"a directory as the program", dir, "", Why{Reason: ReasonIsDir}},
		{"a directory that is not there", "sh", filepath.Join(dir, "no-dir"), Why{Missing: MissingDir}},
		{"a directory that is a file", "sh", write("afile", 0o644, nil), Why{Reason: ReasonNotADir}},
		{"a program that can start", "sh", dir, Why{}},
	} {
		if got := Look(tc.name, os.Getenv("PATH"), tc.dir); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.what, got, tc.want)
		}
	}
}

// The look before a start leaves out a program for another CPU, which the
// machine can run with an emulator: the kernel decides. Each other fault
// it finds as the look after a failure does.
func TestTheLookBeforeAStartLeavesTheCPUToTheKernel(t *testing.T) {
	dir := t.TempDir()
	other := []byte("\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\xb7\x00")
	if runtime.GOARCH == "arm64" {
		other[18] = 0x3e
	}
	foreign := filepath.Join(dir, "foreign")
	if err := os.WriteFile(foreign, other, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := Look(foreign, "", ""); got.Reason != ReasonOtherCPU {
		t.Fatalf("the look after a failure: %+v", got)
	}
	if got := LookFirst(foreign, "", ""); got != (Why{}) {
		t.Errorf("the look before a start: %+v, want no fault", got)
	}
	if got := LookFirst("no-such-program-of-boxfork", os.Getenv("PATH"), ""); got != (Why{Missing: MissingProgram}) {
		t.Errorf("a program that is not there: %+v", got)
	}
}
