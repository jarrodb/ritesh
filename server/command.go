package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
)

// Command is something a client can run. Name, Summary, Usage, Flags, and
// Subcommands are sent to the client in rite.hello, which renders --help and
// man from them.
type Command struct {
	// Name is what the client types. It is matched against argv[0].
	Name    string
	Summary string
	Usage   string
	// Flags describes the command's flags, keyed by their canonical name.
	// The server does not parse them: Run receives argv as the client sent it.
	Flags       map[string]Flag
	Subcommands map[string]Subcommand

	// Run executes the command and returns its exit code, 0 to 255. It must
	// return soon after ctx ends: the context is cancelled when the client
	// interrupts or kills the process, when a limit is passed, and when the
	// connection ends. context.Cause tells which. After an interrupt the
	// command chooses its code, 130 by convention.
	Run func(ctx context.Context, p *Proc) int

	// Complete returns candidates for argv[index], the word the client is
	// completing. When it is nil the server completes the command's flags.
	Complete func(ctx context.Context, argv []string, index int) []Candidate

	// Schemas make the command a tool command: it takes --json and --jsonl,
	// and its schemas go to clients that send the tool.schema capability.
	// The tool package fills them.
	Schemas *Schemas

	// Visible says whether a principal may see and run the command. A hidden
	// command is left out of rite.hello and completion and is not found when
	// run. Nil: every principal.
	Visible func(Principal) bool

	// AllKeys says the command is a terminal itself, such as ssh: with
	// term.screen the client gives it every key, ^C included, from its start
	// (^C as a byte, not an interrupt) and draws its output on its own
	// buffers, passing its switches to and from the alternate screen through.
	AllKeys bool
}

func (c *Command) visibleTo(p Principal) bool {
	return c.Visible == nil || c.Visible(p)
}

// The capabilities of rite.hello that concern tool commands.
const (
	// CapToolSchema from a client asks for the schemas of tool commands; from
	// the server it says the descriptors carry them.
	CapToolSchema = "tool.schema"
	// CapToolJSON and CapToolJSONL say tool commands take --json and --jsonl.
	CapToolJSON  = "tool.json"
	CapToolJSONL = "tool.jsonl"
	// CapTermScreen from a client says a process whose stdout is its
	// terminal may draw full screen: on the alternate screen it may move the
	// cursor and erase, and its stdin is the raw keys. From the server it
	// says processes are told (TTY.Screen).
	CapTermScreen = "term.screen"
	// CapAuth, from the server, says the client may replace its token with
	// rite.auth.
	CapAuth = "auth"
)

// Schemas are the JSON Schemas of a tool command, each a JSON object.
type Schemas struct {
	Input, Output json.RawMessage
	// Event is nil for a tool without events.
	Event json.RawMessage
}

// compact checks that each schema is a JSON object and compacts it.
func (s *Schemas) compact() (*Schemas, bool) {
	out := &Schemas{}
	for _, f := range []struct {
		in       json.RawMessage
		out      *json.RawMessage
		optional bool
	}{{s.Input, &out.Input, false}, {s.Output, &out.Output, false}, {s.Event, &out.Event, true}} {
		if f.in == nil && f.optional {
			continue
		}
		var b bytes.Buffer
		if err := json.Compact(&b, f.in); err != nil || b.Len() == 0 || b.Bytes()[0] != '{' {
			return nil, false
		}
		*f.out = b.Bytes()
	}
	return out, true
}

// FlagType is the kind of value a flag takes.
type FlagType string

// The flag types.
const (
	FlagBoolean FlagType = "boolean"
	FlagString  FlagType = "string"
	FlagNumber  FlagType = "number"
)

// Flag describes one flag of a command. Long and Short are spelled without
// their dashes.
type Flag struct {
	Long  string `json:"long,omitempty"`
	Short string `json:"short,omitempty"`
	// Type defaults to FlagBoolean.
	Type        FlagType `json:"type"`
	Repeat      bool     `json:"repeat,omitempty"`
	Description string   `json:"description,omitempty"`
}

// Subcommand describes one subcommand of a command.
type Subcommand struct {
	Summary string `json:"summary"`
	Usage   string `json:"usage"`
}

// Candidate is one completion.
type Candidate struct {
	// Value replaces the word being completed.
	Value string `json:"value"`
	// Display is shown in place of Value in the menu.
	Display     string `json:"display,omitempty"`
	Description string `json:"description,omitempty"`
	// Suffix is appended after Value: nil for the client's default, a space.
	Suffix *string `json:"suffix,omitempty"`
}

