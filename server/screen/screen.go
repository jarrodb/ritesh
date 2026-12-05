// Package screen draws full screen on a terminal, as ncurses does: a grid of
// cells written to with Put, Fill, and Box, and Flush, which sends only the
// cells that changed since the last Flush. Keys reads the keys.
//
// A tool gets its terminal from tool.TermFrom when the client lets it draw:
//
//	t, ok := tool.TermFrom(ctx)
//	if !ok { /* print lines instead */ }
//	s := screen.Open(t)
//	defer s.Close()
//	for k := range screen.Keys(ctx, t) { ... s.Put(0, 0, "hi", screen.Style{Bold: true}); s.Flush() }
//
// One cell holds one rune: wide runes (CJK, most emoji) are not measured.
package screen

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/jarrodb/ritesh/server/tool"
)

// Color is a terminal color: Default, one of the 16 named, or 16 to 255 of
// the 256-color palette.
type Color int16

// The named colors.
const (
	Default Color = -1
	Black   Color = iota - 1
	Red
	Green
	Yellow
	Blue
	Magenta
	Cyan
	White
	BrightBlack
	BrightRed
	BrightGreen
	BrightYellow
	BrightBlue
	BrightMagenta
	BrightCyan
	BrightWhite
)

// Style is how a cell's rune is drawn. The zero Style is plain, in the
// terminal's own colors.
type Style struct {
	Bold, Dim, Italic, Underline, Reverse bool
	// FG and BG are the colors; the zero value is Black, so use Default, or
	// leave Colors false.
	FG, BG Color
	// Colors says FG and BG are set; without it the terminal's own are used.
	Colors bool
}

func (st Style) sgr() string {
	parts := []string{"0"}
	if st.Bold {
		parts = append(parts, "1")
	}
	if st.Dim {
		parts = append(parts, "2")
	}
	if st.Italic {
		parts = append(parts, "3")
	}
	if st.Underline {
		parts = append(parts, "4")
	}
	if st.Reverse {
		parts = append(parts, "7")
	}
	if st.Colors {
		parts = append(parts, color(st.FG, 30), color(st.BG, 40))
	}
	return "\x1b[" + strings.Join(parts, ";") + "m"
}

func color(c Color, base int) string {
	switch {
	case c < 0:
		return fmt.Sprint(base + 9)
	case c < 8:
		return fmt.Sprint(base + int(c))
	case c < 16:
		return fmt.Sprint(base + 60 + int(c) - 8)
	}
	return fmt.Sprintf("%d;5;%d", base+8, c)
}

type cell struct {
	r  rune
	st Style
}

var blank = cell{r: ' '}

// Screen is a grid of cells on a terminal.
type Screen struct {
	out        io.Writer
	cols, rows int
	back       []cell // what is drawn next
	front      []cell // what the terminal shows; nil: unknown
	closed     bool
	size       func() (cols, rows int)
}

// New returns a screen of cols × rows on w, which it has not switched to
// yet: Start does.
func New(w io.Writer, cols, rows int) *Screen {
	s := &Screen{out: w}
	s.resize(cols, rows)
	return s
}

// Open switches t to the alternate screen and returns a screen of its size.
func Open(t *tool.Term) (*Screen, error) {
	cols, rows := t.Size()
	s := New(t.Out, cols, rows)
	s.size = t.Size
	return s, s.Start()
}

// Start switches to the alternate screen and hides the cursor.
func (s *Screen) Start() error {
	s.front = nil
	_, err := io.WriteString(s.out, "\x1b[?1049h\x1b[?25l\x1b[H\x1b[2J")
	return err
}

// Close switches back from the alternate screen, showing the cursor; what
// was drawn goes with it.
func (s *Screen) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	_, err := io.WriteString(s.out, "\x1b[0m\x1b[?25h\x1b[?1049l")
	return err
}

// Size is the screen's size.
func (s *Screen) Size() (cols, rows int) { return s.cols, s.rows }

// Sync takes the terminal's size now, when the screen was opened on one,
// and says whether it changed; the next Flush redraws everything then.
func (s *Screen) Sync() bool {
	if s.size == nil {
		return false
	}
	cols, rows := s.size()
	if cols == s.cols && rows == s.rows {
		return false
	}
	s.resize(cols, rows)
	return true
}

func (s *Screen) resize(cols, rows int) {
	s.cols, s.rows = max(cols, 0), max(rows, 0)
	s.back = make([]cell, s.cols*s.rows)
	for i := range s.back {
		s.back[i] = blank
	}
	s.front = nil
}

// Clear blanks every cell.
func (s *Screen) Clear() {
	for i := range s.back {
		s.back[i] = blank
	}
}

// Put writes text at row, col (from 0) in st, cut at the right edge.
// Control characters are drawn as spaces. It returns the column after it.
func (s *Screen) Put(row, col int, text string, st Style) int {
	if row < 0 || row >= s.rows {
		return col
	}
	for _, r := range text {
		if col >= s.cols {
			break
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			r = ' '
		}
		if col >= 0 {
			s.back[row*s.cols+col] = cell{r: r, st: st}
		}
		col++
	}
	return col
}

// Fill sets every cell of the h × w rectangle at row, col to r in st.
func (s *Screen) Fill(row, col, h, w int, r rune, st Style) {
	line := strings.Repeat(string(r), max(w, 0))
	for i := range max(h, 0) {
		s.Put(row+i, col, line, st)
	}
}

// Box draws a single-line box around the h × w rectangle at row, col, with
// title in its top edge when not empty.
func (s *Screen) Box(row, col, h, w int, title string, st Style) {
	if h < 2 || w < 2 {
		return
	}
	s.Put(row, col, "┌"+strings.Repeat("─", w-2)+"┐", st)
	for i := 1; i < h-1; i++ {
		s.Put(row+i, col, "│", st)
		s.Put(row+i, col+w-1, "│", st)
	}
	s.Put(row+h-1, col, "└"+strings.Repeat("─", w-2)+"┘", st)
	if title != "" && w > 4 {
		t := []rune(" " + title + " ")
		if len(t) > w-2 {
			t = t[:w-2]
		}
		s.Put(row, col+1, string(t), st)
	}
}

// Flush sends the cells that changed since the last Flush, in one write,
// and leaves the cursor hidden where it last drew.
func (s *Screen) Flush() error {
	var b bytes.Buffer
	full := s.front == nil || len(s.front) != len(s.back)
	if full {
		b.WriteString("\x1b[0m\x1b[H\x1b[2J")
		s.front = make([]cell, len(s.back))
		for i := range s.front {
			s.front[i] = blank
		}
	}
	cur := -1 // the cursor's cell index; -1: unknown
	var style Style
	styled := false
	for i, c := range s.back {
		if c == s.front[i] {
			continue
		}
		if i != cur {
			fmt.Fprintf(&b, "\x1b[%d;%dH", i/s.cols+1, i%s.cols+1)
		}
		if !styled || c.st != style {
			b.WriteString(c.st.sgr())
			style, styled = c.st, true
		}
		var rb [utf8.UTFMax]byte
		b.Write(rb[:utf8.EncodeRune(rb[:], c.r)])
		s.front[i] = c
		cur = i + 1
		// The terminal's cursor does not wrap onto the next row by itself
		// in a way worth relying on: the next row is addressed again.
		if cur%s.cols == 0 {
			cur = -1
		}
	}
	if b.Len() == 0 {
		return nil
	}
	b.WriteString("\x1b[0m")
	if _, err := s.out.Write(b.Bytes()); err != nil {
		// What the terminal shows is unknown now: the next Flush redraws.
		s.front = nil
		return err
	}
	return nil
}
