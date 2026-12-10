package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/jarrodb/ritesh/server"
)

// RiteOptions configure the rite adapter.
type RiteOptions struct {
	// Log receives internal errors, whose details never reach the client.
	// Nil: slog.Default().
	Log *slog.Logger
	// Visible says whether a principal may see and run a tool. A hidden tool
	// is left out of rite.hello and completion and is not found when run.
	// Nil: every principal sees every tool.
	Visible func(p server.Principal, inf *Info) bool
}

// AddRite registers every tool of r as a command of s. A tool reads argv as
// in a shell and writes to the process's stdout and stderr, as the
// signed-in principal. Every client gets the usage and flags; the schemas go
// to clients that send the tool.schema capability.
func AddRite(s *server.Server, r *Registry, o RiteOptions) {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	for _, inf := range r.Tools() {
		s.Command(riteCommand(r, inf, o))
	}
}

func riteCommand(r *Registry, inf *Info, o RiteOptions) server.Command {
	name := inf.Name
	var visible func(server.Principal) bool
	if o.Visible != nil {
		visible = func(p server.Principal) bool { return o.Visible(p, inf) }
	}
	return server.Command{
		Visible: visible,
		Name:    name,
		Summary: inf.Summary,
		Usage:   inf.Usage,
		Flags:   riteFlags(inf.Flags),
		Schemas: riteSchemas(inf),
		Run: func(ctx context.Context, p *server.Proc) int {
			c := Call{Principal: p.Principal.ID, Caller: p.Principal, Adapter: "rite", Tool: name}
			io := IO{
				Stdout: p.Stdout,
				Stderr: p.Stderr,
				Color:  p.TTY.Stdout == server.StdioTTY,
				Log:    o.Log,
			}
			if p.TTY.Screen {
				io.Term = &Term{Out: p.Stdout, Size: p.Size}
				if p.TTY.Stdin == server.StdioTTY {
					io.Term.In = p.Stdin
				}
			}
			return r.Run(ctx, c, p.Args[1:], io)
		},
	}
}

// riteFlags are the descriptor's flags: the input's named fields, then the
// adapter's --json and --jsonl. Positionals are in the usage only. The client
// answers --help from the descriptor.
func riteFlags(flags []Flag) map[string]server.Flag {
	out := map[string]server.Flag{
		"json":  {Long: "json", Type: server.FlagBoolean, Description: "print the result as JSON"},
		"jsonl": {Long: "jsonl", Type: server.FlagBoolean, Description: "print events and the result as JSON lines"},
	}
	for _, f := range flags {
		if f.Arg != "" {
			continue
		}
		t := server.FlagString
		switch f.Type {
		case "boolean":
			t = server.FlagBoolean
		case "integer", "number":
			t = server.FlagNumber
		}
		out[f.Name] = server.Flag{Long: f.Name, Short: f.Short, Type: t, Repeat: f.Repeat, Description: f.Help}
	}
	return out
}

func riteSchemas(inf *Info) *server.Schemas {
	enc := func(v *Schema) json.RawMessage {
		if v == nil {
			return nil
		}
		b, err := json.Marshal(v)
		if err != nil {
			// The registry resolved these schemas, so they marshal.
			panic(fmt.Sprintf("tool: schema of %q: %v", inf.Name, err))
		}
		return b
	}
	return &server.Schemas{Input: enc(inf.Input), Output: enc(inf.Output), Event: enc(inf.Event)}
}
