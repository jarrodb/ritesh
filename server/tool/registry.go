package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Schema is a JSON Schema (draft 2020-12), as the MCP Go SDK uses.
type Schema = jsonschema.Schema

// Registry holds tools. Register adds them; the adapters serve them.
type Registry struct {
	Hooks Hooks

	mu    sync.RWMutex
	tools map[string]entry
	order []string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{tools: map[string]entry{}}
}

// Info is what adapters publish about a tool.
type Info struct {
	Name        string
	Summary     string
	Description string
	Annotations Annotations
	Input       *Schema
	Output      *Schema
	// Event is nil for a tool without events.
	Event *Schema
	// Usage is one line, generated: `name [flags] <arg> [rest...]`.
	Usage string
	// Flags are the input's fields as argv sees them, in field order.
	Flags []Flag
	// SingleDash is Tool.SingleDash: -name is --name.
	SingleDash bool
}

// Flag is one field of a tool's input as argv takes it.
type Flag struct {
	Name     string // the JSON name; --name
	Short    string // one letter, or ""
	Arg      string // "1", "2", ... for a positional, "rest" for the remainder, or ""
	Type     string // boolean, string, integer, number
	Unsigned bool   // an unsigned integer
	Repeat   bool   // a slice
	Required bool
	Help     string
	Default  any
}

// entry keeps a tool's types: each adapter method runs with In, Out, and
// Event intact (MCP's typed AddTool among them).
type entry interface {
	info() *Info
	// prepare applies defaults, validates, and decodes into In; input that
	// fails here is the caller's (exit 2) and reaches no hook.
	prepare(args map[string]any) (any, error)
	run(ctx context.Context, c Call, in any, emit func(any)) (any, error)
	addMCP(s *mcp.Server, r *Registry, o MCPOptions)
	renderEvent(w io.Writer, ev any, o Render) error
	renderResult(w io.Writer, out any, o Render) error
	validateOut(out any) error
}

// Tools lists the registered tools in the order they were registered.
func (r *Registry) Tools() []*Info {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Info, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.tools[n].info())
	}
	return out
}

func (r *Registry) get(name string) (entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.tools[name]
	return e, ok
}

// toolName is what an MCP tool name may be.
var toolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// reserved names belong to the adapters.
var reserved = []string{"help", "json", "jsonl"}

// Register adds a tool. It fails when the tool's input has a field argv
// cannot take (anything but bool, string, integers, floats, and slices of
// those), when names, short flags, or JSON names collide, when positional
// fields are misordered, when a field is named help, json, or jsonl, and
// when a name is taken.
func Register[In, Out, Event any](r *Registry, t Tool[In, Out, Event]) error {
	if err := checkTool(t.Name, t.Run != nil); err != nil {
		return err
	}
	in, err := jsonschema.For[In](nil)
	if err != nil {
		return fmt.Errorf("tool %s: input schema: %w", t.Name, err)
	}
	flags, err := flagsOf(reflect.TypeFor[In](), in)
	if err != nil {
		return fmt.Errorf("tool %s: %w", t.Name, err)
	}
	return register(r, t, in, flags, nil, true)
}

// checkTool refuses a tool without a Run and names the CLI, the file system,
// or MCP cannot take.
func checkTool(name string, hasRun bool) error {
	if name == "" || !hasRun {
		return errors.New("tool: a tool needs a Name and a Run")
	}
	if name == "help" || strings.HasPrefix(name, "-") {
		return fmt.Errorf("tool: the name %q belongs to the CLI", name)
	}
	if name == "." || name == ".." {
		return fmt.Errorf("tool: the name %q cannot be a command's file name", name)
	}
	if !toolName.MatchString(name) {
		return fmt.Errorf("tool: the name %q is not 1 to 128 of A-Z a-z 0-9 _ - . (what MCP publishes)", name)
	}
	return nil
}

// register adds a tool whose input schema and flags are known. out, when set,
// is the output schema in place of the one generated from Out. fill makes
// argv's defaults (false for an absent boolean, a property's default) fill
// absent fields; a SchemaTool passes false and keeps them absent.
func register[In, Out, Event any](r *Registry, t Tool[In, Out, Event], in *Schema, flags []Flag, out *Schema, fill bool) error {
	if t.Schema != nil {
		t.Schema(in)
	}
	if fill {
		argvDefaults(in, flags)
	}
	for i := range flags {
		p := in.Properties[flags[i].Name]
		flags[i].Help = p.Description
		flags[i].Required = slices.Contains(in.Required, flags[i].Name)
		if p.Default != nil {
			_ = json.Unmarshal(p.Default, &flags[i].Default)
		}
	}
	inR, err := in.Resolve(nil)
	if err != nil {
		return fmt.Errorf("tool %s: input schema: %w", t.Name, err)
	}
	if out == nil {
		if out, err = jsonschema.For[Out](nil); err != nil {
			return fmt.Errorf("tool %s: output schema: %w", t.Name, err)
		}
	}
	outR, err := out.Resolve(nil)
	if err != nil {
		return fmt.Errorf("tool %s: output schema: %w", t.Name, err)
	}
	var ev *Schema
	if reflect.TypeFor[Event]() != reflect.TypeFor[None]() {
		if ev, err = jsonschema.For[Event](nil); err != nil {
			return fmt.Errorf("tool %s: event schema: %w", t.Name, err)
		}
	}
	e := &typed[In, Out, Event]{t: t, inR: inR, outR: outR, schema: !fill, inf: &Info{
		Name:        t.Name,
		Summary:     t.Summary,
		Description: t.Description,
		Annotations: t.Annotations,
		Input:       in,
		Output:      out,
		Event:       ev,
		Usage:       usage(t.Name, flags),
		Flags:       flags,
		SingleDash:  t.SingleDash,
	}}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tools == nil {
		r.tools = map[string]entry{}
	}
	if _, taken := r.tools[t.Name]; taken {
		return fmt.Errorf("tool %s: registered twice", t.Name)
	}
	r.tools[t.Name] = e
	r.order = append(r.order, t.Name)
	return nil
}