// The kinds of stdio in TTY.
const (
	StdioTTY  = "tty"
	StdioPipe = "pipe"
)

// TTY describes the client's terminal as a process sees it.
type TTY struct {
	// Cols and Rows are the terminal's size when the process started.
	Cols, Rows int
	// Stdin, Stdout, and Stderr are StdioTTY or StdioPipe.
	Stdin, Stdout, Stderr string
	// Screen says the process may draw full screen: the client offered
	// term.screen and stdout is its terminal. It switches to the alternate
	// screen (ESC [ ? 1049 h) to start, and back to end; there it may move
	// the cursor and erase, and, when Stdin is the terminal too, it reads the
	// keys from Stdin as the terminal encodes them. ^C is still a signal,
	// unless the command takes all keys (Command.AllKeys).
	Screen bool
}

// Proc is one run of a command.
type Proc struct {
	// Args is argv. Args[0] is the name the command was called by.
	Args []string
	// Env holds the variables the client's host allows it to send.
	Env map[string]string
	// Cwd is the client's working directory relative to the remote's root,
	// "" for the root or for a directory outside the remote.
	Cwd string
	// Stdin returns io.EOF when the client closes it and an error when the
	// process's context ends.
	Stdin io.Reader
	// Stdout and Stderr send each Write to the client as one notification, so
	// wrap them in a bufio.Writer for many small writes. Bytes that are not
	// UTF-8 are replaced with U+FFFD. Writes block while the client is slow
	// and fail once the process is killed.
	Stdout, Stderr io.Writer
	TTY            TTY
	Principal      Principal

	sess *session
}

// Size returns the terminal's size now. It follows the client's resizes.
func (p *Proc) Size() (cols, rows int) {
	if p.sess == nil {
		return p.TTY.Cols, p.TTY.Rows
	}
	return p.sess.size()
}

// Resized returns a channel closed at the client's next resize. Take it,
// then read Size, then wait on it, so no resize is missed:
//
//	for {
//		next := p.Resized()
//		cols, rows := p.Size()
//		// apply cols, rows
//		select {
//		case <-next:
//		case <-ctx.Done():
//			return
//		}
//	}
//
// Without a session it is never closed.
func (p *Proc) Resized() <-chan struct{} {
	if p.sess == nil {
		return make(chan struct{})
	}
	return p.sess.nextResize()
}

type principalKey struct{}

// PrincipalFromContext returns the principal a Run or Complete call is made
// for.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// commandInfo is a command as rite.hello reports it.
type commandInfo struct {
	Name        string                `json:"name"`
	Summary     string                `json:"summary"`
	Usage       string                `json:"usage"`
	Flags       map[string]Flag       `json:"flags,omitempty"`
	Subcommands map[string]Subcommand `json:"subcommands,omitempty"`
	Input       json.RawMessage       `json:"inputSchema,omitempty"`
	Output      json.RawMessage       `json:"outputSchema,omitempty"`
	Event       json.RawMessage       `json:"eventSchema,omitempty"`
	AllKeys     bool                  `json:"allKeys,omitempty"`
}

// info is c as rite.hello reports it, with its schemas when schemas is set.
func (c *Command) info(schemas bool) commandInfo {
	i := commandInfo{Name: c.Name, Summary: c.Summary, Usage: c.Usage, Flags: c.Flags, Subcommands: c.Subcommands, AllKeys: c.AllKeys}
	if schemas && c.Schemas != nil {
		i.Input, i.Output, i.Event = c.Schemas.Input, c.Schemas.Output, c.Schemas.Event
	}
	return i
}

// completeFlags offers the flags of c that word could become: each flag once,
// by its short spelling unless word starts with "--" or the flag has none.
// A short flag without a description is described by its long name.
func (c *Command) completeFlags(word string) []Candidate {
	out := []Candidate{}
	keys := make([]string, 0, len(c.Flags))
	for k := range c.Flags {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	wantLong := strings.HasPrefix(word, "--")
	for _, k := range keys {
		f := c.Flags[k]
		if f.Short != "" && !wantLong {
			if short := "-" + f.Short; strings.HasPrefix(short, word) {
				desc := f.Description
				if desc == "" {
					desc = f.Long
				}
				out = append(out, Candidate{Value: short, Description: desc})
			}
			continue
		}
		if f.Long == "" {
			continue
		}
		if long := "--" + f.Long; strings.HasPrefix(long, word) {
			out = append(out, Candidate{Value: long, Description: f.Description})
		}
	}
	return out
}
