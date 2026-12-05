package tool

import (
	"context"
	"io"
)

// Term is the client's terminal, given to a run that may draw on it full
// screen: over rite.1 when the client offered term.screen and stdout is the
// terminal, and never with --json or --jsonl. The screen package draws on
// it.
type Term struct {
	// Out is the terminal. A run switches to the alternate screen
	// (ESC [ ? 1049 h) before drawing and back (ESC [ ? 1049 l) when done;
	// the client restores the terminal if it does not.
	Out io.Writer
	// In is the keys as the terminal encodes them, once the run is on the
	// alternate screen; nil when stdin is not the terminal. ^C stays an
	// interrupt: the run's context ends.
	In io.Reader
	// Size is the terminal's size now.
	Size func() (cols, rows int)
}

type termKey struct{}

// TermFrom returns the terminal a run may draw on full screen, when it may.
func TermFrom(ctx context.Context) (*Term, bool) {
	t, ok := ctx.Value(termKey{}).(*Term)
	return t, ok && t != nil
}
