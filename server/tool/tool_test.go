package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"
)

type probeIn struct {
	Target   string   `json:"target" arg:"1" jsonschema:"the host to probe"`
	Count    int      `json:"count,omitempty" short:"c" jsonschema:"how many probes"`
	V4       bool     `json:"v4,omitempty" short:"4"`
	V6       bool     `json:"v6,omitempty" short:"6"`
	Verbose  bool     `json:"verbose,omitempty" short:"v"`
	Resolver []string `json:"resolver,omitempty" short:"r"`
	Wait     float64  `json:"wait,omitempty"`
	Extra    []string `json:"extra,omitempty" arg:"rest"`
}

type probeOut struct {
	Target   string   `json:"target"`
	Count    int      `json:"count"`
	V4       bool     `json:"v4"`
	V6       bool     `json:"v6"`
	Verbose  bool     `json:"verbose"`
	Resolver []string `json:"resolver"`
	Wait     float64  `json:"wait"`
	Extra    []string `json:"extra"`
}

type probeEvent struct {
	Seq int `json:"seq"`
}

// probeTool echoes its input as its result, after one event per count.
func probeTool(run func(ctx context.Context, in probeIn) error) Tool[probeIn, probeOut, probeEvent] {
	return Tool[probeIn, probeOut, probeEvent]{
		Name:    "probe",
		Summary: "probe a host",
		Timeout: time.Second,
		Schema: func(s *Schema) {
			c := s.Properties["count"]
			c.Default = json.RawMessage("3")
			c.Minimum, c.Maximum = ptr(1.0), ptr(20.0)
		},
		Run: func(ctx context.Context, _ Call, in probeIn, emit func(probeEvent)) (probeOut, error) {
			if run != nil {
				if err := run(ctx, in); err != nil {
					return probeOut{}, err
				}
			}
			for i := range in.Count {
				emit(probeEvent{Seq: i + 1})
			}
			return probeOut(in), nil
		},
		Text: Text[probeOut, probeEvent]{
			Event: func(w io.Writer, ev probeEvent, _ Render) error {
				_, err := fmt.Fprintf(w, "seq %d\n", ev.Seq)
				return err
			},
			Result: func(w io.Writer, out probeOut, _ Render) error {
				_, err := fmt.Fprintf(w, "%s: %d\n", out.Target, out.Count)
				return err
			},
		},
	}
}

func ptr[T any](v T) *T { return &v }

type result struct {
	code           int
	stdout, stderr string
}

func cli(t *testing.T, r *Registry, words ...string) result {
	t.Helper()
	return cliCtx(t.Context(), r, words...)
}

func cliCtx(ctx context.Context, r *Registry, words ...string) result {
	var out, errb bytes.Buffer
	code := CLI(ctx, r, words, IO{Stdout: &out, Stderr: &errb})
	return result{code, out.String(), errb.String()}
}

