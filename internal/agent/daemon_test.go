package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/decentralabs/lab-station-linux/internal/config"
)

func writeQueueRequest(t *testing.T, path string, request Request) {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestQueueProcessesOnlyMatchingAllowlistedStructuredRequests(t *testing.T) {
	cfg := config.Defaults()
	cfg.Name = "queue-test"
	cfg.StateDir = t.TempDir()
	cfg.LogDir = filepath.Join(cfg.StateDir, "logs")
	a := &Agent{Config: cfg, Runtime: &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}}
	for _, directory := range []string{"inbox", "processing", "processed", "results"} {
		if err := os.MkdirAll(filepath.Join(cfg.StateDir, "commands", directory), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	inbox := filepath.Join(cfg.StateDir, "commands", "inbox")
	writeQueueRequest(t, filepath.Join(inbox, "job-1.json"), Request{SchemaVersion: 1, ID: "job-1", Operation: "execute", Command: "local-mode", Args: []string{"status"}})
	writeQueueRequest(t, filepath.Join(inbox, "job-2.json"), Request{SchemaVersion: 1, ID: "different-id", Operation: "execute", Command: "identity"})
	writeQueueRequest(t, filepath.Join(inbox, "job-3.json"), Request{SchemaVersion: 1, ID: "job-3", Operation: "execute", Command: "identity", SecretID: "fmu-internal-token", SecretValue: "never-queue-secrets"})

	if err := a.processQueue(context.Background()); err != nil {
		t.Fatal(err)
	}
	for id, exitCode := range map[string]float64{"job-1": 0, "job-2": 2, "job-3": 2} {
		path := filepath.Join(cfg.StateDir, "commands", "results", id+".json")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		if result["exitCode"] != exitCode {
			t.Errorf("%s exitCode = %v, want %v", id, result["exitCode"], exitCode)
		}
		if id != "job-1" && result["metadata"].(map[string]any)["code"] != "STATION_COMMAND_REJECTED" {
			t.Errorf("%s should be rejected at the queue boundary: %#v", id, result)
		}
	}
	processed, err := os.ReadDir(filepath.Join(cfg.StateDir, "commands", "processed"))
	if err != nil {
		t.Fatal(err)
	}
	if len(processed) != 3 {
		t.Fatalf("processed queue entries = %d, want 3", len(processed))
	}
}

func TestQueueRejectsTruncatedJSONAndUnsafeIdsWithoutExecution(t *testing.T) {
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	for _, directory := range []string{"inbox", "processing", "processed", "results"} {
		if err := os.MkdirAll(filepath.Join(cfg.StateDir, "commands", directory), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	inbox := filepath.Join(cfg.StateDir, "commands", "inbox")
	if err := os.WriteFile(filepath.Join(inbox, "invalid.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := &Agent{Config: cfg}
	if err := a.processQueue(context.Background()); err != nil {
		t.Fatal(err)
	}
	result, err := os.ReadFile(filepath.Join(cfg.StateDir, "commands", "results", "invalid.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rejected Result
	if err := json.Unmarshal(result, &rejected); err != nil {
		t.Fatal(err)
	}
	if rejected.ExitCode != 2 || rejected.Metadata["code"] != "STATION_COMMAND_REJECTED" {
		t.Fatalf("truncated request was not rejected: %#v", rejected)
	}
}

func TestQueuedRequestProtocolRejectsInvalidEnvelopesAndAllowsReadOnlyV2(t *testing.T) {
	now := time.Now().UTC()
	validLease := &LeaseContext{
		Kind: "reservation", LabID: "lab-1", ReservationKey: "reservation-1", LeaseID: "lease-1",
		Generation: 1, NotBefore: now.Add(-time.Minute).Format(time.RFC3339Nano), ExpiresAt: now.Add(time.Minute).Format(time.RFC3339Nano),
	}
	cases := []struct {
		name         string
		request      Request
		raw          string
		wantExit     int
		wantCode     string
		wantContains string
	}{
		{name: "oversized envelope", raw: strings.Repeat(" ", maxDispatcherRequestBytes+1), wantExit: 2, wantCode: "STATION_COMMAND_REJECTED", wantContains: "exceeds dispatcher limit"},
		{name: "duplicate keys", raw: `{"schemaVersion":1,"schemaVersion":1,"id":"job","operation":"execute","command":"identity"}`, wantExit: 2, wantCode: "STATION_COMMAND_REJECTED", wantContains: "invalid"},
		{name: "unknown field", raw: `{"schemaVersion":1,"id":"job","operation":"execute","command":"identity","sudo":true}`, wantExit: 2, wantCode: "STATION_COMMAND_REJECTED", wantContains: "invalid"},
		{name: "unsupported schema", request: Request{SchemaVersion: 3, ID: "job", Operation: "execute", Command: "identity"}, wantExit: 2, wantCode: "STATION_COMMAND_REJECTED", wantContains: "identity"},
		{name: "operation mismatch", request: Request{SchemaVersion: 1, ID: "job", Operation: "status", Command: "identity"}, wantExit: 2, wantCode: "STATION_COMMAND_REJECTED", wantContains: "identity"},
		{name: "secret field", request: Request{SchemaVersion: 1, ID: "job", Operation: "execute", Command: "identity", SecretValue: "never-queue-secrets"}, wantExit: 2, wantCode: "STATION_COMMAND_REJECTED", wantContains: "secrets"},
		{name: "v1 session lifecycle is disallowed", request: Request{SchemaVersion: 1, ID: "job", Operation: "execute", Command: "prepare-session"}, wantExit: 2, wantCode: "STATION_LEASE_REQUIRED", wantContains: "protocol 2"},
		{name: "v2 mutation requires lease context", request: Request{SchemaVersion: 2, ID: "job", Operation: "execute", Command: "local-mode", Args: []string{"enable"}}, wantExit: 2, wantCode: "STATION_LEASE_CONTEXT_REQUIRED", wantContains: "authorized lease"},
		{name: "v2 expired lease is rejected", request: Request{
			SchemaVersion: 2, ID: "job", Operation: "execute", Command: "prepare-session",
			IssuedAt: now.Add(-2 * time.Minute).Format(time.RFC3339Nano), ExecuteBefore: now.Add(-time.Minute).Format(time.RFC3339Nano), Context: validLease,
		}, wantExit: 2, wantCode: "STATION_DISPATCHER_DEADLINE_EXPIRED", wantContains: "invalid or expired"},
		{name: "v2 read-only identity is allowed", request: Request{SchemaVersion: 2, ID: "job", Operation: "execute", Command: "identity"}, wantExit: 0},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			raw := []byte(testCase.raw)
			if testCase.raw == "" {
				var err error
				raw, err = json.Marshal(testCase.request)
				if err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "request.json")
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			a, _ := newTestAgent(t, "hybrid", &fakeRuntime{sessionsOK: true})
			result := a.processQueueRequest(context.Background(), path, "job")
			if result.ExitCode != testCase.wantExit || testCase.wantCode != "" && result.Metadata["code"] != testCase.wantCode || testCase.wantContains != "" && !strings.Contains(result.Message, testCase.wantContains) {
				t.Fatalf("queued request result = %#v, want exit=%d code=%q message containing %q", result, testCase.wantExit, testCase.wantCode, testCase.wantContains)
			}
		})
	}
}

func TestReconcileInterruptedWorkRequiresRecoveryAndNeverReplays(t *testing.T) {
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	cfg.LogDir = filepath.Join(cfg.StateDir, "logs")
	commands := filepath.Join(cfg.StateDir, "commands")
	for _, directory := range []string{"inbox", "processing", "processed", "results"} {
		if err := os.MkdirAll(filepath.Join(commands, directory), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	lease := &leaseRecord{LeaseID: "lease-after-crash", Kind: "reservation", Generation: 4, State: "preparing", NotBefore: time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano), ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)}
	state := leaseState{NextGeneration: 4, Active: lease, Operations: map[string]leaseOperation{
		"prepare-after-crash": {PayloadHash: "payload-hash", State: "processing", Command: "prepare-session", LeaseID: lease.LeaseID, Generation: lease.Generation},
	}}
	if err := saveLeaseState(cfg.StateDir, state); err != nil {
		t.Fatal(err)
	}
	writeQueueRequest(t, filepath.Join(commands, "processing", "prepare-after-crash.json"), Request{SchemaVersion: 2, ID: "prepare-after-crash", Operation: "execute", Command: "prepare-session"})
	writeQueueRequest(t, filepath.Join(commands, "processing", "plain-after-crash.json"), Request{SchemaVersion: 1, ID: "plain-after-crash", Operation: "execute", Command: "identity"})
	a, calls := newTestAgent(t, "dedicated", &fakeRuntime{sessionsOK: true})
	a.Config = cfg

	if err := a.reconcileInterruptedWork(); err != nil {
		t.Fatal(err)
	}
	recovered, err := loadLeaseState(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Active == nil || recovered.Active.State != "recovery-required" {
		t.Fatalf("crashed lease did not fail closed: %#v", recovered.Active)
	}
	operation := recovered.Operations["prepare-after-crash"]
	if operation.State != "recovery-required" || operation.Result == nil || operation.Result.Metadata["code"] != "STATION_OPERATION_RECOVERY_REQUIRED" {
		t.Fatalf("crashed operation was not durably classified: %#v", operation)
	}
	for _, id := range []string{"prepare-after-crash", "plain-after-crash"} {
		var result Result
		raw, err := os.ReadFile(filepath.Join(commands, "results", id+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		if result.ExitCode != 2 || result.Metadata["code"] != "STATION_OPERATION_RECOVERY_REQUIRED" {
			t.Fatalf("queue result %q did not fail closed: %#v", id, result)
		}
		if _, err := os.Stat(filepath.Join(commands, "processed", id+".json")); err != nil {
			t.Fatalf("queue record %q was not preserved: %v", id, err)
		}
	}
	if len(*calls) != 0 {
		t.Fatalf("recovery replayed potentially completed operations: %#v", *calls)
	}
	if err := a.reconcileInterruptedWork(); err != nil {
		t.Fatalf("reconciliation was not idempotent: %v", err)
	}
}

func TestReconcileLeavesLiveLeaseOperationAlone(t *testing.T) {
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	commands := filepath.Join(cfg.StateDir, "commands")
	for _, directory := range []string{"inbox", "processing", "processed", "results"} {
		if err := os.MkdirAll(filepath.Join(commands, directory), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	lease := &leaseRecord{LeaseID: "lease-live", Kind: "reservation", Generation: 2, State: "preparing", NotBefore: time.Now().UTC().Format(time.RFC3339Nano), ExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)}
	if err := saveLeaseState(cfg.StateDir, leaseState{NextGeneration: 2, Active: lease, Operations: map[string]leaseOperation{
		"prepare-live": {PayloadHash: "payload-hash", State: "processing", Command: "prepare-session", LeaseID: lease.LeaseID, Generation: lease.Generation},
	}}); err != nil {
		t.Fatal(err)
	}
	processingPath := filepath.Join(commands, "processing", "prepare-live.json")
	writeQueueRequest(t, processingPath, Request{SchemaVersion: 2, ID: "prepare-live", Operation: "execute", Command: "prepare-session"})
	active, err := lockLeaseOperation(cfg.StateDir, "prepare-live", false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlockState(active)
	a := &Agent{Config: cfg}
	if err := a.reconcileInterruptedWork(); err != nil {
		t.Fatal(err)
	}
	state, err := loadLeaseState(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	if state.Active == nil || state.Active.State != "preparing" || state.Operations["prepare-live"].State != "processing" {
		t.Fatalf("startup recovery modified a live operation: %#v", state)
	}
	if _, err := os.Stat(processingPath); err != nil {
		t.Fatalf("startup recovery moved a live queue request: %v", err)
	}
	if _, err := os.Stat(filepath.Join(commands, "results", "prepare-live.json")); !os.IsNotExist(err) {
		t.Fatalf("startup recovery created a result for a live operation: %v", err)
	}
}

func TestLeaseOperationLockRejectsConcurrentAndSymlinkedLocks(t *testing.T) {
	stateDir := t.TempDir()
	first, err := lockLeaseOperation(stateDir, "operation-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockLeaseOperation(stateDir, "operation-1", true); err != errLeaseOperationInProgress {
		t.Fatalf("concurrent lock error = %v, want in-progress sentinel", err)
	}
	unlockState(first)
	second, err := lockLeaseOperation(stateDir, "operation-1", true)
	if err != nil {
		t.Fatalf("released operation lock could not be reacquired: %v", err)
	}
	unlockState(second)
	if _, err := lockLeaseOperation(stateDir, "../outside", true); err == nil {
		t.Fatal("operation lock accepted a path-traversal identifier")
	}

	linkDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(linkDir, 0o750); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(linkDir, "operation-linked.lock")); err != nil {
		t.Fatal(err)
	}
	if _, err := lockLeaseOperation(linkDir, "linked", true); err == nil {
		t.Fatal("operation lock followed a symbolic link")
	}
}

func TestDaemonPublishesBothContractSnapshotsAndStopsOnContextCancellation(t *testing.T) {
	matrix := loadPortableParityMatrix(t)
	cfg := config.Defaults()
	cfg.Name = "daemon-test"
	cfg.StateDir = t.TempDir()
	cfg.LogDir = filepath.Join(cfg.StateDir, "logs")
	runtime := &fakeRuntime{
		supervisor: fakeSupervisor{name: "systemd"},
		local:      []map[string]any{{"id": "seat-1", "user": "teacher", "kind": "local", "active": true, "evictable": false}},
		sessionsOK: true,
	}
	a := &Agent{Config: cfg, Runtime: runtime}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := a.Run(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"status.json", "heartbeat.json"} {
		raw, err := os.ReadFile(filepath.Join(cfg.StateDir, name))
		if err != nil {
			t.Fatal(err)
		}
		var status map[string]any
		if err := json.Unmarshal(raw, &status); err != nil {
			t.Fatal(err)
		}
		assertPortableStatusContract(t, status, "linux", matrix)
	}
	if _, err := os.Stat(filepath.Join(cfg.LogDir, "labstation.log")); err != nil {
		t.Fatal("daemon did not produce its file-backed audit log")
	}
}

func TestDaemonPublishesHeartbeatWhileQueuedOperationIsBlocked(t *testing.T) {
	cfg := config.Defaults()
	cfg.Name = "daemon-long-operation-test"
	cfg.StateDir = t.TempDir()
	cfg.LogDir = filepath.Join(cfg.StateDir, "logs")
	for _, directory := range []string{"inbox", "processing", "processed", "results"} {
		if err := os.MkdirAll(filepath.Join(cfg.StateDir, "commands", directory), 0o750); err != nil {
			t.Fatal(err)
		}
	}

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	runtime := &fakeRuntime{
		supervisor:    fakeSupervisor{name: "systemd"},
		local:         []map[string]any{{"id": "seat-1", "user": "teacher", "kind": "local", "active": true, "evictable": false}},
		sessionsOK:    true,
		notifyStarted: started,
		notifyRelease: release,
	}
	a := &Agent{Config: cfg, Runtime: runtime}
	writeQueueRequest(t, filepath.Join(cfg.StateDir, "commands", "inbox", "long-operation.json"), Request{
		SchemaVersion: 1,
		ID:            "long-operation",
		Operation:     "execute",
		Command:       "session guard",
		Args:          []string{"--guard-grace=0"},
	})

	ctx, cancel := context.WithCancel(context.Background())
	queueDone := make(chan struct{})
	unblock := func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}
	go func() {
		defer close(queueDone)
		a.runQueue(ctx)
	}()
	defer func() {
		unblock()
		cancel()
		select {
		case <-queueDone:
		case <-time.After(2 * time.Second):
			t.Error("queue worker did not stop after cancellation")
		}
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("queued operation did not reach its blocking notification")
	}
	resultPath := filepath.Join(cfg.StateDir, "commands", "results", "long-operation.json")
	if _, err := os.Stat(resultPath); !os.IsNotExist(err) {
		t.Fatalf("blocked queued operation already has a result: %v", err)
	}

	published := make(chan error, 1)
	go func() { published <- a.publish() }()
	select {
	case err := <-published:
		if err != nil {
			t.Fatalf("publish heartbeat while operation is blocked: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat publication blocked behind a long queued operation")
	}
	for _, name := range []string{"status.json", "heartbeat.json"} {
		if _, err := os.Stat(filepath.Join(cfg.StateDir, name)); err != nil {
			t.Errorf("%s was not published while queue operation remained blocked: %v", name, err)
		}
	}
	if _, err := os.Stat(resultPath); !os.IsNotExist(err) {
		t.Fatalf("queued operation completed before its blocking notification was released: %v", err)
	}

	unblock()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(resultPath); err == nil {
			return
		} else if !os.IsNotExist(err) {
			t.Fatalf("read queued operation result: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("queued operation did not finish after notification was released")
}
