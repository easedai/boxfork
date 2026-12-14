//go:build linux || darwin

package guest

import (
	"bytes"
	"io"
	"os"
	"testing"
	"time"
)

// The end takes no more than its cap into memory, also from an output that
// holds more: a job that writes all the time cannot hold the end.
func TestTheTakeOfTheEndStopsAtItsCap(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if _, err := w.Write(bytes.Repeat([]byte("x"), 10000)); err != nil {
		t.Fatal(err)
	}
	if got := takeNow(r, 1000, time.Second); len(got) > 1000 {
		t.Fatalf("the take got %d bytes, more than its cap of 1000", len(got))
	}
}

// What the reader of an output did not take when the program ended reaches
// it after the end, in order, and then the end of the output, while a job
// still holds the output open.
func TestAnEndingReaderGivesWhatTheOutputHeldAtTheEnd(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	out := NewEndingReader(r)
	w.Write([]byte("first "))
	buf := make([]byte, 6)
	if n, err := io.ReadFull(out, buf); n != 6 || err != nil || string(buf) != "first " {
		t.Fatalf("read %q, %v", buf[:n], err)
	}
	got := make(chan string)
	go func() {
		b, _ := io.ReadAll(out)
		got <- string(b)
	}()
	// A read waits now; then the program writes its last bytes and ends.
	time.Sleep(100 * time.Millisecond)
	w.Write([]byte("second"))
	time.Sleep(100 * time.Millisecond)
	w.Write([]byte(" third"))
	out.End()
	select {
	case s := <-got:
		if s != "second third" {
			t.Fatalf("after the end the reader got %q, want %q", s, "second third")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the output did not end after End")
	}
}
