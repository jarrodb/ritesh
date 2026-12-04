package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"time"
)

// Args is the input of a SchemaTool: the arguments as the caller gave them.
// An absent field stays absent, so a host can tell "not given" from a zero
// value: a boolean flag not given is absent, not false, and a property's
// default is never filled in. Integers are exact (int64 or uint64); numbers
// are float64.
type Args map[string]any

// UnmarshalJSON keeps numbers exact.
func (a *Args) UnmarshalJSON(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	m := map[string]any{}
	if err := d.Decode(&m); err != nil {
		return err
	}
	*a = m
	return nil
}

// SchemaTool is a tool whose input is a JSON Schema rather than a Go type,
// for a host that builds tools from another description, such as an API's
// operations. It has no progress events.
type SchemaTool struct {
	Name        string
	Summary     string
	Description string
	Annotations Annotations
	Timeout     time.Duration
	SingleDash  bool

	// Input is an object schema. Each property is a boolean, string,
	// integer, or number, or an array of one of those; its description is
	// the flag's help. Properties are flags in PropertyOrder, then by name.
	Input *Schema
	// Positional names the properties taken as positionals, in order. The
	// last may be an array, which takes the rest.
	Positional []string
	// Output is the result's schema. Nil: any JSON value.
	Output *Schema

	Run func(ctx context.Context, c Call, args Args) (any, error)
	// Text renders the result for a person. Nil: indented JSON.
	Text func(w io.Writer, out any, o Render) error
}

// RegisterSchema adds a SchemaTool. It fails as Register does, and when a
// property has no argv form or a positional names no property.
func RegisterSchema(r *Registry, s SchemaTool) error {
	if err := checkTool(s.Name, s.Run != nil); err != nil {
		return err
	}
	if s.Input == nil || s.Input.Type != "object" {
		return fmt.Errorf("tool %s: the input schema must be an object", s.Name)
	}
	in := s.Input.CloneSchemas()
	flags, err := flagsOfSchema(in, s.Positional)
	if err != nil {
		return fmt.Errorf("tool %s: %w", s.Name, err)
	}
	out := s.Output
	if out == nil {
		// An empty schema would encode as true, which rite.1 descriptors
		// refuse: a description keeps it an object that accepts anything.
		out = &Schema{Description: "Any JSON value."}
	}
	t := Tool[Args, any, None]{
		Name: s.Name, Summary: s.Summary, Description: s.Description,
		Annotations: s.Annotations, Timeout: s.Timeout, SingleDash: s.SingleDash,
		Run: func(ctx context.Context, c Call, a Args, _ func(None)) (any, error) {
			if a == nil {
				a = Args{}
			}
			return s.Run(ctx, c, a)
		},
		Text: Text[any, None]{Result: s.Text},
	}
	return register(r, t, in, flags, out, false)
}

// flagsOfSchema is flagsOf for a schema: the same rules, read from the
// properties.
func flagsOfSchema(in *Schema, positional []string) ([]Flag, error) {
	for i, name := range positional {
		if slices.Contains(positional[:i], name) {
			return nil, fmt.Errorf("positional %q is named twice", name)
		}
	}
	names := slices.Clone(in.PropertyOrder)
	var rest []string
	for n := range in.Properties {
		if !slices.Contains(names, n) {
			rest = append(rest, n)
		}
	}
	slices.Sort(rest)
	names = append(names, rest...)

	var flags []Flag
	for _, name := range names {
		p := in.Properties[name]
		if p == nil {
			return nil, fmt.Errorf("property %q is ordered but not defined", name)
		}
		if slices.Contains(reserved, name) {
			return nil, fmt.Errorf("property %q: the name belongs to the adapters", name)
		}
		f := Flag{Name: name}
		switch p.Type {
		case "boolean", "string", "integer", "number":
			f.Type = p.Type
		case "array":
			if p.Items == nil {
				return nil, fmt.Errorf("property %q: an array needs items", name)
			}
			switch p.Items.Type {
			case "boolean", "string", "integer", "number":
				f.Type, f.Repeat = p.Items.Type, true
			default:
				return nil, fmt.Errorf("property %q: argv takes arrays of booleans, strings, integers, and numbers", name)
			}
		default:
			return nil, fmt.Errorf("property %q: argv takes boolean, string, integer, and number properties and arrays of those, not %q", name, p.Type)
		}
		if f.Type == "integer" && p.Minimum != nil && *p.Minimum >= 0 {
			f.Unsigned = true
		}
		if i := slices.Index(positional, name); i >= 0 {
			f.Arg = fmt.Sprint(i + 1)
			if i == len(positional)-1 && f.Repeat {
				f.Arg = "rest"
			}
		}
		flags = append(flags, f)
	}
	for _, f := range flags {
		if f.Type == "boolean" && !f.Repeat && in.Properties["no-"+f.Name] != nil {
			return nil, fmt.Errorf("the property no-%s collides with the negation of %s", f.Name, f.Name)
		}
	}
	for _, name := range positional {
		if in.Properties[name] == nil {
			return nil, fmt.Errorf("positional %q is not a property", name)
		}
	}
	// argv orders flags by position: positionals first in their order.
	slices.SortStableFunc(flags, func(a, b Flag) int {
		return argRank(a, positional) - argRank(b, positional)
	})
	return flags, nil
}

func argRank(f Flag, positional []string) int {
	if f.Arg == "" {
		return len(positional)
	}
	return slices.Index(positional, f.Name)
}
