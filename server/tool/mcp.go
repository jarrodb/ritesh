package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jarrodb/ritesh/server"
)

// MCPOptions configure the MCP adapter.
type MCPOptions struct {
	// Principal names the caller of a request. Nil: "local", as for stdio.
	Principal func(req *mcp.CallToolRequest) string
	// Caller returns the whole principal of a request, read per request, as
	// signin.Caller does. It takes precedence over Principal.
	Caller func(req *mcp.CallToolRequest) server.Principal
	// Log receives internal errors, whose details never reach the client.
	// Nil: slog.Default().
	Log *slog.Logger
	// Server options for mcp.NewServer.
	Server *mcp.ServerOptions
	// Include picks the tools the server serves. Nil: every tool. To serve
	// each caller its own tools over streamable HTTP, build a server per kind
	// of caller and choose it in the handler's getServer, with
	// StreamableHTTPOptions.Stateless: a stateful handler calls getServer
	// once per session and keeps that server for the session's life.
	Include func(inf *Info) bool
}

// MCPServer returns an MCP server serving every registered tool, through the
// SDK's typed AddTool with the registry's schemas. The host picks the
// transport: server.Run(ctx, &mcp.StdioTransport{}), or streamable HTTP.
func MCPServer(r *Registry, impl *mcp.Implementation, o MCPOptions) *mcp.Server {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	s := mcp.NewServer(impl, o.Server)
	r.mu.RLock()
	entries := make([]entry, 0, len(r.order))
	for _, n := range r.order {
		entries = append(entries, r.tools[n])
	}
	r.mu.RUnlock()
	// Include runs outside the lock, so it may call back into the registry.
	for _, e := range entries {
		if o.Include != nil && !o.Include(e.info()) {
			continue
		}
		e.addMCP(s, r, o)
	}
	return s
}

