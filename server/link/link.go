// Package link is the wire between a hub and its sensors: frames signed with
// Ed25519 (JWS, EdDSA), each bound to one connection and numbered in each
// direction, so the transport between them can drop or delay frames but
// cannot forge, replay, reorder, or add one.
package link

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/go-jose/go-jose/v4"
)

// Frame is one signed message.
type Frame struct {
	// Conn is the connection id the hub chose in its challenge.
	Conn string `json:"c"`
	// Seq numbers the frames one side sends on a connection, from 1.
	Seq uint64 `json:"s"`
	// Type says what Body is.
	Type string          `json:"t"`
	Body json.RawMessage `json:"b,omitempty"`
}

// Frame types.
const (
	TypeHello  = "hello"  // sensor: who it is and what it can do
	TypeReady  = "ready"  // hub: enrolled, under this name
	TypeEnroll = "enroll" // hub: unknown key, approve this code
	TypeRun    = "run"    // hub: run a command
	TypeEvent  = "event"  // sensor: one of a run's events
	TypeResult = "result" // sensor: how a run ended
	TypeCancel = "cancel" // hub: the caller went away
	TypeCaps   = "caps"   // sensor: its capabilities changed
)

// Challenge opens a connection: the hub's, unsigned. The sensor's hello
// signs the nonce, the connection id, and the hub's origin.
type Challenge struct {
	Type   string `json:"t"` // "challenge"
	Conn   string `json:"c"`
	Nonce  string `json:"nonce"`
	Origin string `json:"origin"`
}

// Hello is the sensor's first frame, signed by the key it names.
type Hello struct {
	Nonce   string            `json:"nonce"`
	Origin  string            `json:"origin"`
	Key     string            `json:"key"` // base64url raw Ed25519 public key
	Version string            `json:"version"`
	Tools   map[string]string `json:"tools"` // name: schema hash
	Caps    []string          `json:"caps"`
	Why     map[string]string `json:"why,omitempty"`
	// Join, from a sensor the hub does not know, is a join token: it joins
	// the token's tenant as Name, without an approval. Known sensors' are
	// ignored.
	Join     string `json:"join,omitempty"`
	Name     string `json:"name,omitempty"`
	Location string `json:"location,omitempty"`
	Network  string `json:"network,omitempty"`
	// Features lists the frame sets beyond runs the sensor speaks, such as
	// FeatureSession. Older sensors send none, and a hub sends a sensor no
	// frame of a set it did not list.
	Features []string `json:"features,omitempty"`
	// Programs names the interactive programs the sensor runs in sessions.
	Programs []string `json:"programs,omitempty"`
}

// Ready admits the sensor.
type Ready struct {
	Name string `json:"name"`
	// Features lists the frame sets the hub speaks, of those the sensor
	// listed. A sensor sends no frame of a set the hub did not list.
	Features []string `json:"features,omitempty"`
}

// Enroll answers an unknown key.
type Enroll struct {
	Code    string `json:"code"`
	Expires int64  `json:"expires"` // unix seconds
}

// Run asks the sensor to run a command (Tool names it, as the wire has it).
type Run struct {
	ID      uint64          `json:"id"`
	Tool    string          `json:"tool"`
	Input   json.RawMessage `json:"input"`
	Caller  string          `json:"caller"`
	Expires int64           `json:"exp"` // unix seconds: not started after this
}

// Event is one of a run's events.
type Event struct {
	ID    uint64          `json:"id"`
	Event json.RawMessage `json:"ev"`
}

// Result ends a run.
type Result struct {
	ID      uint64          `json:"id"`
	Status  string          `json:"status"`
	Out     json.RawMessage `json:"out,omitempty"`
	Message string          `json:"message,omitempty"`
}

// Cancel stops a run.
type Cancel struct {
	ID uint64 `json:"id"`
}

// Caps updates what the sensor can do.
type Caps struct {
	Caps []string          `json:"caps"`
	Why  map[string]string `json:"why,omitempty"`
}

