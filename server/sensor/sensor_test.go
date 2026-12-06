package sensor

import (
	"os"
	"testing"
	"time"
)

func TestNextProof(t *testing.T) {
	hour := time.Hour
	tests := []struct {
		name      string
		retry     time.Duration
		proved    bool
		wait, nxt time.Duration
	}{
		{"proved", 2 * time.Minute, true, hour, proveRetry},
		{"nothing yet", proveRetry, false, proveRetry, 2 * proveRetry},
		{"doubles", 4 * time.Minute, false, 4 * time.Minute, 8 * time.Minute},
		{"capped", 40 * time.Minute, false, 40 * time.Minute, hour},
		{"at the cap", hour, false, hour, hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wait, nxt := nextProof(hour, tt.retry, tt.proved)
			if wait != tt.wait || nxt != tt.nxt {
				t.Fatalf("nextProof(%v, %v, %t) = %v, %v; want %v, %v", hour, tt.retry, tt.proved, wait, nxt, tt.wait, tt.nxt)
			}
		})
	}
}

// The join token from the environment is never printed, as usage prints
// flags' defaults.

func TestLoadKey(t *testing.T) {
	path := t.TempDir() + "/keys/sensor.key"
	k, err := LoadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	again, err := LoadKey(path)
	if err != nil || !k.Equal(again) {
		t.Fatalf("a second load made another key: %v", err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi.Mode(), err)
	}
	if _, err := ParseKey([]byte("not a key")); err == nil {
		t.Fatal("parsed garbage")
	}
}

func TestSensorURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://hub.example":   "wss://hub.example/sensor",
		"https://hub.example/":  "wss://hub.example/sensor",
		"http://127.0.0.1:8080": "ws://127.0.0.1:8080/sensor",
	} {
		if got, err := sensorURL(in); err != nil || got != want {
			t.Errorf("%s: %s %v", in, got, err)
		}
	}
	if _, err := sensorURL("ftp://x"); err == nil {
		t.Error("ftp accepted")
	}
}
