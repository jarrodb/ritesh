package sensor

import (
	"testing"
	"time"
)

// writesProgram records each write, and reports it on writes.
type writesProgram struct {
	Program
	writes chan string
}

func (p writesProgram) Write(b []byte) (int, error) {
	p.writes <- string(b)
	return len(b), nil
}

func TestQueuedInputOfReplacedAttachmentDropped(t *testing.T) {
	p := writesProgram{writes: make(chan string, 4)}
	before, now := &conn{}, &conn{}
	s := &termSession{prog: p, in: make(chan queued, inputQueue), stop: make(chan struct{})}
	s.cur.Store(&attKey{att: 2, conn: now})
	defer close(s.stop)
	// Queued under attachment 1, which attachment 2 has since replaced, and
	// under an attachment 2 of the connection before this one.
	s.in <- queued{conn: now, att: 1, data: []byte("old")}
	s.in <- queued{conn: before, att: 2, data: []byte("earlier connection")}
	s.in <- queued{conn: now, att: 2, data: []byte("new")}
	go s.writeInput()
	select {
	case got := <-p.writes:
		if got != "new" {
			t.Fatalf("program got %q first, want %q", got, "new")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no input reached the program")
	}
}
