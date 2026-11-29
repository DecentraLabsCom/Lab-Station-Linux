package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLocalModeRefusesUnsafeStateAndSessionConditions(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(*testing.T, *Agent, *fakeRuntime)
		want    string
	}{
		{
			name: "state directory is a regular file",
			prepare: func(t *testing.T, a *Agent, _ *fakeRuntime) {
				if err := os.RemoveAll(a.Config.StateDir); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(a.Config.StateDir, []byte("occupied"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "STATION_STATE_LOCK_FAILED",
		},
		{
			name: "journal lock is not a regular file",
			prepare: func(t *testing.T, a *Agent, _ *fakeRuntime) {
				if err := os.Mkdir(filepath.Join(a.Config.StateDir, "lease-journal.lock"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want: "STATION_JOURNAL_UNAVAILABLE",
		},
		{
			name: "journal is malformed",
			prepare: func(t *testing.T, a *Agent, _ *fakeRuntime) {
				if err := os.WriteFile(filepath.Join(a.Config.StateDir, "lease-state.json"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "STATION_JOURNAL_UNAVAILABLE",
		},
		{
			name: "active reservation exists",
			prepare: func(t *testing.T, a *Agent, _ *fakeRuntime) {
				if err := saveLeaseState(a.Config.StateDir, leaseState{Active: &leaseRecord{State: "active"}}); err != nil {
					t.Fatal(err)
				}
			},
			want: "STATION_LEASE_CONFLICT",
		},
		{
			name: "session inventory is unavailable",
			prepare: func(_ *testing.T, _ *Agent, runtime *fakeRuntime) {
				runtime.sessionsOK = false
			},
			want: "STATION_SESSION_QUERY_FAILED",
		},
		{
			name: "remote labuser session is active",
			prepare: func(_ *testing.T, _ *Agent, runtime *fakeRuntime) {
				runtime.sessionsOK = true
				runtime.remote = []map[string]any{{"user": "LABUSER"}}
			},
			want: "STATION_REMOTE_SESSION_ACTIVE",
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			runtime := &fakeRuntime{sessionsOK: true}
			a, _ := newTestAgent(t, "hybrid", runtime)
			test.prepare(t, a, runtime)
			code, _, message, metadata := a.localMode("set", nil)
			if code != 2 || metadata["code"] != test.want || message == "" {
				t.Fatalf("localMode set = (%d, %q, %#v), want refusal %s", code, message, metadata, test.want)
			}
			if _, err := os.Stat(filepath.Join(a.Config.StateDir, "local-mode.flag")); err == nil {
				t.Fatal("refused local-mode request wrote a marker")
			}
		})
	}
}

func TestLocalModeDefaultExpiryValidationAndIdempotentClear(t *testing.T) {
	t.Run("default expiry", func(t *testing.T) {
		a, _ := newTestAgent(t, "hybrid", &fakeRuntime{sessionsOK: true})
		code, _, _, metadata := a.localMode("set", nil)
		if code != 0 {
			t.Fatalf("localMode set without explicit TTL failed: %#v", metadata)
		}
		expires, ok := metadata["expiresAt"].(string)
		if !ok {
			t.Fatalf("default expiry metadata = %#v", metadata)
		}
		deadline, err := time.Parse(time.RFC3339Nano, expires)
		if err != nil || time.Until(deadline) < 7*time.Hour+59*time.Minute || time.Until(deadline) > 8*time.Hour+time.Minute {
			t.Fatalf("default local-mode expiry = %v (%v)", deadline, err)
		}
	})
	t.Run("invalid TTLs are rejected before journal access", func(t *testing.T) {
		a, _ := newTestAgent(t, "hybrid", &fakeRuntime{sessionsOK: true})
		for _, args := range [][]string{{"invalid"}, {"--ttl=not-a-number"}, {"--ttl=59"}, {"--ttl=86401"}} {
			code, _, message, metadata := a.localMode("set", args)
			if code != 2 || metadata["code"] != "STATION_COMMAND_REJECTED" || !strings.Contains(message, "TTL") && !strings.Contains(message, "only --ttl") {
				t.Errorf("localMode TTL %q = (%d, %q, %#v)", args, code, message, metadata)
			}
		}
	})
	t.Run("clearing an absent marker is safe to repeat", func(t *testing.T) {
		a, _ := newTestAgent(t, "hybrid", &fakeRuntime{sessionsOK: true})
		for i := 0; i < 2; i++ {
			code, message, _, _ := a.localMode("clear", nil)
			if code != 0 || message != "local mode cleared" {
				t.Fatalf("clear attempt %d = (%d, %q)", i, code, message)
			}
		}
	})
	t.Run("dedicated profile cannot enable local mode", func(t *testing.T) {
		a, _ := newTestAgent(t, "dedicated", &fakeRuntime{sessionsOK: true})
		code, _, message, metadata := a.localMode("set", nil)
		if code != 2 || metadata["code"] != "STATION_PROFILE_UNSUPPORTED" || !strings.Contains(message, "only supported by the hybrid profile") {
			t.Fatalf("dedicated local-mode request = (%d, %q, %#v)", code, message, metadata)
		}
	})
}