func registry(t *testing.T, run func(ctx context.Context, in probeIn) error) *Registry {
	t.Helper()
	r := NewRegistry()
	if err := Register(r, probeTool(run)); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestArgv(t *testing.T) {
	r := registry(t, nil)
	tests := []struct {
		name  string
		words []string
		want  string // the result as compact JSON, or "" for a usage error
		err   string
	}{
		{"positional and default", []string{"example.com"}, `{"target":"example.com","count":3,"v4":false,"v6":false,"verbose":false,"resolver":null,"wait":0,"extra":null}`, ""},
		{"--name value", []string{"--count", "5", "h"}, `"count":5`, ""},
		{"--name=value", []string{"--count=5", "h"}, `"count":5`, ""},
		{"-c5", []string{"-c5", "h"}, `"count":5`, ""},
		{"-c 5", []string{"-c", "5", "h"}, `"count":5`, ""},
		{"combined booleans", []string{"-46v", "h"}, `"v4":true,"v6":true,"verbose":true`, ""},
		{"booleans then a value", []string{"-4c2", "h"}, `"count":2,"v4":true`, ""},
		{"--no-name", []string{"--no-verbose", "h"}, `"verbose":false`, ""},
		{"slices repeat", []string{"-r", "a", "--resolver", "b", "h"}, `"resolver":["a","b"]`, ""},
		{"flags between arguments", []string{"h", "-c", "2", "x", "y"}, `"count":2`, ""},
		{"rest", []string{"h", "x", "y"}, `"extra":["x","y"]`, ""},
		{"-- ends flags", []string{"--", "-c"}, `"target":"-c"`, ""},
		{"a dash and a digit is a value", []string{"-1"}, `"target":"-1"`, ""},
		{"a lone dash is a value", []string{"-"}, `"target":"-"`, ""},
		{"a float", []string{"--wait", "0.5", "h"}, `"wait":0.5`, ""},
		{"missing required", []string{}, "", "target"},
		{"scalar twice", []string{"-c1", "-c2", "h"}, "", "given twice"},
		{"boolean twice", []string{"-4", "-4", "h"}, "", "given twice"},
		{"unknown long", []string{"--nope", "h"}, "", "unknown flag --nope"},
		{"unknown short", []string{"-z", "h"}, "", "unknown flag -z"},
		{"boolean with a value", []string{"--v4=true", "h"}, "", "takes no value"},
		{"not a number", []string{"-c", "x", "h"}, "", "whole number"},
		{"needs a value", []string{"h", "--count"}, "", "needs a value"},
		{"over the maximum", []string{"-c", "21", "h"}, "", "maximum"},
		{"json and jsonl", []string{"--jsonl", "h"}, "", "cannot both"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			words := append([]string{"probe", "--json"}, tt.words...)
			got := cli(t, r, words...)
			if tt.want == "" {
				if got.code != ExitUsage || !strings.Contains(got.stderr, tt.err) || !strings.Contains(got.stderr, "usage: probe") {
					t.Fatalf("want exit 2 with %q and the usage, got %+v", tt.err, got)
				}
				return
			}
			if got.code != ExitOK {
				t.Fatalf("exit %d: %s", got.code, got.stderr)
			}
			var v any
			if err := json.Unmarshal([]byte(got.stdout), &v); err != nil {
				t.Fatalf("not JSON: %q", got.stdout)
			}
			compact, _ := json.Marshal(v)
			if !strings.Contains(sortedJSON(t, got.stdout), strings.Trim(tt.want, "{}")) && string(compact) != tt.want {
				t.Fatalf("got %s, want it to contain %s", sortedJSON(t, got.stdout), tt.want)
			}
		})
	}
}

func TestArgvSingleDash(t *testing.T) {
	r := NewRegistry()
	p := probeTool(nil)
	p.SingleDash = true
	if err := Register(r, p); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		words []string
		want  string
		err   string
	}{
		{"-name value", []string{"-count", "5", "h"}, `"count":5`, ""},
		{"-name=value", []string{"-count=5", "h"}, `"count":5`, ""},
		{"--name still works", []string{"--count", "5", "h"}, `"count":5`, ""},
		{"a boolean", []string{"-verbose", "h"}, `"verbose":true`, ""},
		{"a dash and a digit is a value", []string{"-1"}, `"target":"-1"`, ""},
		{"-- ends flags", []string{"--", "-count"}, `"target":"-count"`, ""},
		{"no clusters", []string{"-46", "h"}, `"target":"-46"`, ""},
		{"a short flag alone", []string{"-4", "h"}, `"v4":true`, ""},
		{"a short flag with its value", []string{"-c", "5", "h"}, `"count":5`, ""},
		{"no unknown flags", []string{"-z", "h"}, "", "unknown flag --z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cli(t, r, append([]string{"probe", "-json"}, tt.words...)...)
			if tt.want == "" {
				if got.code != ExitUsage || !strings.Contains(got.stderr, tt.err) {
					t.Fatalf("want exit 2 with %q, got %+v", tt.err, got)
				}
				return
			}
			if got.code != ExitOK || !strings.Contains(sortedJSON(t, got.stdout), strings.Trim(tt.want, "{}")) {
				t.Fatalf("got %+v, want %s", got, tt.want)
			}
		})
	}
}

