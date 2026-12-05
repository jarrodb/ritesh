package screen

import (
	"context"
	"unicode/utf8"

	"github.com/jarrodb/ritesh/server/tool"
)

// Key is one key: a rune typed, or a named key (Name set, Rune 0).
type Key struct {
	Rune rune
	// Name is up, down, left, right, home, end, pgup, pgdn, enter, tab,
	// backspace, delete, esc, or f1 to f4; empty for a rune.
	Name string
}

// Keys reads t's keys until ctx ends or they end. Nil t, or a terminal whose
// stdin is not the terminal, gives a channel that closes when ctx ends.
func Keys(ctx context.Context, t *tool.Term) <-chan Key {
	ch := make(chan Key, 16)
	if t == nil || t.In == nil {
		go func() { <-ctx.Done(); close(ch) }()
		return ch
	}
	go func() {
		defer close(ch)
		buf := make([]byte, 256)
		var pending []byte
		for {
			n, err := t.In.Read(buf)
			pending = append(pending, buf[:n]...)
			for {
				k, used := Parse(pending)
				if used == 0 {
					break
				}
				pending = pending[used:]
				if k == (Key{}) {
					continue
				}
				select {
				case ch <- k:
				case <-ctx.Done():
					return
				}
			}
			if err != nil || ctx.Err() != nil {
				return
			}
		}
	}()
	return ch
}

// seqs are the escape sequences terminals send for named keys.
var seqs = map[string]string{
	"\x1b[A": "up", "\x1b[B": "down", "\x1b[C": "right", "\x1b[D": "left",
	"\x1bOA": "up", "\x1bOB": "down", "\x1bOC": "right", "\x1bOD": "left",
	"\x1b[H": "home", "\x1b[F": "end", "\x1bOH": "home", "\x1bOF": "end",
	"\x1b[1~": "home", "\x1b[4~": "end", "\x1b[3~": "delete",
	"\x1b[5~": "pgup", "\x1b[6~": "pgdn",
	"\x1bOP": "f1", "\x1bOQ": "f2", "\x1bOR": "f3", "\x1bOS": "f4",
}

// Parse reads the first key of b and how many bytes it took; 0 when b ends
// in the middle of one. A sequence it does not know is taken whole as the
// zero Key.
func Parse(b []byte) (Key, int) {
	if len(b) == 0 {
		return Key{}, 0
	}
	switch b[0] {
	case '\r', '\n':
		return Key{Name: "enter"}, 1
	case '\t':
		return Key{Name: "tab"}, 1
	case 0x7f, 0x08:
		return Key{Name: "backspace"}, 1
	case 0x1b:
		if len(b) == 1 {
			return Key{Name: "esc"}, 1
		}
		if b[1] != '[' && b[1] != 'O' {
			return Key{Name: "esc"}, 1
		}
		// ESC [ or ESC O, parameters, then a final byte.
		for i := 2; i < len(b); i++ {
			if b[i] >= 0x40 && b[i] <= 0x7e {
				return Key{Name: seqs[string(b[:i+1])]}, i + 1
			}
		}
		return Key{}, 0
	}
	if b[0] < 0x20 {
		return Key{}, 1
	}
	if !utf8.FullRune(b) {
		return Key{}, 0
	}
	r, n := utf8.DecodeRune(b)
	return Key{Rune: r}, n
}
