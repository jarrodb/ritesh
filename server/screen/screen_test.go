package screen

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/jarrodb/ritesh/server/tool"
)

func TestFlushSendsChanges(t *testing.T) {
	var b bytes.Buffer
	s := New(&b, 10, 3)
	s.Put(0, 0, "hi", Style{})
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "\x1b[0m\x1b[H\x1b[2J\x1b[1;1H\x1b[0mhi\x1b[0m" {
		t.Fatalf("first: %q", got)
	}
	b.Reset()
	if err := s.Flush(); err != nil || b.Len() != 0 {
		t.Fatalf("nothing changed: %q %v", b.String(), err)
	}
	s.Put(0, 1, "o", Style{Bold: true})
	s.Put(2, 8, "abc", Style{Colors: true, FG: Red, BG: Default})
	_ = s.Flush()
	if got := b.String(); got != "\x1b[1;2H\x1b[0;1mo\x1b[3;9H\x1b[0;31;49mab\x1b[0m" {
		t.Fatalf("diff: %q", got)
	}
}

func TestDrawing(t *testing.T) {
	s := New(io.Discard, 12, 4)
	s.Box(0, 0, 4, 12, "mtr", Style{})
	s.Put(1, 1, "a\x1bb", Style{})
	row := func(r int) string {
		var out strings.Builder
		for c := range 12 {
			out.WriteRune(s.back[r*12+c].r)
		}
		return out.String()
	}
	if row(0) != "┌ mtr ─────┐" || row(1) != "│a b       │" || row(3) != "└──────────┘" {
		t.Fatalf("%q\n%q\n%q", row(0), row(1), row(3))
	}
	if c := s.Put(5, 0, "off screen", Style{}); c != 0 {
		t.Fatal(c)
	}
}

func TestOpenAndClose(t *testing.T) {
	var b bytes.Buffer
	cols, rows := 20, 5
	s, err := Open(&tool.Term{Out: &b, Size: func() (int, int) { return cols, rows }})
	if err != nil || !strings.HasPrefix(b.String(), "\x1b[?1049h") {
		t.Fatalf("%q %v", b.String(), err)
	}
	cols = 30
	if !s.Sync() {
		t.Fatal("resize not seen")
	}
	if c, _ := s.Size(); c != 30 {
		t.Fatal(c)
	}
	_ = s.Close()
	_ = s.Close()
	if strings.Count(b.String(), "\x1b[?1049l") != 1 {
		t.Fatalf("%q", b.String())
	}
}

func TestParse(t *testing.T) {
	for in, want := range map[string]Key{
		"q": {Rune: 'q'}, "é": {Rune: 'é'}, "\r": {Name: "enter"}, "\x7f": {Name: "backspace"},
		"\x1b[A": {Name: "up"}, "\x1bOB": {Name: "down"}, "\x1b[5~": {Name: "pgup"}, "\x1b": {Name: "esc"},
	} {
		if k, n := Parse([]byte(in)); k != want || n != len(in) {
			t.Errorf("%q: %+v %d", in, k, n)
		}
	}
	if _, n := Parse([]byte("\x1b[1")); n != 0 {
		t.Fatal("an unfinished sequence was taken")
	}
	if _, n := Parse([]byte{0xc3}); n != 0 {
		t.Fatal("half a rune was taken")
	}
}

func TestKeys(t *testing.T) {
	r, w := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ch := Keys(ctx, &tool.Term{In: r})
	go func() { _, _ = w.Write([]byte("a\x1b[")); _, _ = w.Write([]byte("Bq")); _ = w.Close() }()
	var got []Key
	for k := range ch {
		got = append(got, k)
	}
	if len(got) != 3 || got[0].Rune != 'a' || got[1].Name != "down" || got[2].Rune != 'q' {
		t.Fatalf("%+v", got)
	}
}