// Errors from Open.
var (
	ErrSignature = errors.New("link: bad signature")
	ErrConn      = errors.New("link: frame for another connection")
	ErrSeq       = errors.New("link: frame out of order")
)

// Session is one side of one connection: it signs what it sends and checks
// what it receives. Seal and Open touch separate halves, so one goroutine may
// Seal while another Opens (a Sender seals; the connection's owner opens);
// two goroutines must not Seal, or Open, at once.
type Session struct {
	conn string
	key  ed25519.PrivateKey
	peer []ed25519.PublicKey
	out  uint64 // last sent
	in   uint64 // last received
}

// NewSession signs with key and accepts frames signed by any of peer.
// in is the number of frames from the peer already checked (the hello).
func NewSession(conn string, key ed25519.PrivateKey, peer []ed25519.PublicKey, in uint64) *Session {
	return &Session{conn: conn, key: key, peer: peer, in: in}
}

// Seal signs the next frame.
func (s *Session) Seal(typ string, body any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return s.sealRaw(typ, b)
}

// sealRaw signs the next frame around a body already encoded.
func (s *Session) sealRaw(typ string, body json.RawMessage) ([]byte, error) {
	s.out++
	return Sign(s.key, Frame{Conn: s.conn, Seq: s.out, Type: typ, Body: body})
}

// Open checks the next frame: a peer's signature, this connection, the next
// number.
func (s *Session) Open(data []byte) (Frame, error) {
	f, err := Verify(data, s.peer)
	if err != nil {
		return Frame{}, err
	}
	if f.Conn != s.conn {
		return Frame{}, ErrConn
	}
	if f.Seq != s.in+1 {
		return Frame{}, fmt.Errorf("%w: %d after %d", ErrSeq, f.Seq, s.in)
	}
	s.in = f.Seq
	return f, nil
}

// Sign returns f as a compact JWS.
func Sign(key ed25519.PrivateKey, f Frame) ([]byte, error) {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key}, nil)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		return nil, err
	}
	s, err := jws.CompactSerialize()
	return []byte(s), err
}

func parse(data []byte) (*jose.JSONWebSignature, error) {
	jws, err := jose.ParseSignedCompact(string(data), []jose.SignatureAlgorithm{jose.EdDSA})
	if err != nil {
		return nil, ErrSignature
	}
	return jws, nil
}

// Verify returns the frame data carries if any of keys signed it.
func Verify(data []byte, keys []ed25519.PublicKey) (Frame, error) {
	jws, err := parse(data)
	if err != nil {
		return Frame{}, err
	}
	for _, k := range keys {
		payload, err := jws.Verify(k)
		if err != nil {
			continue
		}
		var f Frame
		if err := json.Unmarshal(payload, &f); err != nil {
			return Frame{}, ErrSignature
		}
		return f, nil
	}
	return Frame{}, ErrSignature
}

// Unverified returns the frame data carries without checking any
// signature: only to learn which key a hello claims, before Verify.
func Unverified(data []byte) (Frame, error) {
	jws, err := parse(data)
	if err != nil {
		return Frame{}, err
	}
	var f Frame
	if err := json.Unmarshal(jws.UnsafePayloadWithoutVerification(), &f); err != nil {
		return Frame{}, ErrSignature
	}
	return f, nil
}

// Decode unmarshals a frame's body.
func Decode[T any](f Frame) (T, error) {
	var v T
	err := json.Unmarshal(f.Body, &v)
	return v, err
}

// Fingerprint names a key: SHA-256 of the raw public key, base64url, as
// "SHA256:...".
func Fingerprint(k ed25519.PublicKey) string {
	sum := sha256.Sum256(k)
	return "SHA256:" + base64.RawURLEncoding.EncodeToString(sum[:])
}

// EncodeKey returns a public key as base64url.
func EncodeKey(k ed25519.PublicKey) string { return base64.RawURLEncoding.EncodeToString(k) }

// DecodeKey parses a base64url raw Ed25519 public key.
func DecodeKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("link: not an Ed25519 public key")
	}
	return ed25519.PublicKey(b), nil
}

// Nonce returns n random bytes, base64url.
func Nonce(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