// MustRegister is Register that panics, for registration at start.
func MustRegister[In, Out, Event any](r *Registry, t Tool[In, Out, Event]) {
	if err := Register(r, t); err != nil {
		panic(err)
	}
}

// argvDefaults: on argv an absent boolean is false, so a boolean defaults to
// false. A field with a default is never required: the default fills it. A
// slice is required when its field is (no omitempty, no default).
func argvDefaults(in *Schema, flags []Flag) {
	for _, f := range flags {
		p := in.Properties[f.Name]
		if f.Type == "boolean" && !f.Repeat && p.Default == nil {
			p.Default = json.RawMessage("false")
		}
		if p.Default != nil {
			in.Required = slices.DeleteFunc(in.Required, func(n string) bool { return n == f.Name })
		}
	}
	if len(in.Required) == 0 {
		in.Required = nil
	}
}

func flagsOf(t reflect.Type, in *Schema) ([]Flag, error) {
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("input must be a struct, not %s", t)
	}
	var flags []Flag
	shorts := map[string]string{}
	names := map[string]bool{}
	args := map[string]bool{}
	for i := range t.NumField() {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		name := jsonName(sf)
		if name == "-" {
			continue
		}
		if slices.Contains(reserved, name) {
			return nil, fmt.Errorf("field %s: the name %q belongs to the adapters", sf.Name, name)
		}
		if names[name] {
			return nil, fmt.Errorf("field %s: the JSON name %q is taken", sf.Name, name)
		}
		names[name] = true
		typ, repeat, ok := argvType(sf.Type)
		if ok && repeat && typ == "boolean" {
			return nil, fmt.Errorf("field %s: a slice of booleans has no argv form", sf.Name)
		}
		if !ok {
			return nil, fmt.Errorf("field %s: argv takes bool, string, integer, and float fields and slices of those, not %s", sf.Name, sf.Type)
		}
		f := Flag{Name: name, Type: typ, Repeat: repeat, Unsigned: unsigned(sf.Type), Short: sf.Tag.Get("short"), Arg: sf.Tag.Get("arg")}
		if f.Short != "" {
			if len(f.Short) != 1 || (!isLetter(f.Short[0]) && !isDigit(f.Short[0])) || f.Short == "h" {
				return nil, fmt.Errorf("field %s: short %q must be one letter or digit, not h", sf.Name, f.Short)
			}
			if other, taken := shorts[f.Short]; taken {
				return nil, fmt.Errorf("field %s: short -%s is taken by %s", sf.Name, f.Short, other)
			}
			shorts[f.Short] = sf.Name
		}
		if f.Arg != "" {
			if f.Arg == "rest" && !f.Repeat {
				return nil, fmt.Errorf("field %s: arg:\"rest\" takes a slice", sf.Name)
			}
			if args[f.Arg] {
				return nil, fmt.Errorf("field %s: arg:%q is taken", sf.Name, f.Arg)
			}
			args[f.Arg] = true
		}
		if _, ok := in.Properties[name]; !ok {
			return nil, fmt.Errorf("field %s: missing from the generated schema", sf.Name)
		}
		flags = append(flags, f)
	}
	// --no-<name> negates a boolean, so no field may be named that.
	for _, f := range flags {
		if f.Type == "boolean" && !f.Repeat && names["no-"+f.Name] {
			return nil, fmt.Errorf("the field no-%s collides with the negation of %s", f.Name, f.Name)
		}
	}
	// Positionals are numbered 1, 2, ... with no gap; rest comes last.
	for n := 1; n <= len(args); n++ {
		k := fmt.Sprint(n)
		if !args[k] && (n < len(args) || !args["rest"]) {
			return nil, fmt.Errorf("positional fields must be numbered from 1 with no gap: arg:%q is missing", k)
		}
	}
	return flags, nil
}

func jsonName(sf reflect.StructField) string {
	tag := sf.Tag.Get("json")
	name, _, _ := strings.Cut(tag, ",")
	if name == "" {
		return sf.Name
	}
	return name
}

