package guest

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
)

// The words of an engine that could not start the helper are read as words,
// and a stream that starts with a frame or an answer is left whole to its
// reader.
func TestTheFirstCheckTellsTheWordsOfAnEngineFromTheHelper(t *testing.T) {
	const words = "OCI runtime exec failed: exec failed: unable to start container process: procReady not received\r\n"
	for _, check := range []func(*bufio.Reader) (string, bool){NotFrames, NotAnAnswer} {
		got, ok := check(bufio.NewReader(strings.NewReader(words)))
		if !ok || got != strings.TrimSpace(words) {
			t.Fatalf("the words of the engine: %q, %v", got, ok)
		}
	}

	var frame bytes.Buffer
	WriteFrame(&frame, FrameExit, []byte(`{"exit_code":3}`))
	r := bufio.NewReader(&frame)
	if _, ok := NotFrames(r); ok {
		t.Fatal("a frame was taken for the words of an engine")
	}
	if typ, p, err := ReadFrame(r); err != nil || typ != FrameExit || string(p) != `{"exit_code":3}` {
		t.Fatalf("the frame after the check: %x %q %v", typ, p, err)
	}

	r = bufio.NewReader(strings.NewReader(`{"ok":true}` + "\n"))
	if _, ok := NotAnAnswer(r); ok {
		t.Fatal("an answer was taken for the words of an engine")
	}
	if line, _ := r.ReadString('\n'); line != `{"ok":true}`+"\n" {
		t.Fatalf("the answer after the check: %q", line)
	}

	// Text that runs on past the bound is not an engine's line: it is left
	// to the reader, which says what is wrong with it.
	r = bufio.NewReaderSize(io.MultiReader(strings.NewReader(strings.Repeat("a", 64<<10)), blocked{}), 64<<10)
	if _, ok := NotFrames(r); ok {
		t.Fatal("text without end was taken for the words of an engine")
	}
	if r.Buffered() == 0 {
		t.Fatal("the check took what it then left")
	}

	// A control character of the words does not reach a message.
	got, _ := NotFrames(bufio.NewReader(strings.NewReader("OCI \x1b]0;title\x07 failed")))
	if strings.ContainsAny(got, "\x1b\x07") {
		t.Fatalf("%q", got)
	}
}

// blocked is a stream that has more to come.
type blocked struct{}

func (blocked) Read([]byte) (int, error) { select {} }

// The first check holds because each frame type is a control character.
func TestEachFrameTypeIsBelowTheFirstPrintableCharacter(t *testing.T) {
	for _, typ := range []byte{FrameSpec, FrameStdin, FrameStdinEOF, FrameSignal, FrameClose, FrameResize, FrameExitRead, FrameBeat, FrameHello, FrameStarted, FrameStdout, FrameStderr, FrameExit} {
		if typ >= 0x20 {
			t.Errorf("frame type 0x%02x is printable, so the words of an engine could start with it", typ)
		}
	}
}
