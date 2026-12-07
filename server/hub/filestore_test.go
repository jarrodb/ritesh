package hub

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileStore(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state", "hub.json")
	f := NewFileStore(path)
	if l, err := f.Sensors(ctx); err != nil || len(l) != 0 {
		t.Fatalf("empty: %v %v", l, err)
	}
	a := Record{Name: "box-a", Fingerprint: "SHA256:a", Tenant: "tj", Location: "Austin", By: "tim"}
	if err := f.PutSensor(ctx, a); err != nil {
		t.Fatal(err)
	}
	for name, x := range map[string]Record{
		"a name taken":   {Name: "box-a", Fingerprint: "SHA256:b", Tenant: "q"},
		"a key taken":    {Name: "box-b", Fingerprint: "SHA256:a", Tenant: "q"},
		"a bad name":     {Name: "Box A", Fingerprint: "SHA256:c", Tenant: "q"},
		"no fingerprint": {Name: "box-c", Tenant: "q"},
	} {
		if err := f.PutSensor(ctx, x); err == nil {
			t.Errorf("%s: kept", name)
		}
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode: %v %v", fi, err)
	}

	// Another store on the same file sees the same state: it survives a restart.
	g := NewFileStore(path)
	if x, err := g.SensorByKey(ctx, "SHA256:a"); err != nil || x != a {
		t.Fatalf("after a restart: %+v %v", x, err)
	}
	if err := g.DeleteSensor(ctx, "q", "box-a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another tenant's removal: %v", err)
	}

	// Tokens: only a hash is kept; expired ones go at the next token made.
	now := time.Now()
	g.now = func() time.Time { return now }
	secret := []byte("0123456789abcdef0123456789abcdef")
	if err := g.PutJoinToken(ctx, JoinToken{ID: "old", SecretHash: []byte("h1"), Tenant: "tj", Uses: 1, Expires: now.Add(time.Minute), By: "tim"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if err := g.PutJoinToken(ctx, JoinToken{ID: "new", SecretHash: secret, Tenant: "tj", Expires: now.Add(time.Hour), By: "tim"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path) // #nosec G304 -- the test's own file
	if bytes.Contains(b, []byte(`"old"`)) {
		t.Fatal("an expired token was kept")
	}
	if x, err := g.Join(ctx, "new", secret, Record{Name: "box-b", Fingerprint: "SHA256:b"}); err != nil || x.Tenant != "tj" || x.By != "tim (join new)" {
		t.Fatalf("join: %+v %v", x, err)
	}
	if _, err := g.Join(ctx, "new", []byte("wrong"), Record{Name: "box-c", Fingerprint: "SHA256:c"}); !errors.Is(err, ErrJoinRefused) {
		t.Fatalf("a wrong secret: %v", err)
	}
	// A known key is that sensor, whatever the token.
	if x, err := g.Join(ctx, "nope", nil, Record{Name: "x", Fingerprint: "SHA256:a"}); err != nil || x.Name != "box-a" {
		t.Fatalf("a known key: %+v %v", x, err)
	}
	if l, _ := g.JoinTokens(ctx, "tj"); len(l) != 1 || l[0].Used != 1 || l[0].Uses != 0 {
		t.Fatalf("tokens: %+v", l)
	}
}