func argvType(t reflect.Type) (typ string, repeat bool, ok bool) {
	if t.Kind() == reflect.Slice && t.Elem().Kind() != reflect.Uint8 {
		typ, _, ok = argvType(t.Elem())
		return typ, true, ok && t.Elem().Kind() != reflect.Slice
	}
	switch t.Kind() {
	case reflect.Bool:
		return "boolean", false, true
	case reflect.String:
		return "string", false, true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "integer", false, true
	case reflect.Float32, reflect.Float64:
		return "number", false, true
	}
	return "", false, false
}

func unsigned(t reflect.Type) bool {
	if t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}

func isLetter(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') }

func usage(name string, flags []Flag) string {
	var b strings.Builder
	// Every tool takes the adapter's flags (--json, --jsonl, --help).
	b.WriteString(name + " [flags]")
	var pos []Flag
	for _, f := range flags {
		if f.Arg != "" && f.Arg != "rest" {
			pos = append(pos, f)
		}
	}
	slices.SortFunc(pos, func(a, b Flag) int { return strings.Compare(fmt.Sprintf("%3s", a.Arg), fmt.Sprintf("%3s", b.Arg)) })
	for _, f := range pos {
		if f.Required {
			_, _ = fmt.Fprintf(&b, " <%s>", f.Name)
		} else {
			_, _ = fmt.Fprintf(&b, " [%s]", f.Name)
		}
	}
	for _, f := range flags {
		if f.Arg == "rest" {
			_, _ = fmt.Fprintf(&b, " [%s...]", f.Name)
		}
	}
	return b.String()
}

// typed is a tool with its types and its resolved schemas.
type typed[In, Out, Event any] struct {
	t    Tool[In, Out, Event]
	inR  *jsonschema.Resolved
	outR *jsonschema.Resolved
	inf  *Info
	// schema marks a SchemaTool: its In is Args, taken as given, with no
	// defaults filled.
	schema bool
}

func (e *typed[In, Out, Event]) info() *Info { return e.inf }

// run runs the tool on input prepare made.
func (e *typed[In, Out, Event]) run(ctx context.Context, c Call, in any, emit func(any)) (any, error) {
	return e.t.Run(ctx, c, asOut[In](in), func(ev Event) { emit(ev) })
}

func (e *typed[In, Out, Event]) renderEvent(w io.Writer, ev any, o Render) (err error) {
	if e.t.Text.Event == nil {
		return nil
	}
	defer recoverInto(&err)
	return e.t.Text.Event(w, asOut[Event](ev), o)
}

func (e *typed[In, Out, Event]) renderResult(w io.Writer, out any, o Render) (err error) {
	defer recoverInto(&err)
	if e.t.Text.Result == nil {
		b, err := json.MarshalIndent(out, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", b)
		return err
	}
	return e.t.Text.Result(w, asOut[Out](out), o)
}

// validateOut checks a result against the tool's own output schema.
func (e *typed[In, Out, Event]) validateOut(out any) error {
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	return e.outR.Validate(v)
}

// applyDefaults fills absent fields from the schema's defaults, keeping
// integers exact (the schema package's ApplyDefaults reads them as float64).
func applyDefaults(args map[string]any, inf *Info) error {
	for _, f := range inf.Flags {
		if _, ok := args[f.Name]; ok {
			continue
		}
		p := inf.Input.Properties[f.Name]
		if p == nil || p.Default == nil {
			continue
		}
		d := json.NewDecoder(bytes.NewReader(p.Default))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			return fmt.Errorf("default of %s: %w", f.Name, err)
		}
		args[f.Name] = exactNumbers(v, f)
	}
	return nil
}

// exactNumbers turns json.Number into int64, uint64, or float64 by the field.
func exactNumbers(v any, f Flag) any {
	switch x := v.(type) {
	case json.Number:
		if f.Type == "integer" {
			if f.Unsigned {
				if n, err := strconv.ParseUint(string(x), 10, 64); err == nil {
					return n
				}
			} else if n, err := x.Int64(); err == nil {
				return n
			}
		}
		n, _ := x.Float64()
		return n
	case []any:
		for i := range x {
			x[i] = exactNumbers(x[i], f)
		}
	}
	return v
}

// prepare validates the parsed values as they are: the validator compares
// int64 and uint64 exactly. Then it decodes them into In, which catches what
// the schema cannot (a float32 out of range).
func (e *typed[In, Out, Event]) prepare(args map[string]any) (any, error) {
	if e.schema {
		if err := e.inR.Validate(args); err != nil {
			return nil, err
		}
		return Args(args), nil
	}
	if err := applyDefaults(args, e.inf); err != nil {
		return nil, err
	}
	if err := e.inR.Validate(args); err != nil {
		return nil, err
	}
	b, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	var in In
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}
	return in, nil
}

// asOut is v as a T, and T's zero value for a nil v, which a type assertion
// to an interface type would refuse.
func asOut[T any](v any) T {
	if v == nil {
		var zero T
		return zero
	}
	return v.(T)
}
