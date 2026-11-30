package tool

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestInvoke(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name     string
		run      func(ctx context.Context, in probeIn) error
		admit    error
		input    string
		status   Status
		message  string
		events   int
		out      bool
		startErr func(error) bool
	}{
		{name: "ok with events", input: `{"target":"h","count":2}`, status: StatusOK, events: 2, out: true},
		{name: "defaults applied", input: `{"target":"h"}`, status: StatusOK, events: 3, out: true},
		{name: "input fails the schema", input: `{"count":2}`, startErr: func(err error) bool { var ie *InputError; return errors.As(err, &ie) }},
		{name: "input is not JSON", input: `{`, startErr: func(err error) bool { var ie *InputError; return errors.As(err, &ie) }},
		{name: "refused", input: `{"target":"h"}`, admit: errors.New("busy"), status: StatusRefused, message: "busy"},
		{name: "fail", input: `{"target":"h"}`, run: func(context.Context, probeIn) error { return Fail("no route") }, status: StatusFailed, message: "no route"},
		{name: "internal keeps its details", input: `{"target":"h"}`, run: func(context.Context, probeIn) error { return boom }, status: StatusInternal},
		{name: "panic", input: `{"target":"h"}`, run: func(context.Context, probeIn) error { panic("x") }, status: StatusInternal},
		{name: "timeout", input: `{"target":"h"}`, run: func(ctx context.Context, _ probeIn) error { <-ctx.Done(); return ctx.Err() }, status: StatusTimeout, message: "stopped after 1s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := registry(t, tt.run)
			var recorded []Status
			r.Hooks.Admit = func(context.Context, Call) error { return tt.admit }
			r.Hooks.Record = func(_ context.Context, _ Call, o Outcome) { recorded = append(recorded, o.Status) }
			var events []probeEvent
			res, err := r.Invoke(t.Context(), Call{Principal: "p", Adapter: "x", Tool: "probe"}, json.RawMessage(tt.input), func(ev any) {
				events = append(events, ev.(probeEvent))
			})
			if tt.startErr != nil {
				if err == nil || !tt.startErr(err) {
					t.Fatalf("err = %v", err)
				}
				if len(recorded) != 0 {
					t.Fatalf("hooks saw input that failed: %v", recorded)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != tt.status || res.Message != tt.message || len(events) != tt.events || (res.Out != nil) != tt.out {
				t.Fatalf("got %+v with %d events", res, len(events))
			}
			if len(recorded) != 1 || recorded[0] != tt.status {
				t.Fatalf("recorded %v", recorded)
			}
		})
	}
}

func TestInvokeUnknown(t *testing.T) {
	r := registry(t, nil)
	if _, err := r.Invoke(t.Context(), Call{Tool: "nope"}, nil, nil); !errors.Is(err, ErrUnknownTool) {
		t.Fatalf("err = %v", err)
	}
}

func TestInvokeUnsuccessful(t *testing.T) {
	r := NewRegistry()
	MustRegister(r, Tool[probeIn, probeOut, None]{
		Name: "lossy",
		Run: func(_ context.Context, _ Call, in probeIn, _ func(None)) (probeOut, error) {
			return probeOut{Target: in.Target}, Unsuccessful("100%% loss")
		},
	})
	res, err := r.Invoke(t.Context(), Call{Tool: "lossy"}, json.RawMessage(`{"target":"h"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusFailed || res.Message != "100% loss" || res.Out.(probeOut).Target != "h" {
		t.Fatalf("got %+v", res)
	}
}

func TestInvokeInputShapes(t *testing.T) {
	type bigIn struct {
		N int64 `json:"n"`
	}
	r := NewRegistry()
	MustRegister(r, Tool[bigIn, bigIn, None]{
		Name: "big",
		Run:  func(_ context.Context, _ Call, in bigIn, _ func(None)) (bigIn, error) { return in, nil },
	})
	res, err := r.Invoke(t.Context(), Call{Tool: "big"}, json.RawMessage(`{"n":9007199254740993}`), nil)
	if err != nil || res.Out.(bigIn).N != 9007199254740993 {
		t.Fatalf("large integer: %+v, %v", res, err)
	}
	for _, in := range []string{`null`, `[]`, `"x"`} {
		var ie *InputError
		if _, err := r.Invoke(t.Context(), Call{Tool: "big"}, json.RawMessage(in), nil); !errors.As(err, &ie) {
			t.Fatalf("%s: err = %v", in, err)
		}
	}
}

func TestInvokeBlockedEmit(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	// The first event blocks forever; the tool's timeout still ends the run.
	r2 := NewRegistry()
	MustRegister(r2, Tool[probeIn, probeOut, probeEvent]{
		Name: "slow", Timeout: 50 * time.Millisecond,
		Run: func(ctx context.Context, _ Call, _ probeIn, emit func(probeEvent)) (probeOut, error) {
			emit(probeEvent{Seq: 1})
			<-ctx.Done()
			return probeOut{}, ctx.Err()
		},
	})
	res, err := r2.Invoke(t.Context(), Call{Tool: "slow"}, json.RawMessage(`{"target":"h"}`), func(any) { <-block })
	if err != nil || res.Status != StatusTimeout {
		t.Fatalf("got %+v, %v", res, err)
	}
}
