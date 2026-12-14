package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// boxfork cp copies a directory in both directions, with the walk of
// boxfork run for the way in and the hardened copy of copyout.go for the way
// out. A sandbox of the test daemon has the paths of this machine, so each
// test gives it directories of its own.

// A directory goes into a sandbox with its shape and the modes of its files,
// and the link in it stays behind.
func TestCpCopiesADirectoryIntoASandbox(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	from := project(t)
	outside := filepath.Join(t.TempDir(), "outside-the-project")
	if err := os.WriteFile(outside, []byte("marked-outside-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(from, "escape")); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(c.dir, "in-the-sandbox")
	o := c.run("cp", from, id+":"+to)
	if o.status != 0 {
		t.Fatalf("cp of a directory into a sandbox: %+v", o)
	}
	for _, want := range []struct {
		rel, body string
		mode      os.FileMode
	}{
		{"main.py", "print('hello')\n", 0o644},
		{"run.sh", "#!/bin/sh\necho hi\n", 0o755},
		{"pkg/lib.py", "X = 1\n", 0o644},
		{".hidden", "kept\n", 0o644},
	} {
		at := filepath.Join(to, want.rel)
		got, err := os.ReadFile(at)
		if err != nil || string(got) != want.body {
			t.Errorf("%s arrived as %q (%v), want %q", want.rel, got, err, want.body)
			continue
		}
		if st, err := os.Stat(at); err != nil || st.Mode().Perm() != want.mode {
			t.Errorf("%s has the mode %v (%v), want %v", want.rel, st.Mode().Perm(), err, want.mode)
		}
	}
	if _, err := os.Lstat(filepath.Join(to, "escape")); err == nil {
		t.Error("the link of the project reached the sandbox")
	}
	if !strings.Contains(o.stderr, "4 files") {
		t.Errorf("the person is not told what went in: %q", o.stderr)
	}
	if !strings.Contains(o.stderr, "; 1 entry is not copied") {
		t.Errorf("the person is not told what was left: %q", o.stderr)
	}
}

// A destination that ends with a separator takes the directory with its own
// name, as it takes a file with its own name.
func TestCpIntoAPathThatEndsWithASeparatorKeepsTheName(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	from := filepath.Join(t.TempDir(), "service")
	if err := os.MkdirAll(from, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(from, "main.py"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(c.dir, "work")
	if o := c.run("cp", from, id+":"+to+"/"); o.status != 0 {
		t.Fatalf("cp into a path that ends with a separator: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(to, "service", "main.py")); err != nil || string(got) != "x\n" {
		t.Errorf("the directory arrived as %q (%v)", got, err)
	}
}

// An empty directory still makes the directory in the sandbox: the copy is
// one request for each file, and nothing else would make it.
func TestCpOfAnEmptyDirectoryStillMakesIt(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	to := filepath.Join(c.dir, "made")
	if o := c.run("cp", t.TempDir(), id+":"+to); o.status != 0 {
		t.Fatalf("cp of an empty directory: %+v", o)
	}
	st, err := os.Stat(to)
	if err != nil || !st.IsDir() {
		t.Errorf("the directory was not made: %v (%v)", st, err)
	}
}

// A directory comes out of a sandbox with the hardened copy: the shape, the
// counts and the modes of copyout.go, and nothing of the sandbox that is not
// a file or a directory.
func TestCpCopiesADirectoryOutOfASandbox(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	work := filepath.Join(c.dir, "work")
	if err := os.MkdirAll(filepath.Join(work, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "result.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "pkg", "new.py"), []byte("Y = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", filepath.Join(work, "to-etc")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(work, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("cp", id+":"+work, out)
	if o.status != 0 {
		t.Fatalf("cp of a directory out of a sandbox: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(out, "result.json")); err != nil || string(got) != `{"ok":true}` {
		t.Errorf("result.json came back as %q (%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(out, "pkg", "new.py")); err != nil || string(got) != "Y = 2\n" {
		t.Errorf("pkg/new.py came back as %q (%v)", got, err)
	}
	if _, err := os.Lstat(filepath.Join(out, "to-etc")); err == nil {
		t.Error("the link of the sandbox came back")
	}
	if _, err := os.Lstat(filepath.Join(out, ".git")); err == nil {
		t.Error(".git came back without --with-git")
	}
	for _, want := range []string{"2 files", "1 entry did not come back", "1 git repository did not come back"} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the summary does not say %q: %q", want, o.stderr)
		}
	}
	// And with the flag it comes back, with the one line of warning.
	with := filepath.Join(t.TempDir(), "with")
	o = c.run("cp", "--with-git", id+":"+work, with)
	if o.status != 0 {
		t.Fatalf("cp --with-git: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(with, ".git", "config")); err != nil || string(got) != "[core]\n" {
		t.Errorf(".git/config came back as %q (%v)", got, err)
	}
	if !strings.Contains(o.stderr, "--with-git brought") {
		t.Errorf("--with-git gave no warning: %q", o.stderr)
	}
}

// The directory of the work is a directory of its own, for cp as for a run.
func TestCpOutRefusesADirectoryThatHoldsSomething(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	work := filepath.Join(c.dir, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "result.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "mine.txt"), []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}
	o := c.run("cp", id+":"+work, out)
	if o.status != 1 || !strings.Contains(o.stderr, "not empty") {
		t.Fatalf("cp of a directory into a directory that holds something: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(out, "mine.txt")); err != nil || string(got) != "keep me" {
		t.Errorf("the file of the person is %q (%v)", got, err)
	}
}

// One file is one file, as it was: the mode comes out, the copy is written
// beside the target and moved into place, and nothing says anything.
func TestCpOfOneFileIsUnchanged(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := filepath.Join(c.dir, "in-the-sandbox.sh")
	if err := os.WriteFile(src, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "out.sh")
	o := c.run("cp", id+":"+src, dst)
	if o.status != 0 || o.stdout != "" || o.stderr != "" {
		t.Fatalf("cp of one file: %+v", o)
	}
	st, err := os.Stat(dst)
	if err != nil || st.Mode().Perm() != 0o755 {
		t.Errorf("the copy has the mode %v (%v), want 0755", st, err)
	}
}

// inTheSandbox writes one file of the sandbox of a test, which has the paths
// of this machine, and gives its path.
func inTheSandbox(t *testing.T, c *cli, name, body string) string {
	t.Helper()
	at := filepath.Join(c.dir, name)
	if err := os.WriteFile(at, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return at
}

// A destination that ends with a separator is a directory. cp makes it as
// mkdir -p does, with each directory above it that is not there, and the
// file goes into it under its own name. The first copy out of a sandbox
// goes into ./out/, which is not there yet.
func TestCpOutToADestinationThatEndsWithASeparatorMakesTheDirectory(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := inTheSandbox(t, c, "result.json", `{"ok":true}`)
	home := t.TempDir()
	for _, to := range []string{"out", filepath.Join("a", "b", "c")} {
		o := c.run("cp", id+":"+src, filepath.Join(home, to)+"/")
		if o.status != 0 {
			t.Fatalf("cp into %s/, which is not there: %+v", to, o)
		}
		if got, err := os.ReadFile(filepath.Join(home, to, "result.json")); err != nil || string(got) != `{"ok":true}` {
			t.Errorf("%s/result.json holds %q (%v), want the file of the sandbox", to, got, err)
		}
	}
}

// Without the separator the destination is a file, and the directory that
// holds it must be there, as for cp and docker cp. The message names that
// directory and not the temporary file that the copy writes first, which
// the person never named, and the copy makes nothing.
func TestCpOutToAFileWhoseDirectoryIsNotThereNamesTheDirectory(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := inTheSandbox(t, c, "result.json", `{"ok":true}`)
	home := t.TempDir()
	missing := filepath.Join(home, "nope", "deeper")
	o := c.run("cp", id+":"+src, filepath.Join(missing, "r.json"))
	if o.status != 1 {
		t.Fatalf("cp to a file in a directory that is not there: %+v", o)
	}
	if !strings.Contains(o.stderr, "the directory "+missing+" does not exist") || strings.Contains(o.stderr, ".boxfork-") {
		t.Errorf("the message does not name the directory %s and only that: %q", missing, o.stderr)
	}
	if _, err := os.Lstat(filepath.Join(home, "nope")); err == nil {
		t.Error("the copy made a directory that the person did not ask for")
	}
	// A file where the directory must be is named in the same way.
	file := filepath.Join(home, "a-file")
	if err := os.WriteFile(file, []byte(ownFile), 0o644); err != nil {
		t.Fatal(err)
	}
	o = c.run("cp", id+":"+src, filepath.Join(file, "r.json"))
	if o.status != 1 || !strings.Contains(o.stderr, "the directory "+file+":") || strings.Contains(o.stderr, ".boxfork-") {
		t.Errorf("cp to a file below a file: %+v", o)
	}
}

// A directory in the place of the file is named, and it stays as it was.
func TestCpOutToTheNameOfADirectoryNamesTheDirectory(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := inTheSandbox(t, c, "result.json", `{"ok":true}`)
	home := t.TempDir()
	inTheWay := filepath.Join(home, "result.json")
	if err := os.Mkdir(inTheWay, 0o755); err != nil {
		t.Fatal(err)
	}
	o := c.run("cp", id+":"+src, home+"/")
	if o.status != 1 || !strings.Contains(o.stderr, inTheWay+" is a directory") || strings.Contains(o.stderr, ".boxfork-") {
		t.Errorf("cp to the name of a directory: %+v", o)
	}
	if st, err := os.Lstat(inTheWay); err != nil || !st.IsDir() {
		t.Errorf("the directory in the way is now %v (%v)", st, err)
	}
}

// A directory that cp must make for a destination with .. in it is refused
// before anything is made. After a link, .. is the parent of the target of
// the link: mkdir -p made the directory there, and the file went to the
// path without the link and the .., with a message that the directory did
// not exist. Without a link, a/../b/ left an empty a.
func TestCpOutRefusesToMakeADirectoryForAPathWithDotDot(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := inTheSandbox(t, c, "r.json", `{"ok":true}`)
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "elsewhere", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "elsewhere", "deep"), filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	before := inside(t, home)
	for _, to := range []string{
		filepath.Join(home, "link") + "/../yy/",
		filepath.Join(home, "x") + "/../y/",
	} {
		o := c.run("cp", id+":"+src, to)
		if o.status != 1 || !strings.Contains(o.stderr, "boxfork cp makes no directory for "+to+", because the path holds ..") {
			t.Errorf("cp to %s: %+v, want status 1 and the reason", to, o)
		}
		if now := inside(t, home); !reflect.DeepEqual(now, before) {
			t.Errorf("cp to %s changed the directory from %v to %v", to, before, now)
		}
	}
	// Without the separator nothing is made either, so the message does not
	// advise the separator, which the copy then refuses.
	to := filepath.Join(home, "x") + "/../nope/r.json"
	o := c.run("cp", id+":"+src, to)
	if o.status != 1 || !strings.Contains(o.stderr, "the directory "+filepath.Join(home, "x")+"/../nope does not exist; make it first") || strings.Contains(o.stderr, "give ") {
		t.Errorf("cp to %s: %+v, want status 1 and the directory without advice of a separator", to, o)
	}
}

// A directory that is there takes the file at the path that the kernel reads,
// also where a .. follows a link. filepath.Join took the link and the .. away
// together, and the file went to another directory of the same name, or the
// message said that the directory did not exist.
func TestCpOutWritesIntoTheDirectoryThatThePathNames(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := inTheSandbox(t, c, "r.json", `{"ok":true}`)
	home := t.TempDir()
	named := filepath.Join(home, "elsewhere", "yy")
	for _, d := range []string{filepath.Join(home, "elsewhere", "deep"), named, filepath.Join(home, "yy")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(home, "elsewhere", "deep"), filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ to, at string }{
		{filepath.Join(home, "link") + "/../yy/", filepath.Join(named, "r.json")},
		{filepath.Join(home, "link") + "/../yy", filepath.Join(named, "r.json")},
		{filepath.Join(home, "link") + "/../yy/other.json", filepath.Join(named, "other.json")},
	} {
		os.Remove(tc.at)
		if o := c.run("cp", id+":"+src, tc.to); o.status != 0 {
			t.Errorf("cp to %s: %+v", tc.to, o)
			continue
		}
		if got, err := os.ReadFile(tc.at); err != nil || string(got) != `{"ok":true}` {
			t.Errorf("cp to %s: %s holds %q (%v), want the file of the sandbox", tc.to, tc.at, got, err)
		}
		if other := inside(t, filepath.Join(home, "yy")); len(other) != 0 {
			t.Errorf("cp to %s wrote %v in the other directory yy", tc.to, other)
		}
	}
}

// What is in the way of the directory of the destination is named for what
// it is, and a destination with the separator at the end and one without it
// say the same. A file is not a directory, as cp says; mkdir -p said "file
// exists". A link to nothing is such a link: the message without the
// separator advised the separator, and that then said "file exists".
func TestCpOutNamesWhatIsInTheWayOfTheDirectory(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := inTheSandbox(t, c, "r.json", `{"ok":true}`)
	home := t.TempDir()
	file := filepath.Join(home, "a-file")
	if err := os.WriteFile(file, []byte(ownFile), 0o644); err != nil {
		t.Fatal(err)
	}
	nowhere := filepath.Join(home, "nowhere")
	dangling := filepath.Join(home, "dangling")
	if err := os.Symlink(nowhere, dangling); err != nil {
		t.Fatal(err)
	}
	before := inside(t, home)
	for _, tc := range []struct{ to, want string }{
		{file + "/", file + " is not a directory"},
		{file + "/sub/", file + " is not a directory"},
		{dangling + "/", dangling + " is a link to " + nowhere + ", which does not exist"},
		{dangling + "/sub/", dangling + " is a link to " + nowhere + ", which does not exist"},
		{filepath.Join(dangling, "r.json"), dangling + " is a link to " + nowhere + ", which does not exist"},
	} {
		o := c.run("cp", id+":"+src, tc.to)
		if o.status != 1 || !strings.Contains(o.stderr, tc.want) {
			t.Errorf("cp to %s: %+v, want status 1 and %q", tc.to, o, tc.want)
		}
		for _, not := range []string{"file exists", "give " + dangling + "/"} {
			if strings.Contains(o.stderr, not) {
				t.Errorf("cp to %s says %q: %q", tc.to, not, o.stderr)
			}
		}
	}
	if now := inside(t, home); !reflect.DeepEqual(now, before) {
		t.Errorf("the refused copies changed the directory from %v to %v", before, now)
	}
}

// A write of the copy that fails names the destination, and not the
// temporary file beside it, which the person never named. A limit on the
// size of a file makes each write past it fail with EFBIG, as a full disk
// makes it fail with ENOSPC; the Go runtime ignores the SIGXFSZ that comes
// with it.
func TestCpOutNamesTheDestinationWhenAWriteFails(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := inTheSandbox(t, c, "big.bin", strings.Repeat("x", 64<<10))
	home := t.TempDir()
	dst := filepath.Join(home, "big.bin")
	// ulimit -f counts blocks of 512 bytes, or of 1024 in bash: one block is
	// far below the 64 KiB of the file.
	cmd := exec.Command("/bin/sh", "-c", `ulimit -f 1 && exec "$0" "$@"`, os.Args[0], "cp", id+":"+src, dst)
	cmd.Env = c.env
	var errOut strings.Builder
	cmd.Stderr = &errOut
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("cp with a limit on the size of a file ended with %v: %q", err, errOut.String())
	}
	if !strings.Contains(errOut.String(), "writing "+dst+": file too large") || strings.Contains(errOut.String(), ".boxfork-") {
		t.Errorf("the message does not name the destination %s and only that: %q", dst, errOut.String())
	}
	if left := inside(t, home); len(left) != 0 {
		t.Errorf("the failed copy left %v", left)
	}
}

// Into a sandbox the helper makes each directory of the destination that is
// not there, with the separator at the end and without it. A write of the
// HTTP API does the same (Manager.WriteFile).
func TestCpIntoASandboxMakesTheDirectoriesOfTheDestination(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ to, at string }{
		{filepath.Join(c.dir, "out") + "/", filepath.Join(c.dir, "out", "f.txt")},
		{filepath.Join(c.dir, "a", "b", "x.txt"), filepath.Join(c.dir, "a", "b", "x.txt")},
	} {
		if o := c.run("cp", src, id+":"+tc.to); o.status != 0 {
			t.Fatalf("cp into %s of the sandbox: %+v", tc.to, o)
		}
		if got, err := os.ReadFile(tc.at); err != nil || string(got) != "hi\n" {
			t.Errorf("%s holds %q (%v), want the file", tc.at, got, err)
		}
	}
}

// A directory of the sandbox that does not take the file is named in the
// message, and not the temporary file that the helper writes first. Like the
// test of a state file that cannot be written (suspend_test.go), this needs
// a user other than root.
func TestCpIntoADirectoryOfTheSandboxThatCannotBeWrittenNamesTheDirectory(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	src := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(src, []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(c.dir, "locked")
	if err := os.Mkdir(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	o := c.run("cp", src, id+":"+filepath.Join(locked, "x.txt"))
	if o.status != 1 || !strings.Contains(o.stderr, locked+": permission denied") || strings.Contains(o.stderr, ".boxfork-") {
		t.Errorf("cp into a directory of the sandbox that cannot be written: %+v", o)
	}
}

// A directory that is above a bound is refused, and the message names no
// flag of another command: --dir and --no-copy are flags of boxfork run.
func TestCpRefusesADirectoryThatIsTooLargeWithoutNamingAnotherCommandsFlags(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	from := project(t)
	o := c.run("cp", from, id+":"+filepath.Join(c.dir, "in"))
	if o.status != 0 {
		t.Fatalf("a small directory was refused: %+v", o)
	}
	// The bound of a run is 10000 files, so a test cannot reach it in a
	// reasonable time. The message of the walk is what this test reads.
	_, err := walkTree(from, 2, maxCopyBytes)
	if err == nil {
		t.Fatal("a directory above the bound was accepted")
	}
	if !strings.Contains(err.Error(), "more than 2 files") {
		t.Errorf("the message does not give the bound: %v", err)
	}
	for _, flag := range []string{"--dir", "--no-copy"} {
		if strings.Contains(err.Error(), flag) {
			t.Errorf("the message of the walk names %s, which is a flag of boxfork run only: %v", flag, err)
		}
	}
}

// The shape of a directory of the sandbox decides, and that shape is the
// shape a program in the sandbox gave it. So the rule holds for the
// directory that the person named on the line as well: without --with-git a
// copy of a repository writes nothing and says so. It must hold there,
// because a sandbox that gives /work itself the shape of a repository would
// otherwise reach the machine of the person through boxfork cp <id>:/work.
func TestCpOutOfARepositoryCopiesNothingWithoutWithGit(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	repo := filepath.Join(c.dir, "the-repo")
	for _, d := range []string{"objects/pack", "refs/heads"} {
		if err := os.MkdirAll(filepath.Join(repo, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"HEAD":   "ref: refs/heads/main\n",
		"config": "[core]\n\tfsmonitor = ./m.sh\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "out")
	o := c.run("cp", id+":"+repo, out)
	if o.status != 0 {
		t.Fatalf("the copy of a repository: %+v", o)
	}
	if got := entriesOf(t, out); len(got) != 0 {
		t.Errorf("the directory of the work holds %v, want nothing of the repository", got)
	}
	for _, want := range []string{"1 git repository did not come back", "--with-git"} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("the summary does not say %q: %q", want, o.stderr)
		}
	}
	// And with the flag the whole repository comes back.
	with := filepath.Join(t.TempDir(), "with")
	if o := c.run("cp", "--with-git", id+":"+repo, with); o.status != 0 {
		t.Fatalf("cp --with-git of a repository: %+v", o)
	}
	if got, err := os.ReadFile(filepath.Join(with, "HEAD")); err != nil || string(got) != "ref: refs/heads/main\n" {
		t.Errorf("HEAD came back as %q (%v)", got, err)
	}
}
