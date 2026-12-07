package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"time"
)

// AdminRequest is one line on the admin socket.
type AdminRequest struct {
	Op string `json:"op"` // "approve", "remove", or "pending"
	// Tenant is whose sensor remove removes; empty is public.
	Tenant   string `json:"tenant,omitempty"`
	Code     string `json:"code,omitempty"`
	Name     string `json:"name,omitempty"`
	Location string `json:"location,omitempty"`
	Network  string `json:"network,omitempty"`
	// Key, when set, must be the waiting sensor's fingerprint.
	Key string `json:"key,omitempty"`
}

// AdminReply answers it.
type AdminReply struct {
	Entry   *Enrolled         `json:"entry,omitempty"`
	Pending map[string]string `json:"pending,omitempty"`
	// Kept says an approval is in the database, not only until a restart.
	Kept  bool   `json:"kept,omitempty"`
	Error string `json:"error,omitempty"`
}

// ServeAdmin answers on a unix socket at path, mode 0600, until ctx ends:
// approving needs a shell in the hub's container, and nothing on the network
// can approve.
func (h *Hub) ServeAdmin(ctx context.Context, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	_ = os.Remove(path)
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go h.admin(ctx, c)
	}
}

func (h *Hub) admin(ctx context.Context, c net.Conn) {
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	var req AdminRequest
	if err := json.NewDecoder(bufio.NewReader(c)).Decode(&req); err != nil {
		return
	}
	var rep AdminReply
	// Within the socket's deadline, so a reply that times out did nothing.
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	switch req.Op {
	case "approve":
		// The operator's approvals are public.
		e, err := h.ApproveKey(ctx, Public, req.Code, req.Key, req.Name, req.Location, req.Network, "operator")
		if err != nil {
			rep.Error = err.Error()
		} else {
			rep.Entry, rep.Kept = &e, h.o.Store != nil
		}
	case "remove":
		// The operator removes any tenant's, public's by default.
		if err := h.Remove(ctx, req.Tenant, req.Name); err != nil {
			rep.Error = err.Error()
		}
	case "pending":
		rep.Pending = h.Pending(ctx)
	default:
		rep.Error = "unknown op"
	}
	_ = json.NewEncoder(c).Encode(rep)
}

// Admin sends one request to the admin socket at path.
func Admin(ctx context.Context, path string, req AdminRequest) (AdminReply, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return AdminReply{}, err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if err := json.NewEncoder(c).Encode(req); err != nil {
		return AdminReply{}, err
	}
	var rep AdminReply
	if err := json.NewDecoder(c).Decode(&rep); err != nil {
		return AdminReply{}, err
	}
	if rep.Error != "" {
		return rep, errors.New(rep.Error)
	}
	return rep, nil
}