// sortedJSON re-encodes a result in the field order of probeOut.
func sortedJSON(t *testing.T, s string) string {
	t.Helper()
	var out probeOut
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func TestFormats(t *testing.T) {
	r := registry(t, nil)
	tests := []struct {
		name  string
		words []string
		want  string
	}{
		{"text: events, then the result", []string{"probe", "-c2", "h"}, "seq 1\nseq 2\nh: 2\n"},
		{"json: the result only", []string{"probe", "--json", "-c1", "h"}, "{\n  \"target\": \"h\",\n  \"count\": 1,"},
		{"jsonl: tagged events, then the result", []string{"probe", "--jsonl", "-c2", "h"}, "{\"event\":{\"seq\":1}}\n{\"event\":{\"seq\":2}}\n{\"result\":{\"target\":\"h\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := cli(t, r, tt.words...)
			if got.code != ExitOK || !strings.HasPrefix(got.stdout, tt.want) {
				t.Fatalf("got %+v, want stdout starting %q", got, tt.want)
			}
		})
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		name   string
		run    func(ctx context.Context, in probeIn) error
		ctx    func(context.Context) context.Context
		code   int
		stderr string
		status Status
	}{
		{"success", nil, nil, ExitOK, "", StatusOK},
		{"Fail", func(context.Context, probeIn) error { return Fail("no route to %s", "h") }, nil, ExitFailed, "probe: no route to h", StatusFailed},
		{"unexpected error", func(context.Context, probeIn) error { return errors.New("boom") }, nil, ExitInternal, "internal error: boom", StatusInternal},
		{"panic", func(context.Context, probeIn) error { panic("kaboom") }, nil, ExitInternal, "internal error: panic: kaboom", StatusInternal},
		{"the tool's timeout", func(ctx context.Context, _ probeIn) error { <-ctx.Done(); return ctx.Err() }, nil, ExitTimeout, "stopped after 1s", StatusTimeout},
		{"interrupted", func(ctx context.Context, _ probeIn) error { <-ctx.Done(); return ctx.Err() },
			func(ctx context.Context) context.Context {
				c, cancel := context.WithCancel(ctx)
				cancel()
				return c
			}, ExitInterrupted, "", StatusInterrupted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := registry(t, tt.run)
			var got []Outcome
			r.Hooks.Record = func(_ context.Context, _ Call, o Outcome) { got = append(got, o) }
			ctx := t.Context()
			if tt.ctx != nil {
				ctx = tt.ctx(ctx)
			}
			res := cliCtx(ctx, r, "probe", "h")
			if res.code != tt.code || !strings.Contains(res.stderr, tt.stderr) {
				t.Fatalf("got %+v, want exit %d with %q", res, tt.code, tt.stderr)
			}
			if len(got) != 1 || got[0].Status != tt.status {
				t.Fatalf("recorded %+v, want one %s", got, tt.status)
			}
		})
	}
}

func TestResultFailsItsSchema(t *testing.T) {
	r := NewRegistry()
	MustRegister(r, Tool[struct{}, struct {
		X float64 `json:"x"`
	}, None]{
		Name: "nan",
		Run: func(context.Context, Call, struct{}, func(None)) (struct {
			X float64 `json:"x"`
		}, error) {
			return struct {
				X float64 `json:"x"`
			}{math.NaN()}, nil
		},
	})
	if got := cli(t, r, "nan"); got.code != ExitInternal || !strings.Contains(got.stderr, "internal error") {
		t.Fatalf("got %+v, want exit 70", got)
	}
}

func TestHooks(t *testing.T) {
	r := registry(t, nil)
	var admitted, recorded int
	var last Outcome
	r.Hooks = Hooks{
		Admit: func(_ context.Context, c Call) error {
			admitted++
			if c.Principal != "local" || c.Adapter != "cli" || c.Tool != "probe" {
				t.Errorf("call = %+v", c)
			}
			if admitted == 2 {
				return errors.New("over the quota")
			}
			return nil
		},
		Record: func(_ context.Context, _ Call, o Outcome) { recorded++; last = o },
	}
	if got := cli(t, r, "probe", "h"); got.code != ExitOK || admitted != 1 || recorded != 1 {
		t.Fatalf("run 1: %+v, admitted %d, recorded %d", got, admitted, recorded)
	}
	if got := cli(t, r, "probe", "h"); got.code != ExitFailed || !strings.Contains(got.stderr, "over the quota") || last.Status != StatusRefused {
		t.Fatalf("run 2: %+v, last %+v", got, last)
	}
	if got := cli(t, r, "probe", "-c", "99", "h"); got.code != ExitUsage || admitted != 2 || recorded != 2 {
		t.Fatalf("rejected input reached the hooks: %+v, admitted %d, recorded %d", got, admitted, recorded)
	}
}

