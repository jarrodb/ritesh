package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// FileStore is a Store in one JSON file, for a hub without a database:
// every change rewrites the file atomically (a temporary file, then a
// rename), and one process uses it at a time.
type FileStore struct {
	path string
	mu   sync.Mutex
	now  func() time.Time
}

type fileData struct {
	Sensors []fileSensor `json:"sensors"`
	Tokens  []fileToken  `json:"tokens"`
}

type fileSensor struct {
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	Tenant      string `json:"tenant"`
	Location    string `json:"location,omitempty"`
	Network     string `json:"network,omitempty"`
	By          string `json:"by,omitempty"`
}

type fileToken struct {
	ID         string    `json:"id"`
	SecretHash []byte    `json:"secretHash"`
	Tenant     string    `json:"tenant"`
	UsesLeft   *int      `json:"usesLeft,omitempty"` // nil: any number
	Used       int       `json:"used"`
	Expires    time.Time `json:"expires"`
	By         string    `json:"by"`
	Created    time.Time `json:"created"`
}

// NewFileStore keeps sensors and join tokens at path, made (0600) at the
// first change.
func NewFileStore(path string) *FileStore { return &FileStore{path: path, now: time.Now} }

func (f *FileStore) load() (fileData, error) {
	var d fileData
	b, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return d, fmt.Errorf("hub: %s: %w", f.path, err)
	}
	return d, nil
}

func (f *FileStore) save(d fileData) error {
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".hub-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f.path)
}

// change loads the file, applies fn, and saves it when fn succeeds.
func (f *FileStore) change(fn func(d *fileData) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, err := f.load()
	if err != nil {
		return err
	}
	if err := fn(&d); err != nil {
		return err
	}
	return f.save(d)
}

func (f *FileStore) read() (fileData, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.load()
}

func (s fileSensor) record() Record {
	return Record(s)
}

