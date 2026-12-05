package tool

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Exit codes the CLI and rite adapters use.
const (
	ExitOK          = 0
	ExitFailed      = 1
	ExitUsage       = 2
	ExitInternal    = 70
	ExitTimeout     = 124
	ExitInterrupted = 130
)

// chunkSize bounds what a render holds before it writes: small output reaches
// Stdout in one Write, and large output streams, so the writer's limits and
// backpressure still apply.
const chunkSize = 32 << 10

func newChunkWriter(w io.Writer) *bufio.Writer {
	return bufio.NewWriterSize(splitWriter{w}, chunkSize)
}

// splitWriter passes on writes of at most chunkSize bytes: bufio hands a
// write larger than its buffer straight through.
type splitWriter struct{ w io.Writer }

func (s splitWriter) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		k, err := s.w.Write(p[:min(len(p), chunkSize)])
		n += k
		if err != nil {
			return n, err
		}
		if k == 0 {
			return n, io.ErrShortWrite
		}
		p = p[k:]
	}
	return n, nil
}

// IO is where a run writes. Color is set only when Stdout is a terminal.
// Each event and the result reach Stdout in one Write, up to 32 KiB.
type IO struct {
	Stdout io.Writer
	Stderr io.Writer
	Color  bool
	// Term, when set, is the terminal a run may draw on full screen
	// (TermFrom); not with --json or --jsonl.
	Term *Term
	// Log, when set, receives the details of internal errors, and Stderr gets
	// only "internal error": the caller is not the operator. Nil: Stderr gets
	// the details, as in a shell.
	Log *slog.Logger
}

// CLI runs `args[0] args[1:]...` as a command in a shell, as Principal
// "local", and returns its exit code. With no args, or `help`, it lists the
// tools.
func CLI(ctx context.Context, r *Registry, args []string, o IO) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		listTools(o.Stdout, r)
		return ExitOK
	}
	return r.Run(ctx, Call{Principal: "local", Adapter: "cli", Tool: args[0]}, args[1:], o)
}

// Run runs one tool from argv: the CLI's and the rite adapter's path.
func (r *Registry) Run(ctx context.Context, c Call, words []string, o IO) int {
	e, ok := r.get(c.Tool)
	if !ok {
		_, _ = fmt.Fprintf(o.Stderr, "%s: unknown tool\n", c.Tool)
		return ExitUsage
	}
	inf := e.info()
	args, af, err := parseArgv(words, inf.Flags, inf.SingleDash)
	if err == nil && af.json && af.jsonl {
		err = usageErr("--json and --jsonl cannot both be given")
	}
	if af.help && err == nil {
		writeHelp(o.Stdout, inf)
		return ExitOK
	}
	var in any
	if err == nil {
		in, err = e.prepare(args)
		if err != nil {
			err = usageErr("%s", err)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintf(o.Stderr, "%s: %v\nusage: %s\n", c.Tool, err, inf.Usage)
		return ExitUsage
	}

	start := time.Now()
	record := func(s Status, err error) {
		if r.Hooks.Record != nil {
			r.Hooks.Record(ctx, c, Outcome{Status: s, Duration: time.Since(start), Err: err})
		}
	}
	if r.Hooks.Admit != nil {
		if err := r.Hooks.Admit(ctx, c); err != nil {
			_, _ = fmt.Fprintf(o.Stderr, "%s: %v\n", c.Tool, err)
			record(StatusRefused, err)
			return ExitFailed
		}
	}

	render := Render{Color: o.Color}
	internal := func(err error) {
		if o.Log != nil {
			o.Log.Error("tool: internal error", "tool", c.Tool, "principal", c.Principal, "adapter", c.Adapter, "err", err)
			_, _ = fmt.Fprintf(o.Stderr, "%s: internal error\n", c.Tool)
			return
		}
		_, _ = fmt.Fprintf(o.Stderr, "%s: internal error: %v\n", c.Tool, err)
	}
	// wmu orders writes to Stdout; emu guards renderErr alone, so reading it
	// never waits on a write that is stuck.
	var wmu, emu sync.Mutex
	var renderErr error // the first event that failed to render
	var done atomic.Bool
	failed := func() error {
		emu.Lock()
		defer emu.Unlock()
		return renderErr
	}
	emit := func(ev any) {
		if done.Load() || failed() != nil {
			return
		}
		wmu.Lock()
		defer wmu.Unlock()
		if done.Load() {
			return // events after the run returned are dropped
		}
		var err error
		switch {
		case af.jsonl:
			err = writeJSONLine(o.Stdout, map[string]any{"event": ev})
		case af.json:
		default:
			w := newChunkWriter(o.Stdout)
			if err = e.renderEvent(w, ev, render); err == nil {
				err = w.Flush()
			}
		}
		if err != nil {
			emu.Lock()
			if renderErr == nil {
				renderErr = err
			}
			emu.Unlock()
		}
	}

	if o.Term != nil && !af.json && !af.jsonl {
		ctx = context.WithValue(ctx, termKey{}, o.Term)
	}
	out, status, err := runGuarded(ctx, e, c, in, emit, toolTimeout(e))
	done.Store(true)
	// A failed event render or write outranks how the run ended.
	if renderErr := failed(); renderErr != nil {
		internal(renderErr)
		record(StatusInternal, renderErr)
		return ExitInternal
	}
	unsuccessful, withResult := asUnsuccessful(err)
	switch status {
	case StatusOK:
	case StatusFailed:
		if withResult {
			break // the result is written, then the run fails
		}
		_, _ = fmt.Fprintf(o.Stderr, "%s: %v\n", c.Tool, err)
		record(status, err)
		return ExitFailed
	case StatusTimeout:
		_, _ = fmt.Fprintf(o.Stderr, "%s: stopped after %s\n", c.Tool, toolTimeout(e))
		record(status, err)
		return ExitTimeout
	case StatusInterrupted:
		record(status, err)
		return ExitInterrupted
	default:
		internal(err)
		record(status, err)
		return ExitInternal
	}
	if verr := guard(func() error { return e.validateOut(out) }); verr != nil {
		verr = fmt.Errorf("the result does not match its schema: %w", verr)
		internal(verr)
		record(StatusInternal, verr)
		return ExitInternal
	}

	// The tool returned, so no event of its own is mid-write.
	wmu.Lock()
	defer wmu.Unlock()
	werr := guard(func() error {
		switch {
		case af.jsonl:
			return writeJSONLine(o.Stdout, map[string]any{"result": out})
		case af.json:
			b, err := json.MarshalIndent(out, "", "  ")
			if err == nil {
				_, err = fmt.Fprintf(o.Stdout, "%s\n", b)
			}
			return err
		}
		w := newChunkWriter(o.Stdout)
		if err := e.renderResult(w, out, render); err != nil {
			return err
		}
		return w.Flush()
	})
	if werr != nil {
		internal(werr)
		record(StatusInternal, werr)
		return ExitInternal
	}
	if withResult {
		if unsuccessful.msg != "" {
			_, _ = fmt.Fprintf(o.Stderr, "%s: %s\n", c.Tool, unsuccessful.msg)
		}
		record(StatusFailed, err)
		return ExitFailed
	}
	record(StatusOK, nil)
	return ExitOK
}

func toolTimeout(e entry) time.Duration {
	if t, ok := e.(interface{ timeout() time.Duration }); ok {
		return t.timeout()
	}
	return 0
}

func (e *typed[In, Out, Event]) timeout() time.Duration { return e.t.Timeout }

// errToolTimeout marks the tool's own timeout, apart from the caller's.
var errToolTimeout = errors.New("tool timeout")

// runGuarded runs a tool with its timeout and turns a panic into an internal
// error, then says how the run ended. It stops waiting when the timeout passes
// or the caller gives up, even if the tool ignores its context; such a tool's
// goroutine runs on, and its later events are dropped.
func runGuarded(ctx context.Context, e entry, c Call, in any, emit func(any), limit time.Duration) (any, Status, error) {
	rctx, cancel := context.WithCancel(ctx)
	if limit > 0 {
		rctx, cancel = context.WithTimeoutCause(ctx, limit, errToolTimeout)
	}
	defer cancel()
	type res struct {
		out      any
		err      error
		panicked bool
	}
	done := make(chan res, 1)
	go func() {
		var r res
		defer func() {
			if p := recover(); p != nil {
				r = res{err: fmt.Errorf("panic: %v", p), panicked: true}
			}
			done <- r
		}()
		r.out, r.err = e.run(rctx, c, in, emit)
	}()
	var out any
	var err error
	select {
	case r := <-done:
		if r.panicked {
			return nil, StatusInternal, r.err
		}
		out, err = r.out, r.err
	case <-rctx.Done():
	}
	switch {
	case ctx.Err() != nil:
		return nil, StatusInterrupted, ctx.Err()
	case errors.Is(context.Cause(rctx), errToolTimeout):
		return nil, StatusTimeout, errToolTimeout
	case err == nil:
		return out, StatusOK, nil
	}
	if _, ok := asUnsuccessful(err); ok {
		return out, StatusFailed, err
	}
	switch {
	case IsFail(err):
		return nil, StatusFailed, err
	}
	return nil, StatusInternal, err
}

func writeJSONLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", b)
	return err
}

