package sensor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/jarrodb/ritesh/server/tool"
)

// Reply is how a command ended: its status, its result as JSON, and the
// message a failure has.
type Reply struct {
	Status  tool.Status     `json:"status"`
	Out     json.RawMessage `json:"out,omitempty"`
	Message string          `json:"message,omitempty"`
}

// Execute runs one command of r from its JSON input, its events to emit as
// JSON: what a sensor does with a run the hub sends, and what a hub does
// with a run on its own sensor.
func Execute(ctx context.Context, r *tool.Registry, c tool.Call, input json.RawMessage, emit func(json.RawMessage)) (Reply, error) {
	res, err := r.Invoke(ctx, c, input, func(ev any) {
		if b, err := json.Marshal(ev); err == nil {
			emit(b)
		}
	})
	if err != nil {
		var ie *tool.InputError
		if errors.As(err, &ie) || errors.Is(err, tool.ErrUnknownTool) {
			return Reply{}, tool.Fail("%v", err)
		}
		return Reply{}, err
	}
	reply := Reply{Status: res.Status, Message: res.Message}
	if res.Out != nil {
		if reply.Out, err = json.Marshal(res.Out); err != nil {
			return Reply{Status: tool.StatusInternal}, nil
		}
	}
	return reply, nil
}

// Hashes names each command's version by its schemas: a hub sends a sensor
// only the commands whose input and output match its own.
func Hashes(r *tool.Registry) map[string]string {
	out := map[string]string{}
	for _, inf := range r.Tools() {
		b, err := json.Marshal([]any{inf.Input, inf.Output, inf.Event})
		if err != nil {
			continue
		}
		sum := sha256.Sum256(b)
		out[inf.Name] = hex.EncodeToString(sum[:8])
	}
	return out
}
