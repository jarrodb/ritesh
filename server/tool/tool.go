// Package tool defines a tool once and serves it to people and agents: as a
// command in a shell (CLI), as a rite command over rite.1, and as an MCP
// tool. A tool declares its input, its result, its progress events, and how
// they read as text; the host picks the format from the protocol it speaks.
//
// Design: docs/specs/2026-11-28-ritesh-tools-design.md.
package tool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jarrodb/ritesh/server"
)

// None is the Event type of a tool that reports no progress.
type None struct{}

// Annotations are hints for agents, sent as MCP tool annotations.
type Annotations struct {
	ReadOnly    bool
	Destructive bool
	Idempotent  bool
	OpenWorld   bool
}

// Render says how text output may look: Color is set for a terminal only.
type Render struct{ Color bool }

// Text renders a tool's events and result for a person.
type Text[Out, Event any] struct {
	// Event writes one event as one line. Nil: events are not shown as text.
	Event func(w io.Writer, ev Event, o Render) error
	// Result writes the result. Nil: the result is shown as indented JSON.
	Result func(w io.Writer, out Out, o Render) error
}

// Tool is one tool. In, Out, and Event are flat structs: see Register for the
// fields an In may have.
type Tool[In, Out, Event any] struct {
	Name string
	// Summary is one line: rite's help, MCP's title.
	Summary string
	// Description is for agents and `man`: what the tool does, what it
	// contacts, and its limits.
	Description string
	Annotations Annotations
	// Timeout ends a run (exit 124). Zero: no limit of the tool's own.
	Timeout time.Duration
	// Schema adjusts the generated input schema: defaults, enums, ranges.
	// A jsonschema tag carries a description only.
	Schema func(in *Schema)
	// SingleDash takes flags as long names after one dash or two
	// (-connect host:443, --connect host:443), as openssl, find, and Go's
	// flag package do. A short flag is taken alone (-4), never in a cluster.
	SingleDash bool

	// Run does the work. emit reports progress; the returned Out is the
	// whole answer, and nothing exists only in events.
	Run  func(ctx context.Context, c Call, in In, emit func(Event)) (Out, error)
	Text Text[Out, Event]
}

// Call describes one run to the tool and to the host's hooks.
type Call struct {
	// Principal is who asked: rite.1's Authenticate result, or "local" for
	// the CLI and stdio MCP.
	Principal string
	// Caller is the whole principal when the adapter has one: rite.1's, or
	// MCP's from MCPOptions.Caller. Hooks read a tenant or role from Attrs.
	Caller server.Principal
	// Adapter is "cli", "rite", or "mcp".
	Adapter string
	Tool    string
}

// Status is how a run ended.
type Status string

// The ways a run ends.
const (
	StatusOK          Status = "ok"
	StatusRefused     Status = "refused"     // Admit refused it
	StatusFailed      Status = "failed"      // the tool returned Fail
	StatusTimeout     Status = "timeout"     // Tool.Timeout passed
	StatusInterrupted Status = "interrupted" // the caller stopped it
	StatusInternal    Status = "internal"    // an unexpected error or panic
)

// Outcome is what Record is told after a run.
type Outcome struct {
	Status   Status
	Duration time.Duration
	Err      error
}

// Hooks are the host's, both optional. Admit runs before a tool and may
// refuse the run (quotas, payment checks). Record runs after every run Admit
// saw. Input that fails parsing or the schema reaches neither.
type Hooks struct {
	Admit  func(ctx context.Context, c Call) error
	Record func(ctx context.Context, c Call, o Outcome)
}

// failure is an error the tool means: the caller can act on its message.
type failure struct{ msg string }

func (f *failure) Error() string { return f.msg }

// Fail returns an error a person or an agent can act on. Any other error a
// tool returns is unexpected and reported as an internal failure.
func Fail(format string, args ...any) error {
	return &failure{msg: fmt.Sprintf(format, args...)}
}

// IsFail reports whether err is (or wraps) an error made by Fail.
func IsFail(err error) bool {
	var f *failure
	return errors.As(err, &f)
}

// unsuccessful is a run with a result that still did not succeed.
type unsuccessful struct{ msg string }

func (u *unsuccessful) Error() string { return u.msg }

// Unsuccessful is an error Run returns together with a result: the result
// is reported as usual and the run as failed, as ping does at 100% loss:
// exit 1 after the result in a shell and rite, isError over MCP with the
// result still in structuredContent. The message, when not empty, follows the result (on
// stderr in a shell and rite). The run is recorded as StatusFailed.
func Unsuccessful(format string, args ...any) error {
	return &unsuccessful{msg: fmt.Sprintf(format, args...)}
}

func asUnsuccessful(err error) (*unsuccessful, bool) {
	var u *unsuccessful
	ok := errors.As(err, &u)
	return u, ok
}
