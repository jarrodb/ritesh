package link

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
)

func TestSession(t *testing.T) {
	_, hub, _ := ed25519.GenerateKey(rand.Reader)
	_, sensor, _ := ed25519.GenerateKey(rand.Reader)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	pub := func(k ed25519.PrivateKey) []ed25519.PublicKey {
		return []ed25519.PublicKey{k.Public().(ed25519.PublicKey)}
	}

	h := NewSession("c1", hub, pub(sensor), 0)
	s := NewSession("c1", sensor, pub(hub), 0)
	one, _ := h.Seal(TypeRun, Run{ID: 1})
	two, _ := h.Seal(TypeRun, Run{ID: 2})
	if f, err := s.Open(one); err != nil || f.Seq != 1 || f.Type != TypeRun {
		t.Fatalf("first: %+v %v", f, err)
	}
	if _, err := s.Open(one); !errors.Is(err, ErrSeq) {
		t.Fatalf("replayed: %v", err)
	}
	if f, err := s.Open(two); err != nil || f.Seq != 2 {
		t.Fatalf("second: %+v %v", f, err)
	}
	if r, err := Decode[Run](Frame{Body: []byte(`{"id":7}`)}); err != nil || r.ID != 7 {
		t.Fatalf("decode: %+v %v", r, err)
	}

	forged := NewSession("c1", other, nil, 0)
	f3, _ := forged.Seal(TypeRun, Run{})
	if _, err := s.Open(f3); !errors.Is(err, ErrSignature) {
		t.Fatalf("forged: %v", err)
	}
	elsewhere := NewSession("c2", hub, nil, 2)
	elsewhere.out = 2
	f4, _ := elsewhere.Seal(TypeRun, Run{})
	if _, err := s.Open(f4); !errors.Is(err, ErrConn) {
		t.Fatalf("another connection: %v", err)
	}
	if _, err := s.Open([]byte("not a jws")); !errors.Is(err, ErrSignature) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestKeys(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	k, err := DecodeKey(EncodeKey(pub))
	if err != nil || !k.Equal(pub) {
		t.Fatalf("%v", err)
	}
	if _, err := DecodeKey("c2hvcnQ"); err == nil {
		t.Fatal("a short key decoded")
	}
	if fp := Fingerprint(pub); len(fp) != len("SHA256:")+43 {
		t.Fatalf("fingerprint %q", fp)
	}
}
