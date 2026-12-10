package hub

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jarrodb/ritesh/server/tool"
)

// Public is the operator's tenant: its sensors are seen by every tenant.
// A sensor without a tenant is public's.
const Public = "public"

// Sensor is a sensor as the directory lists it.
type Sensor struct {
	Name     string `json:"name"`
	Tenant   string `json:"tenant"`
	Location string `json:"location,omitempty"`
	Network  string `json:"network,omitempty"`
	// Public says every tenant sees it (Tenant is Public).
	Public bool `json:"public"`
	// Capabilities are what it proved it can do, as its host names them;
	// Why says, for one its system refused, what to change.
	Capabilities []string          `json:"capabilities"`
	Why          map[string]string `json:"why,omitempty"`
	// Commands are the commands it runs and their schema hashes.
	Commands map[string]string `json:"commands,omitempty"`
	// Programs are the interactive programs it runs in sessions (Open).
	Programs []string `json:"programs,omitempty"`
	Version  string   `json:"version,omitempty"`
	// Online is false for a sensor enrolled but not connected; Proved is
	// false until it has reported its capabilities.
	Online bool `json:"online"`
	Proved bool `json:"proved"`
}

// Record is an enrolled sensor as a Store keeps it.
type Record struct {
	Name        string
	Fingerprint string // link.Fingerprint of its key
	Tenant      string
	Location    string
	Network     string
	// By is who enrolled it: the approver, or "<maker> (join <id>)".
	By string
}

func (x Record) enrolled() Enrolled {
	return Enrolled{Name: x.Name, Fingerprint: x.Fingerprint, Location: x.Location, Network: x.Network, Tenant: x.Tenant}
}

// JoinToken is a join token as a Store keeps it: only a hash of its secret.
type JoinToken struct {
	ID         string
	SecretHash []byte
	Tenant     string
	// Uses is how many more sensors may join with it; 0 is any number.
	Uses    int
	Used    int
	Expires time.Time
	By      string
	Created time.Time
}

// Token is a join token as callers see it.
type Token struct {
	ID string `json:"id"`
	// Token is the whole token, secret included: only when it is made.
	Token   string    `json:"token,omitempty"`
	Uses    int       `json:"uses"`
	Used    int       `json:"used"`
	Expires time.Time `json:"expires"`
	By      string    `json:"by"`
}

// Reply is how a command on a sensor ended, as the sensor reported it.
type Reply struct {
	Status  tool.Status     `json:"status"`
	Out     json.RawMessage `json:"out,omitempty"`
	Message string          `json:"message,omitempty"`
}

// Errors a Store returns.
var (
	ErrNotFound = errors.New("hub: not found")
	// ErrTaken is a name or key enrolled already.
	ErrTaken = errors.New("hub: that name or key is enrolled already")
	// ErrJoinRefused is a join token unknown, wrong, expired, or used up:
	// one error, so a sensor learns nothing about which.
	ErrJoinRefused = errors.New("hub: that join token is unknown, expired, or used up")
	// ErrInvalid is a record the store will not keep.
	ErrInvalid = errors.New("hub: invalid record")
)

// Store keeps tenants' sensors and join tokens. NewFileStore is one in a
// file; a host may keep them in its own database.
type Store interface {
	Sensors(ctx context.Context) ([]Record, error)
	// PutSensor is ErrTaken for a name or key another sensor holds.
	PutSensor(ctx context.Context, x Record) error
	DeleteSensor(ctx context.Context, tenant, name string) error
	SensorByKey(ctx context.Context, fingerprint string) (Record, error)
	// PutJoinToken drops tenant's expired tokens.
	PutJoinToken(ctx context.Context, x JoinToken) error
	// JoinTokens lists tenant's tokens in force, newest first.
	JoinTokens(ctx context.Context, tenant string) ([]JoinToken, error)
	DeleteJoinToken(ctx context.Context, tenant, id string) error
	// Join enrolls x in the tenant of token id, when secretHash is its hash
	// and it is in force, and spends one of its uses, together. A key
	// enrolled already is that sensor, as it is, whatever the token.
	Join(ctx context.Context, id string, secretHash []byte, x Record) (Record, error)
}
