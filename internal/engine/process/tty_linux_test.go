//go:build linux && (amd64 || arm64)

package process

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"boxfork/internal/engine"
)

// readAll reads a stream to its end, within limit.
func readAll(t *testing.T, r io.Reader, limit time.Duration) string {
	t.Helper()
	got := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		got <- b
	}()
	select {
	case b := <-got:
		return string(b)
	case <-time.After(limit):
		t.Fatalf("the output of the terminal did not end within %v", limit)
		return ""
	}
}

// The output of a program on a terminal ends with the program, also while a
// job that it left in the background holds the terminal, as a session ends
// on Docker and on Kubernetes. A shell that exited with such a job left its
// client waiting for the job.
func TestATerminalSessionEndsWithItsProgramAndNotWithItsJob(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	id := createSandbox(t, e, "boxfork-sbx_ttyjob")
	startSandbox(t, e, id)
	// The job ignores SIGHUP before the program ends, as a job in the
	// background of a shell is left alone when the shell exits.
	stream, err := e.ExecTTY(ctx, id, engine.ExecSpec{Argv: []string{"/bin/sh", "-c",
		`(trap "" HUP; : >up; exec sleep 30) & while [ ! -e up ]; do sleep 0.05; done; echo started; exit 4`}}, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if out := readAll(t, stream.Stdout, 10*time.Second); !strings.Contains(out, "started") {
		t.Fatalf("the terminal showed %q", out)
	}
	if code, err := stream.Wait(ctx); err != nil || code != 4 {
		t.Fatalf("the program ended with %d, %v; want 4", code, err)
	}
}

// The close of the stream of a terminal is its hangup: the program gets
// SIGHUP from the terminal, as a shell does when its window closes, and does
// with it what it does on Linux. A kill at the close ended a shell before it
// could pass the signal to its jobs.
func TestTheCloseOfATerminalHangsItsProgramUp(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	id := createSandbox(t, e, "boxfork-sbx_ttyhup")
	startSandbox(t, e, id)
	stream, err := e.ExecTTY(ctx, id, engine.ExecSpec{Argv: []string{"/bin/sh", "-c",
		`trap "exit 3" HUP; echo ready; while :; do sleep 0.1; done`}}, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 256)
	var shown string
	for !strings.Contains(shown, "ready") {
		n, err := stream.Stdout.Read(buf)
		shown += string(buf[:n])
		if err != nil {
			t.Fatalf("the terminal showed %q and ended: %v", shown, err)
		}
	}
	stream.Close()
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if code, err := stream.Wait(wctx); err != nil || code != 3 {
		t.Fatalf("the program ended with %d, %v; want 3, the status its handler of SIGHUP gives", code, err)
	}
}

// The output ends with the program also while a job that it left in the
// background writes all the time: what the terminal held at the end comes,
// and then the output ends within ttyBound. Such a job kept the client of a
// shell that exited waiting for as long as it wrote.
func TestATerminalSessionEndsWithItsProgramWhileAJobWritesOn(t *testing.T) {
	e := newEngine(t)
	ctx := context.Background()
	id := createSandbox(t, e, "boxfork-sbx_ttywriter")
	startSandbox(t, e, id)
	stream, err := e.ExecTTY(ctx, id, engine.ExecSpec{Argv: []string{"/bin/sh", "-c",
		`(trap "" HUP; : >up; while :; do echo x; sleep 0.1; done) & while [ ! -e up ]; do sleep 0.05; done; echo last; exit 4`}}, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if out := readAll(t, stream.Stdout, ttyDrain+ttyBound+3*time.Second); !strings.Contains(out, "last") {
		t.Fatalf("the terminal showed %q, without the last line of the program", out)
	}
	if code, err := stream.Wait(ctx); err != nil || code != 4 {
		t.Fatalf("the program ended with %d, %v; want 4", code, err)
	}
}
