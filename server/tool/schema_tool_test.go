package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jarrodb/ritesh/server"
)

// schemaRegistry holds one SchemaTool that echoes its arguments.
func schemaRegistry(t *testing.T) *Registry {
	t.Helper()
	min0 := 0.0
	r := NewRegistry()
	err := RegisterSchema(r, SchemaTool{
		Name:    "things.update",
		Summary: "update a thing",
		Input: &Schema{
			Type: "object",
			Properties: map[string]*Schema{
				"tenant": {Type: "string", Description: "the tenant"},
				"thing":  {Type: "string"},
				"name":   {Type: "string"},
				"limit":  {Type: "integer", Minimum: &min0},
				"active": {Type: "boolean"},
				"tags":   {Type: "array", Items: &Schema{Type: "string"}},
				"flags":  {Type: "array", Items: &Schema{Type: "boolean"}},
				"mode":   {Type: "string", Default: json.RawMessage(`"fast"`)},
			},
			PropertyOrder: []string{"tenant", "thing"},
			Required:      []string{"tenant", "thing"},
		},
		Positional: []string{"tenant", "thing"},
		Run: func(_ context.Context, c Call, a Args) (any, error) {
			return map[string]any{"tool": c.Tool, "args": a}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSchemaToolCLI(t *testing.T) {
	r := schemaRegistry(t)
	tests := []struct {
		name  string
		words []string
		want  string
		code  int
	}{
		{"positionals only: absent flags stay absent", []string{"things.update", "acme", "t1"}, `"args":{"tenant":"acme","thing":"t1"}`, 0},
		{"flags", []string{"things.update", "acme", "t1", "--name", "x", "--limit", "3", "--tags", "a", "--tags", "b", "--active"},
			`"args":{"active":true,"limit":3,"name":"x","tags":["a","b"],"tenant":"acme","thing":"t1"}`, 0},
		{"boolean array", []string{"things.update", "acme", "t1", "--flags", "true", "--flags", "false"}, `"flags":[true,false]`, 0},
		{"missing positional", []string{"things.update", "acme"}, "", 2},
		{"negative unsigned", []string{"things.update", "acme", "t1", "--limit", "-1"}, "", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			code := CLI(t.Context(), r, append(tt.words, "--json"), IO{Stdout: &out, Stderr: &errb, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if code != tt.code {
				t.Fatalf("code %d, stderr %s", code, errb.String())
			}
			if tt.want != "" && !strings.Contains(compact(t, out.Bytes()), tt.want) {
				t.Fatalf("out %s, want %s", out.String(), tt.want)
			}
		})
	}
}

func compact(t *testing.T, b []byte) string {
	t.Helper()
	var c bytes.Buffer
	if err := json.Compact(&c, b); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return c.String()
}

func TestSchemaToolUsage(t *testing.T) {
	inf := schemaRegistry(t).Tools()[0]
	if !strings.HasPrefix(inf.Usage, "things.update [flags] <tenant> <thing>") {
		t.Fatalf("usage %q", inf.Usage)
	}
	if inf.Flags[0].Help != "the tenant" || !inf.Flags[0].Required {
		t.Fatalf("flag %+v", inf.Flags[0])
	}
}

func TestSchemaToolInvokeKeepsNumbersExact(t *testing.T) {
	r := schemaRegistry(t)
	res, err := r.Invoke(t.Context(), Call{Tool: "things.update"}, json.RawMessage(`{"tenant":"a","thing":"b","limit":9007199254740993}`), nil)
	if err != nil || res.Status != StatusOK {
		t.Fatalf("%v %+v", err, res)
	}
	b, _ := json.Marshal(res.Out)
	if !strings.Contains(string(b), `"limit":9007199254740993`) || strings.Contains(string(b), `"name"`) {
		t.Fatalf("out %s", b)
	}
}

func TestSchemaToolMCP(t *testing.T) {
	cs := mcpClient(t, schemaRegistry(t), nil)
	list, err := cs.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 1 {
		t.Fatalf("%v %+v", err, list)
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "things.update", Arguments: map[string]any{"tenant": "a", "thing": "b", "name": "n"}})
	if err != nil || res.IsError {
		t.Fatalf("%v %+v", err, res)
	}
	if got := textOf(res); !strings.Contains(got, `"name": "n"`) || strings.Contains(got, `"limit"`) {
		t.Fatalf("text %s", got)
	}
	res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "things.update", Arguments: map[string]any{"tenant": "a"}})
	if err == nil && !res.IsError {
		t.Fatalf("a call missing a required argument ran: %s", textOf(res))
	}
}

func TestRegisterSchemaRefuses(t *testing.T) {
	run := func(context.Context, Call, Args) (any, error) { return nil, nil }
	for _, tt := range []struct {
		name string
		s    SchemaTool
	}{
		{"not an object", SchemaTool{Name: "a", Run: run, Input: &Schema{Type: "string"}}},
		{"nested object", SchemaTool{Name: "a", Run: run, Input: &Schema{Type: "object", Properties: map[string]*Schema{"x": {Type: "object"}}}}},
		{"reserved name", SchemaTool{Name: "a", Run: run, Input: &Schema{Type: "object", Properties: map[string]*Schema{"json": {Type: "string"}}}}},
		{"positional named twice", SchemaTool{Name: "a", Run: run, Input: &Schema{Type: "object", Properties: map[string]*Schema{"x": {Type: "string"}, "y": {Type: "string"}}}, Positional: []string{"x", "x", "y"}}},
		{"unknown positional", SchemaTool{Name: "a", Run: run, Input: &Schema{Type: "object"}, Positional: []string{"x"}}},
		{"no run", SchemaTool{Name: "a", Input: &Schema{Type: "object"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := RegisterSchema(NewRegistry(), tt.s); err == nil {
				t.Fatal("registered")
			}
		})
	}
}

func TestSchemaToolMCPKeepsIntegersExactAndFillsNoDefault(t *testing.T) {
	cs := mcpClient(t, schemaRegistry(t), nil)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "things.update",
		Arguments: json.RawMessage(`{"tenant":"a","thing":"b","limit":9007199254740993}`)})
	if err != nil || res.IsError {
		t.Fatalf("%v %+v", err, res)
	}
	got := textOf(res)
	if !strings.Contains(got, `"limit": 9007199254740993`) || strings.Contains(got, `"mode"`) {
		t.Fatalf("text %s", got)
	}
}

func TestSchemaToolFillsNoDefaultOnArgv(t *testing.T) {
	var out bytes.Buffer
	if code := CLI(t.Context(), schemaRegistry(t), []string{"things.update", "a", "b", "--json"}, IO{Stdout: &out, Stderr: io.Discard}); code != 0 {
		t.Fatalf("code %d", code)
	}
	if strings.Contains(out.String(), "mode") {
		t.Fatalf("a default was filled: %s", out.String())
	}
}

func TestSchemaToolNilResult(t *testing.T) {
	r := NewRegistry()
	var rendered bool
	if err := RegisterSchema(r, SchemaTool{
		Name:  "nothing",
		Input: &Schema{Type: "object"},
		Run:   func(context.Context, Call, Args) (any, error) { return nil, nil },
		Text: func(w io.Writer, out any, _ Render) error {
			rendered = out == nil
			_, err := io.WriteString(w, "none\n")
			return err
		},
	}); err != nil {
		t.Fatal(err)
	}
	res, err := mcpClient(t, r, nil).CallTool(t.Context(), &mcp.CallToolParams{Name: "nothing"})
	if err != nil || res.IsError || textOf(res) != "none\n" || !rendered {
		t.Fatalf("%v %+v rendered=%v", err, res, rendered)
	}
}

func TestSchemaToolOverRite(t *testing.T) {
	c := dialRiteWith(t, schemaRegistry(t), RiteOptions{})
	cmds := c.hello(server.CapToolSchema)["commands"].([]any)
	if len(cmds) != 1 {
		t.Fatalf("commands %v", cmds)
	}
	run := c.run(1, "things.update", "a", "b", "--name", "n", "--json")
	if run.code != 0 || !strings.Contains(strings.Join(run.stdout, ""), `"name": "n"`) {
		t.Fatalf("run %+v", run)
	}
}

func TestSchemaToolMCPTakesNullArguments(t *testing.T) {
	r := NewRegistry()
	if err := RegisterSchema(r, SchemaTool{
		Name:  "nothing",
		Input: &Schema{Type: "object"},
		Run:   func(context.Context, Call, Args) (any, error) { return map[string]any{"ok": true}, nil },
	}); err != nil {
		t.Fatal(err)
	}
	res, err := mcpClient(t, r, nil).CallTool(t.Context(), &mcp.CallToolParams{Name: "nothing", Arguments: nil})
	if err != nil || res.IsError {
		t.Fatalf("%v %+v", err, res)
	}
}