func (e *typed[In, Out, Event]) addMCP(s *mcp.Server, r *Registry, o MCPOptions) {
	inf := e.inf
	open := inf.Annotations.OpenWorld
	destructive := inf.Annotations.Destructive
	t := &mcp.Tool{
		Name:         inf.Name,
		Title:        inf.Summary,
		Description:  inf.Description,
		InputSchema:  inf.Input,
		OutputSchema: inf.Output,
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    inf.Annotations.ReadOnly,
			IdempotentHint:  inf.Annotations.Idempotent,
			DestructiveHint: &destructive,
			OpenWorldHint:   &open,
		},
	}
	handle := func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		c := Call{Principal: "local", Adapter: "mcp", Tool: inf.Name}
		switch {
		case o.Caller != nil:
			c.Caller = o.Caller(req)
			c.Principal = c.Caller.ID
			// A stateful session's handlers do not run on the request's
			// context, so the token's expiry is applied here.
			if !c.Caller.Expires.IsZero() {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, c.Caller.Expires)
				defer cancel()
			}
		case o.Principal != nil:
			c.Principal = o.Principal(req)
		}
		start := time.Now()
		record := func(st Status, err error) {
			if r.Hooks.Record != nil {
				r.Hooks.Record(ctx, c, Outcome{Status: st, Duration: time.Since(start), Err: err})
			}
		}
		// The tool's own unexpected error: a tool error the agent can see,
		// without its details.
		internal := func(err error) (*mcp.CallToolResult, Out, error) {
			o.Log.Error("tool: internal error", "tool", inf.Name, "principal", c.Principal, "err", err)
			record(StatusInternal, err)
			return nil, zero, errors.New("internal error")
		}
		// The adapter's fault (rendering, a result failing its schema): a
		// protocol error.
		serverFault := func(what string, err error) (*mcp.CallToolResult, Out, error) {
			o.Log.Error("tool: "+what, "tool", inf.Name, "principal", c.Principal, "err", err)
			record(StatusInternal, err)
			return nil, zero, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "internal error"}
		}
		if r.Hooks.Admit != nil {
			if err := r.Hooks.Admit(ctx, c); err != nil {
				record(StatusRefused, err)
				return nil, zero, err
			}
		}

		// Events go as progress notifications when the client asked for them:
		// a counter for progress and the event's text as the message.
		// sendMu orders numbering and sending, so progress only rises; errMu
		// guards renderErr alone, so reading it never waits on a stuck send.
		token := req.Params.GetProgressToken()
		var sendMu, errMu sync.Mutex
		var n float64
		var done atomic.Bool
		var renderErr error
		failed := func() error {
			errMu.Lock()
			defer errMu.Unlock()
			return renderErr
		}
		emit := func(ev any) {
			if token == nil || req.Session == nil || done.Load() || failed() != nil {
				return
			}
			sendMu.Lock()
			defer sendMu.Unlock()
			if done.Load() {
				return // events after the run ended are dropped
			}
			var b bytes.Buffer
			if err := e.renderEvent(&b, ev, Render{}); err != nil {
				errMu.Lock()
				if renderErr == nil {
					renderErr = err
				}
				errMu.Unlock()
				return
			}
			if done.Load() {
				return // the run ended while this event rendered
			}
			n++
			_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
				ProgressToken: token, Progress: n, Message: strings.TrimRight(b.String(), "\n"),
			})
		}

		out, status, err := runGuarded(ctx, e, c, in, emit, e.t.Timeout)
		done.Store(true)
		failedRender := failed()
		if failedRender != nil {
			return serverFault("an event failed to render", failedRender)
		}
		switch status {
		case StatusOK:
		case StatusFailed:
			if _, ok := asUnsuccessful(err); ok {
				break // the result goes out with isError set
			}
			record(status, err)
			return nil, zero, err
		case StatusTimeout:
			record(status, err)
			return nil, zero, fmt.Errorf("stopped after %s", e.t.Timeout)
		case StatusInterrupted:
			record(status, err)
			return nil, zero, err
		default:
			return internal(err)
		}
		// A result that fails its own schema is the server's fault: a protocol
		// error, not a tool error.
		if verr := guard(func() error { return e.validateOut(out) }); verr != nil {
			return serverFault("the result does not match its schema", verr)
		}
		var text bytes.Buffer
		if rerr := guard(func() error { return e.renderResult(&text, out, Render{}) }); rerr != nil {
			return serverFault("the result failed to render", rerr)
		}
		if u, ok := asUnsuccessful(err); ok {
			if u.msg != "" {
				if text.Len() > 0 && !bytes.HasSuffix(text.Bytes(), []byte("\n")) {
					text.WriteByte('\n')
				}
				text.WriteString(u.msg + "\n")
			}
			record(StatusFailed, err)
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text.String()}}}, asOut[Out](out), nil
		}
		record(StatusOK, nil)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text.String()}}}, asOut[Out](out), nil
	}
	if e.schema {
		if inf.Output == nil || inf.Output.Type != "object" {
			t.OutputSchema = nil // MCP's structured content is an object
		}
		s.AddTool(t, e.rawMCP(handle))
		return
	}
	mcp.AddTool(s, t, handle)
}

// rawMCP serves a schema tool without the SDK's typed decoding, which would
// read every number as a float64 and fill defaults the caller left out: the
// arguments are decoded with exact numbers and validated as given.
func (e *typed[In, Out, Event]) rawMCP(handle func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, Out, error)) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args, err := decodeArgs(req.Params.Arguments, e.inf)
		if err == nil {
			err = e.inR.Validate(args)
		}
		if err != nil {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid arguments: " + err.Error()}
		}
		res, out, err := handle(ctx, req, any(Args(args)).(In))
		if err != nil {
			var je *jsonrpc.Error
			if errors.As(err, &je) {
				return nil, err
			}
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}, nil
		}
		if e.inf.Output != nil && e.inf.Output.Type == "object" {
			res.StructuredContent = out
		}
		return res, nil
	}
}