// guard runs f, turning a panic (a MarshalJSON of the tool's, say) into an error.
func guard(f func() error) (err error) {
	defer recoverInto(&err)
	return f()
}

// recoverInto turns a panic in tool-supplied code into an error.
func recoverInto(err *error) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("panic: %v", p)
	}
}

func listTools(w io.Writer, r *Registry) {
	tools := r.Tools()
	width := 0
	for _, t := range tools {
		width = max(width, len(t.Name))
	}
	for _, t := range tools {
		_, _ = fmt.Fprintf(w, "  %-*s  %s\n", width, t.Name, t.Summary)
	}
}

func writeHelp(w io.Writer, inf *Info) {
	_, _ = fmt.Fprintf(w, "usage: %s\n", inf.Usage)
	if inf.Summary != "" {
		_, _ = fmt.Fprintf(w, "\n%s\n", inf.Summary)
	}
	var lines [][2]string
	for _, f := range inf.Flags {
		var name string
		switch {
		case f.Arg != "":
			name = "<" + f.Name + ">"
		case f.Short != "":
			name = "-" + f.Short + ", --" + f.Name
		default:
			name = "    --" + f.Name
		}
		if f.Arg == "" && f.Type != "boolean" {
			name += " " + f.Type
		}
		help := f.Help
		if f.Default != nil && f.Type != "boolean" {
			help = strings.TrimSpace(fmt.Sprintf("%s (default %v)", help, f.Default))
		}
		if f.Repeat && f.Arg == "" {
			help = strings.TrimSpace(help + " (repeats)")
		}
		lines = append(lines, [2]string{name, help})
	}
	lines = append(lines, [2]string{"    --json", "print the result as JSON"}, [2]string{"    --jsonl", "print each event, then the result, as JSON lines"})
	width := 0
	for _, l := range lines {
		width = max(width, len(l[0]))
	}
	_, _ = fmt.Fprintln(w)
	for _, l := range lines {
		_, _ = fmt.Fprintf(w, "  %-*s  %s\n", width, l[0], l[1])
	}
}