func TestRegisterRefuses(t *testing.T) {
	run := func(context.Context, Call, struct{}, func(None)) (struct{}, error) { return struct{}{}, nil }
	tests := []struct {
		name string
		reg  func(r *Registry) error
		want string
	}{
		{"nested struct", func(r *Registry) error {
			return Register(r, Tool[struct {
				A struct{ B int } `json:"a"`
			}, struct{}, None]{Name: "x", Run: func(context.Context, Call, struct {
				A struct{ B int } `json:"a"`
			}, func(None)) (struct{}, error) {
				return struct{}{}, nil
			}})
		}, "argv takes"},
		{"a reserved name", func(r *Registry) error {
			type in struct {
				JSON bool `json:"json"`
			}
			return Register(r, Tool[in, struct{}, None]{Name: "x", Run: func(context.Context, Call, in, func(None)) (struct{}, error) { return struct{}{}, nil }})
		}, "belongs to the adapters"},
		{"a duplicate short", func(r *Registry) error {
			type in struct {
				A bool `json:"a" short:"x"`
				B bool `json:"b" short:"x"`
			}
			return Register(r, Tool[in, struct{}, None]{Name: "x", Run: func(context.Context, Call, in, func(None)) (struct{}, error) { return struct{}{}, nil }})
		}, "is taken"},
		{"-h", func(r *Registry) error {
			type in struct {
				A bool `json:"a" short:"h"`
			}
			return Register(r, Tool[in, struct{}, None]{Name: "x", Run: func(context.Context, Call, in, func(None)) (struct{}, error) { return struct{}{}, nil }})
		}, "not h"},
		{"a gap in positionals", func(r *Registry) error {
			type in struct {
				A string `json:"a" arg:"2"`
			}
			return Register(r, Tool[in, struct{}, None]{Name: "x", Run: func(context.Context, Call, in, func(None)) (struct{}, error) { return struct{}{}, nil }})
		}, "no gap"},
		{"rest that is not a slice", func(r *Registry) error {
			type in struct {
				A string `json:"a" arg:"rest"`
			}
			return Register(r, Tool[in, struct{}, None]{Name: "x", Run: func(context.Context, Call, in, func(None)) (struct{}, error) { return struct{}{}, nil }})
		}, "takes a slice"},
		{"a name twice", func(r *Registry) error {
			if err := Register(r, Tool[struct{}, struct{}, None]{Name: "x", Run: run}); err != nil {
				return err
			}
			return Register(r, Tool[struct{}, struct{}, None]{Name: "x", Run: run})
		}, "registered twice"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.reg(NewRegistry())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// Two tools of different types in one registry, each with its own schemas.
func TestTwoTypes(t *testing.T) {
	r := registry(t, nil)
	type addIn struct {
		A int `json:"a" arg:"1"`
		B int `json:"b" arg:"2"`
	}
	type addOut struct {
		Sum int `json:"sum"`
	}
	MustRegister(r, Tool[addIn, addOut, None]{
		Name: "add",
		Run: func(_ context.Context, _ Call, in addIn, _ func(None)) (addOut, error) {
			return addOut{in.A + in.B}, nil
		},
	})
	if got := cli(t, r, "add", "2", "40"); got.code != ExitOK || got.stdout != "{\n  \"sum\": 42\n}\n" {
		t.Fatalf("add: %+v", got)
	}
	tools := r.Tools()
	if len(tools) != 2 || tools[0].Name != "probe" || tools[1].Name != "add" || tools[1].Event != nil || tools[0].Event == nil {
		t.Fatalf("tools: %+v", tools)
	}
	if tools[1].Usage != "add [flags] <a> <b>" {
		t.Fatalf("usage = %q", tools[1].Usage)
	}
}

func TestHelp(t *testing.T) {
	r := registry(t, nil)
	got := cli(t, r, "probe", "--help")
	for _, want := range []string{"usage: probe [flags] <target> [extra...]", "-c, --count integer", "how many probes (default 3)", "--jsonl"} {
		if !strings.Contains(got.stdout, want) {
			t.Fatalf("help lacks %q:\n%s", want, got.stdout)
		}
	}
	if list := cli(t, r); !strings.Contains(list.stdout, "probe  probe a host") {
		t.Fatalf("list: %q", list.stdout)
	}
	if got := cli(t, r, "nope"); got.code != ExitUsage {
		t.Fatalf("unknown tool: %+v", got)
	}
}

func TestReviewCases(t *testing.T) {
	t.Run("integers stay exact", func(t *testing.T) {
		type in struct {
			N int64  `json:"n" arg:"1"`
			U uint64 `json:"u,omitempty"`
		}
		type out struct {
			N int64  `json:"n"`
			U uint64 `json:"u"`
		}
		r := NewRegistry()
		MustRegister(r, Tool[in, out, None]{Name: "n", Run: func(_ context.Context, _ Call, i in, _ func(None)) (out, error) { return out(i), nil }})
		got := cli(t, r, "n", "--json", "--u", "18446744073709551615", "9007199254740993")
		if got.code != ExitOK || !strings.Contains(got.stdout, `"n": 9007199254740993`) || !strings.Contains(got.stdout, `"u": 18446744073709551615`) {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a default fills a field the schema marks required", func(t *testing.T) {
		type in struct {
			Port int `json:"port"`
		}
		r := NewRegistry()
		MustRegister(r, Tool[in, in, None]{
			Name:   "p",
			Schema: func(s *Schema) { s.Properties["port"].Default = json.RawMessage("443") },
			Run:    func(_ context.Context, _ Call, i in, _ func(None)) (in, error) { return i, nil },
		})
		if got := cli(t, r, "p", "--json"); got.code != ExitOK || !strings.Contains(got.stdout, `"port": 443`) {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a panicking renderer is an internal error", func(t *testing.T) {
		r := NewRegistry()
		tl := probeTool(nil)
		tl.Text.Result = func(io.Writer, probeOut, Render) error { panic("render") }
		MustRegister(r, tl)
		var recorded Status
		r.Hooks.Record = func(_ context.Context, _ Call, o Outcome) { recorded = o.Status }
		if got := cli(t, r, "probe", "h"); got.code != ExitInternal || recorded != StatusInternal {
			t.Fatalf("got %+v, recorded %s", got, recorded)
		}
	})
	t.Run("an event that fails to render fails the run", func(t *testing.T) {
		r := NewRegistry()
		tl := probeTool(nil)
		tl.Text.Event = func(io.Writer, probeEvent, Render) error { return errors.New("closed pipe") }
		MustRegister(r, tl)
		if got := cli(t, r, "probe", "h"); got.code != ExitInternal || !strings.Contains(got.stderr, "closed pipe") {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a failed write fails the run", func(t *testing.T) {
		r := registry(t, nil)
		var errb bytes.Buffer
		code := CLI(t.Context(), r, []string{"probe", "--jsonl", "h"}, IO{Stdout: failWriter{}, Stderr: &errb})
		if code != ExitInternal {
			t.Fatalf("exit %d, %s", code, errb.String())
		}
	})
	t.Run("adapter flags take no value", func(t *testing.T) {
		r := registry(t, nil)
		for _, w := range []string{"--json=false", "--jsonl=x", "--help=x"} {
			if got := cli(t, r, "probe", w, "h"); got.code != ExitUsage || !strings.Contains(got.stderr, "takes no value") {
				t.Fatalf("%s: %+v", w, got)
			}
		}
	})
	t.Run("rest keeps argv order", func(t *testing.T) {
		r := registry(t, nil)
		got := cli(t, r, "probe", "--json", "h", "x", "--extra", "y", "z")
		if !strings.Contains(sortedJSON(t, got.stdout), `"extra":["x","y","z"]`) {
			t.Fatalf("got %s", got.stdout)
		}
	})
	t.Run("registration refuses no- collisions and the name help", func(t *testing.T) {
		type in struct {
			Foo   bool `json:"foo"`
			NoFoo bool `json:"no-foo"`
		}
		run := func(context.Context, Call, in, func(None)) (struct{}, error) { return struct{}{}, nil }
		if err := Register(NewRegistry(), Tool[in, struct{}, None]{Name: "x", Run: run}); err == nil || !strings.Contains(err.Error(), "collides") {
			t.Fatalf("no- collision: %v", err)
		}
		type none struct{}
		if err := Register(NewRegistry(), Tool[none, none, None]{Name: "help", Run: func(context.Context, Call, none, func(None)) (none, error) { return none{}, nil }}); err == nil {
			t.Fatal("a tool named help was registered")
		}
	})
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("closed pipe") }

func TestReviewCases2(t *testing.T) {
	t.Run("a tool that ignores its context still times out", func(t *testing.T) {
		block := make(chan struct{})
		defer close(block)
		r := registry(t, func(context.Context, probeIn) error { <-block; return nil })
		if got := cli(t, r, "probe", "h"); got.code != ExitTimeout {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("an enum compares big integers exactly", func(t *testing.T) {
		type in struct {
			N int64 `json:"n" arg:"1"`
		}
		r := NewRegistry()
		MustRegister(r, Tool[in, in, None]{
			Name:   "e",
			Schema: func(s *Schema) { s.Properties["n"].Enum = []any{json.Number("9007199254740993")} },
			Run:    func(_ context.Context, _ Call, i in, _ func(None)) (in, error) { return i, nil },
		})
		if got := cli(t, r, "e", "9007199254740993"); got.code != ExitOK {
			t.Fatalf("the enum value was refused: %+v", got)
		}
		if got := cli(t, r, "e", "9007199254740992"); got.code != ExitUsage {
			t.Fatalf("a value one off was taken: %+v", got)
		}
	})
	t.Run("a float32 out of range is the caller's error and reaches no hook", func(t *testing.T) {
		type in struct {
			F float32 `json:"f" arg:"1"`
		}
		r := NewRegistry()
		MustRegister(r, Tool[in, in, None]{Name: "f", Run: func(_ context.Context, _ Call, i in, _ func(None)) (in, error) { return i, nil }})
		admitted := false
		r.Hooks.Admit = func(context.Context, Call) error { admitted = true; return nil }
		if got := cli(t, r, "f", "1e100"); got.code != ExitUsage || admitted {
			t.Fatalf("got %+v, admitted %v", got, admitted)
		}
	})
	t.Run("a render failure outranks a later Fail", func(t *testing.T) {
		r := NewRegistry()
		tl := probeTool(nil)
		tl.Run = func(_ context.Context, _ Call, _ probeIn, emit func(probeEvent)) (probeOut, error) {
			emit(probeEvent{Seq: 1})
			return probeOut{}, Fail("unreachable")
		}
		tl.Text.Event = func(io.Writer, probeEvent, Render) error { return errors.New("closed pipe") }
		MustRegister(r, tl)
		if got := cli(t, r, "probe", "h"); got.code != ExitInternal {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a slice of booleans is refused", func(t *testing.T) {
		type in struct {
			B []bool `json:"b"`
		}
		err := Register(NewRegistry(), Tool[in, struct{}, None]{Name: "b", Run: func(context.Context, Call, in, func(None)) (struct{}, error) { return struct{}{}, nil }})
		if err == nil || !strings.Contains(err.Error(), "no argv form") {
			t.Fatalf("err = %v", err)
		}
	})
}

type panicOut struct{}

func (panicOut) MarshalJSON() ([]byte, error) { panic("marshal") }

func TestReviewCases3(t *testing.T) {
	t.Run("a panic in the result's MarshalJSON is an internal error", func(t *testing.T) {
		r := NewRegistry()
		MustRegister(r, Tool[struct{}, panicOut, None]{Name: "m", Run: func(context.Context, Call, struct{}, func(None)) (panicOut, error) { return panicOut{}, nil }})
		if got := cli(t, r, "m"); got.code != ExitInternal || !strings.Contains(got.stderr, "panic: marshal") {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a big integer default stays exact", func(t *testing.T) {
		type in struct {
			N int64 `json:"n,omitempty"`
		}
		r := NewRegistry()
		MustRegister(r, Tool[in, in, None]{
			Name:   "d",
			Schema: func(s *Schema) { s.Properties["n"].Default = json.RawMessage("9007199254740993") },
			Run:    func(_ context.Context, _ Call, i in, _ func(None)) (in, error) { return i, nil },
		})
		if got := cli(t, r, "d", "--json"); !strings.Contains(got.stdout, `"n": 9007199254740993`) {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a positional set by its flag is skipped", func(t *testing.T) {
		type in struct {
			A string `json:"a" arg:"1"`
			B string `json:"b" arg:"2"`
		}
		r := NewRegistry()
		MustRegister(r, Tool[in, in, None]{Name: "p", Run: func(_ context.Context, _ Call, i in, _ func(None)) (in, error) { return i, nil }})
		if got := cli(t, r, "p", "--json", "--a", "one", "two"); got.code != ExitOK || !strings.Contains(got.stdout, `"b": "two"`) {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("a slice without omitempty is required", func(t *testing.T) {
		type in struct {
			Names []string `json:"names" arg:"rest"`
		}
		r := NewRegistry()
		MustRegister(r, Tool[in, in, None]{Name: "s", Run: func(_ context.Context, _ Call, i in, _ func(None)) (in, error) { return i, nil }})
		if got := cli(t, r, "s"); got.code != ExitUsage {
			t.Fatalf("got %+v", got)
		}
		if got := cli(t, r, "s", "a"); got.code != ExitOK {
			t.Fatalf("got %+v", got)
		}
	})
	t.Run("names the CLI takes are refused", func(t *testing.T) {
		run := func(context.Context, Call, struct{}, func(None)) (struct{}, error) { return struct{}{}, nil }
		for _, n := range []string{"help", "-h", "--help", ".", "..", "two words", "a/b", "ünï", strings.Repeat("x", 129)} {
			if err := Register(NewRegistry(), Tool[struct{}, struct{}, None]{Name: n, Run: run}); err == nil {
				t.Fatalf("%s was registered", n)
			}
		}
	})
	t.Run("a stuck event write does not hold back the timeout", func(t *testing.T) {
		block := make(chan struct{})
		defer close(block)
		r := NewRegistry()
		tl := probeTool(nil)
		tl.Text.Event = func(io.Writer, probeEvent, Render) error { <-block; return nil }
		MustRegister(r, tl)
		if got := cli(t, r, "probe", "-c1", "h"); got.code != ExitTimeout {
			t.Fatalf("got %+v", got)
		}
	})
}

// writeSizes records the size of each Write.
type writeSizes struct{ sizes []int }

func (w *writeSizes) Write(p []byte) (int, error) {
	w.sizes = append(w.sizes, len(p))
	return len(p), nil
}

func TestLargeOutputStreams(t *testing.T) {
	r := NewRegistry()
	tl := probeTool(nil)
	tl.Text.Result = func(w io.Writer, _ probeOut, _ Render) error {
		for range 50 {
			if _, err := io.WriteString(w, strings.Repeat("x", 1023)+"\n"); err != nil {
				return err
			}
		}
		// One write larger than the buffer.
		_, err := io.WriteString(w, strings.Repeat("y", 50*1024))
		return err
	}
	MustRegister(r, tl)
	var out writeSizes
	if code := CLI(t.Context(), r, []string{"probe", "-c1", "h"}, IO{Stdout: &out, Stderr: io.Discard}); code != ExitOK {
		t.Fatalf("exit %d", code)
	}
	total := 0
	for _, n := range out.sizes {
		if n > chunkSize {
			t.Fatalf("a write of %d bytes", n)
		}
		total += n
	}
	// The event "seq 1\n" is one write; the result streams in chunks.
	if out.sizes[0] != len("seq 1\n") || len(out.sizes) < 4 || total != len("seq 1\n")+100*1024 {
		t.Fatalf("writes %v", out.sizes)
	}
}

func unsuccessfulTool(msg string) Tool[probeIn, probeOut, None] {
	return Tool[probeIn, probeOut, None]{
		Name: "loss", Summary: "a result that did not succeed",
		Run: func(_ context.Context, _ Call, in probeIn, _ func(None)) (probeOut, error) {
			return probeOut{Target: in.Target}, Unsuccessful("%s", msg)
		},
		Text: Text[probeOut, None]{Result: func(w io.Writer, o probeOut, _ Render) error {
			_, err := fmt.Fprintf(w, "--- %s statistics ---\n", o.Target)
			return err
		}},
	}
}

func TestUnsuccessful(t *testing.T) {
	for _, tt := range []struct {
		name, msg, flag, stdout, stderr string
	}{
		{"the result, then exit 1", "", "", "--- h statistics ---\n", ""},
		{"with a message", "100% packet loss", "", "--- h statistics ---\n", "loss: 100% packet loss\n"},
		{"as JSON", "", "--json", "{\n  \"target\": \"h\",", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRegistry()
			MustRegister(r, unsuccessfulTool(tt.msg))
			var got []Status
			r.Hooks.Record = func(_ context.Context, _ Call, o Outcome) { got = append(got, o.Status) }
			words := []string{"loss", "h"}
			if tt.flag != "" {
				words = append(words, tt.flag)
			}
			res := cli(t, r, words...)
			if res.code != ExitFailed || !strings.HasPrefix(res.stdout, tt.stdout) || res.stderr != tt.stderr {
				t.Fatalf("%+v", res)
			}
			if len(got) != 1 || got[0] != StatusFailed {
				t.Fatalf("recorded %v", got)
			}
		})
	}
}
