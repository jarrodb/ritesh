package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// InputError is input that fails parsing or the tool's schema. It reaches
// no hook.
type InputError struct{ Err error }

func (e *InputError) Error() string { return e.Err.Error() }
func (e *InputError) Unwrap() error { return e.Err }

// ErrUnknownTool is Invoke's error for a name the registry does not hold.
var ErrUnknownTool = errors.New("unknown tool")

// Result is how an invoked run ended.
type Result struct {
	Status Status
	// Out is the tool's result: set for StatusOK, and for StatusFailed when
	// the tool returned Unsuccessful with a result.
	Out any
	// Message is what the caller may be told: a Fail's or an Unsuccessful's
	// text. Empty for internal errors, whose details stay with Err.
	Message string
	Err     error
}

// Invoke runs one tool from JSON input, through the hooks, for a host that
// carries runs over a transport of its own. emit receives each event as the
// tool's Event value. emit should not block: Invoke does not wait for it, so
// an event in progress when the run ends may finish after Invoke returns,
// and none starts after. The error is
// non-nil only when the run never started: ErrUnknownTool, or an
// *InputError.
func (r *Registry) Invoke(ctx context.Context, c Call, input json.RawMessage, emit func(ev any)) (Result, error) {
	e, ok := r.get(c.Tool)
	if !ok {
		return Result{}, fmt.Errorf("%s: %w", c.Tool, ErrUnknownTool)
	}
	args, err := decodeArgs(input, e.info())
	if err != nil {
		return Result{}, &InputError{Err: err}
	}
	in, err := e.prepare(args)
	if err != nil {
		return Result{}, &InputError{Err: err}
	}

	start := time.Now()
	record := func(res Result) Result {
		if r.Hooks.Record != nil {
			r.Hooks.Record(ctx, c, Outcome{Status: res.Status, Duration: time.Since(start), Err: res.Err})
		}
		return res
	}
	if r.Hooks.Admit != nil {
		if err := r.Hooks.Admit(ctx, c); err != nil {
			return record(Result{Status: StatusRefused, Message: err.Error(), Err: err}), nil
		}
	}

	// mu orders the tool's events; done drops those that start after the
	// run ended. Nothing here waits on emit once the run is over.
	var mu sync.Mutex
	var done atomic.Bool
	send := func(ev any) {
		if emit == nil || done.Load() {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if !done.Load() {
			emit(ev)
		}
	}
	out, status, err := runGuarded(ctx, e, c, in, send, toolTimeout(e))
	done.Store(true)

	switch status {
	case StatusOK:
	case StatusFailed:
		if u, ok := asUnsuccessful(err); ok {
			if verr := guard(func() error { return e.validateOut(out) }); verr != nil {
				return record(Result{Status: StatusInternal, Err: fmt.Errorf("the result does not match its schema: %w", verr)}), nil
			}
			return record(Result{Status: StatusFailed, Out: out, Message: u.msg, Err: err}), nil
		}
		return record(Result{Status: StatusFailed, Message: err.Error(), Err: err}), nil
	case StatusTimeout:
		return record(Result{Status: status, Message: fmt.Sprintf("stopped after %s", toolTimeout(e)), Err: err}), nil
	case StatusInterrupted:
		return record(Result{Status: status, Err: err}), nil
	default:
		return record(Result{Status: StatusInternal, Err: err}), nil
	}
	if verr := guard(func() error { return e.validateOut(out) }); verr != nil {
		return record(Result{Status: StatusInternal, Err: fmt.Errorf("the result does not match its schema: %w", verr)}), nil
	}
	return record(Result{Status: StatusOK, Out: out}), nil
}

// decodeArgs reads JSON arguments with exact numbers: each becomes int64,
// uint64, or float64 by its field's type. Empty input is no arguments.
func decodeArgs(input json.RawMessage, inf *Info) (map[string]any, error) {
	args := map[string]any{}
	// No arguments: empty input, or the null MCP clients send for a tool
	// called without any.
	if trimmed := bytes.TrimSpace(input); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return args, nil
	}
	d := json.NewDecoder(bytes.NewReader(input))
	d.UseNumber()
	if err := d.Decode(&args); err != nil {
		return nil, err
	}
	if args == nil {
		return nil, errors.New("input must be an object")
	}
	flags := map[string]Flag{}
	for _, f := range inf.Flags {
		flags[f.Name] = f
	}
	for k, v := range args {
		args[k] = exactNumbers(v, flags[k])
	}
	return args, nil
}