// Sensors lists every enrolled sensor by name.
func (f *FileStore) Sensors(context.Context) ([]Record, error) {
	d, err := f.read()
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(d.Sensors))
	for _, s := range d.Sensors {
		out = append(out, s.record())
	}
	slices.SortFunc(out, func(a, b Record) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func validRecord(x Record) bool {
	return validName.MatchString(x.Name) && x.Fingerprint != "" && x.Tenant != ""
}

func putSensor(d *fileData, x Record) error {
	for _, s := range d.Sensors {
		if s.Name == x.Name || s.Fingerprint == x.Fingerprint {
			return ErrTaken
		}
	}
	d.Sensors = append(d.Sensors, fileSensor(x))
	return nil
}

// PutSensor enrolls x; a name or key enrolled already is ErrTaken.
func (f *FileStore) PutSensor(_ context.Context, x Record) error {
	if !validRecord(x) {
		return ErrInvalid
	}
	return f.change(func(d *fileData) error { return putSensor(d, x) })
}

// DeleteSensor unenrolls tenant's sensor name; another tenant's is
// ErrNotFound.
func (f *FileStore) DeleteSensor(_ context.Context, tenant, name string) error {
	return f.change(func(d *fileData) error {
		i := slices.IndexFunc(d.Sensors, func(s fileSensor) bool { return s.Name == name && s.Tenant == tenant })
		if i < 0 {
			return ErrNotFound
		}
		d.Sensors = slices.Delete(d.Sensors, i, i+1)
		return nil
	})
}

// SensorByKey is the sensor enrolled with fingerprint, or ErrNotFound.
func (f *FileStore) SensorByKey(_ context.Context, fingerprint string) (Record, error) {
	d, err := f.read()
	if err != nil {
		return Record{}, err
	}
	for _, s := range d.Sensors {
		if s.Fingerprint == fingerprint {
			return s.record(), nil
		}
	}
	return Record{}, ErrNotFound
}

// PutJoinToken keeps a new token and drops tenant's expired ones.
func (f *FileStore) PutJoinToken(_ context.Context, x JoinToken) error {
	if x.ID == "" || len(x.SecretHash) == 0 || x.Uses < 0 || x.Tenant == "" {
		return ErrInvalid
	}
	now := f.now()
	return f.change(func(d *fileData) error {
		d.Tokens = slices.DeleteFunc(d.Tokens, func(t fileToken) bool { return t.Tenant == x.Tenant && !now.Before(t.Expires) })
		if slices.ContainsFunc(d.Tokens, func(t fileToken) bool { return t.ID == x.ID }) {
			return ErrTaken
		}
		var uses *int
		if x.Uses > 0 {
			uses = &x.Uses
		}
		d.Tokens = append(d.Tokens, fileToken{ID: x.ID, SecretHash: x.SecretHash, Tenant: x.Tenant, UsesLeft: uses,
			Expires: x.Expires, By: x.By, Created: now})
		return nil
	})
}

func inForce(t fileToken, now time.Time) bool {
	return now.Before(t.Expires) && (t.UsesLeft == nil || *t.UsesLeft > 0)
}

// JoinTokens lists tenant's tokens in force, newest first.
func (f *FileStore) JoinTokens(_ context.Context, tenant string) ([]JoinToken, error) {
	d, err := f.read()
	if err != nil {
		return nil, err
	}
	now := f.now()
	out := []JoinToken{}
	for _, t := range d.Tokens {
		if t.Tenant != tenant || !inForce(t, now) {
			continue
		}
		uses := 0
		if t.UsesLeft != nil {
			uses = *t.UsesLeft
		}
		out = append(out, JoinToken{ID: t.ID, Tenant: t.Tenant, Uses: uses, Used: t.Used, Expires: t.Expires, By: t.By, Created: t.Created})
	}
	slices.SortStableFunc(out, func(a, b JoinToken) int {
		if c := b.Created.Compare(a.Created); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// DeleteJoinToken revokes tenant's token id; another tenant's is
// ErrNotFound. Sensors that joined with it stay.
func (f *FileStore) DeleteJoinToken(_ context.Context, tenant, id string) error {
	return f.change(func(d *fileData) error {
		i := slices.IndexFunc(d.Tokens, func(t fileToken) bool { return t.ID == id && t.Tenant == tenant })
		if i < 0 {
			return ErrNotFound
		}
		d.Tokens = slices.Delete(d.Tokens, i, i+1)
		return nil
	})
}

// Join enrolls x in the tenant of token id and spends one of its uses,
// together. A key enrolled already is that sensor, whatever the token; a
// name enrolled already is ErrTaken; every token refusal is ErrJoinRefused.
func (f *FileStore) Join(_ context.Context, id string, secretHash []byte, x Record) (Record, error) {
	if x.Fingerprint == "" {
		return Record{}, ErrInvalid
	}
	var out Record
	now := f.now()
	err := f.change(func(d *fileData) error {
		for _, s := range d.Sensors {
			if s.Fingerprint == x.Fingerprint {
				out = s.record()
				return errKnown
			}
		}
		i := slices.IndexFunc(d.Tokens, func(t fileToken) bool { return t.ID == id })
		if i < 0 {
			return ErrJoinRefused
		}
		t := &d.Tokens[i]
		if subtle.ConstantTimeCompare(t.SecretHash, secretHash) != 1 || !inForce(*t, now) {
			return ErrJoinRefused
		}
		x.Tenant = t.Tenant
		x.By = fmt.Sprintf("%s (join %s)", t.By, id)
		if !validRecord(x) {
			return ErrInvalid
		}
		if err := putSensor(d, x); err != nil {
			return err
		}
		t.Used++
		if t.UsesLeft != nil {
			*t.UsesLeft--
		}
		out = x
		return nil
	})
	if errors.Is(err, errKnown) {
		return out, nil
	}
	if err != nil {
		return Record{}, err
	}
	return out, nil
}

// errKnown ends a Join that found the key enrolled, without writing.
var errKnown = errors.New("known")
