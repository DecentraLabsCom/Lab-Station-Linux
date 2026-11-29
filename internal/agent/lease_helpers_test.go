package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLeaseResultBuildersKeepOperationIdentityAndMetadata(t *testing.T) {
	request := Request{
		ID:      "release-1",
		Command: "release-session",
		Args:    []string{"--protect-local-sessions", "--require-rdp-disconnected"},
		Context: &LeaseContext{LeaseID: "res-1", ExpiresAt: "2026-11-29T12:00:00Z"},
	}
	result := leaseSuccessResult(request, 8, "released")
	if !result.Success || result.ID != request.ID || result.Command != request.Command || result.Outcome != "success" {
		t.Fatalf("success result = %#v", result)
	}
	leaseMetadata := result.Metadata["lease"].(map[string]any)
	if leaseMetadata["leaseId"] != "res-1" || leaseMetadata["generation"] != uint64(8) || leaseMetadata["state"] != "released" {
		t.Fatalf("lease metadata = %#v", leaseMetadata)
	}
	if _, err := time.Parse(time.RFC3339Nano, result.CompletedAt); err != nil {
		t.Fatalf("success result has invalid completion time: %q", result.CompletedAt)
	}

	operation := newLeaseOperation(request, "hash", result, 8)
	if operation.State != "completed" || operation.PayloadHash != "hash" || operation.Command != request.Command || operation.LeaseID != "res-1" || operation.Generation != 8 || !operation.RequireRDPDisconnected || operation.Result == nil || operation.Result.ID != request.ID {
		t.Fatalf("completed lease operation = %#v", operation)
	}
	if _, err := time.Parse(time.RFC3339Nano, operation.UpdatedAt); err != nil {
		t.Fatalf("completed operation has invalid update time: %q", operation.UpdatedAt)
	}

	failure := leaseErrorResult(request, "STATION_LEASE_STALE", "lease generation changed")
	if failure.Success || failure.ExitCode != 2 || failure.Metadata["code"] != "STATION_LEASE_STALE" || failure.Stderr != "lease generation changed" {
		t.Fatalf("failure result = %#v", failure)
	}
	if got := (&leaseDeadlineError{message: "expired"}).Error(); got != "expired" {
		t.Fatalf("lease deadline error = %q", got)
	}
}

func TestLeaseRetryOperationIDsRequireSafeMatchingHistory(t *testing.T) {
	active := leaseRecord{LeaseID: "res-5", Generation: 5}
	state := leaseState{Operations: map[string]leaseOperation{}}
	if got, ok := nextLeaseReconciliationOperationID(state, active); !ok || got != "lease-reconcile-5-1" {
		t.Fatalf("first reconciliation operation = %q, %t", got, ok)
	}
	if got, ok := nextLeaseExpiryOperationID(state, active); !ok || got != "lease-expiry-5" {
		t.Fatalf("first expiry operation = %q, %t", got, ok)
	}

	state.Operations["lease-reconcile-5-1"] = leaseOperation{LeaseID: active.LeaseID, Generation: active.Generation, Command: "release-session", State: "completed"}
	if got, ok := nextLeaseReconciliationOperationID(state, active); !ok || got != "lease-reconcile-5-2" {
		t.Fatalf("reconciliation retry operation = %q, %t", got, ok)
	}
	state.Operations["lease-expiry-5"] = leaseOperation{
		LeaseID: active.LeaseID, Generation: active.Generation, Command: "release-session", State: "completed",
		Result: &Result{ExitCode: 2, Metadata: map[string]any{"retryable": true}},
	}
	if got, ok := nextLeaseExpiryOperationID(state, active); !ok || got != "lease-expiry-5-retry-2" {
		t.Fatalf("expiry retry operation = %q, %t", got, ok)
	}
	retryState := leaseState{Operations: map[string]leaseOperation{"failed-release": state.Operations["lease-expiry-5"]}}
	if !leaseHasOnlyRetryableReleaseFailures(retryState, active) {
		t.Fatal("matching completed retryable release history was rejected")
	}

	state.Operations["lease-reconcile-5-2"] = leaseOperation{LeaseID: "other", Generation: active.Generation, Command: "release-session", State: "completed"}
	if _, ok := nextLeaseReconciliationOperationID(state, active); ok {
		t.Fatal("reconciliation accepted an operation ID already owned by another lease")
	}
	state.Operations["lease-expiry-5-retry-2"] = leaseOperation{LeaseID: active.LeaseID, Generation: active.Generation, Command: "release-session", State: "processing"}
	if _, ok := nextLeaseExpiryOperationID(state, active); ok {
		t.Fatal("expiry retry reused an operation that is still processing")
	}
	retryState.Operations["processing"] = state.Operations["lease-expiry-5-retry-2"]
	if leaseHasOnlyRetryableReleaseFailures(retryState, active) {
		t.Fatal("processing reconciliation was classified as a completed retryable failure")
	}
}

func TestMarkLeaseExpiryRecoveryIsIdempotentAndKeepsFirstResult(t *testing.T) {
	state := leaseState{}
	active := leaseRecord{LeaseID: "demo:warehouse", Kind: "demo", Generation: 3, State: "active"}
	markLeaseExpiryReconciliationRequired(&state, active, "first cleanup failed")
	operationID := "lease-expiry-recovery-3"
	operation, ok := state.Operations[operationID]
	if !ok || state.Active == nil || state.Active.State != "recovery-required" || operation.Result == nil || operation.Result.Message != "first cleanup failed" {
		t.Fatalf("recovery state = %#v", state)
	}
	firstUpdatedAt := operation.UpdatedAt
	markLeaseExpiryReconciliationRequired(&state, active, "later attempt failed differently")
	if state.Operations[operationID].Result.Message != "first cleanup failed" || state.Operations[operationID].UpdatedAt != firstUpdatedAt {
		t.Fatalf("repeated recovery marking replaced the first durable result: %#v", state.Operations[operationID])
	}
}

func TestLeaseAdmissionWindowUsesHalfOpenReservationInterval(t *testing.T) {
	starts := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	expires := starts.Add(time.Hour)
	lease := leaseRecord{NotBefore: starts.Format(time.RFC3339Nano), ExpiresAt: expires.Format(time.RFC3339Nano)}
	for name, tc := range map[string]struct {
		now   time.Time
		valid bool
	}{
		"before start":   {starts.Add(-time.Nanosecond), false},
		"at start":       {starts, true},
		"before expiry":  {expires.Add(-time.Nanosecond), true},
		"at expiry":      {expires, false},
		"invalid start":  {starts, false},
		"invalid expiry": {starts, false},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := lease
			if name == "invalid start" {
				candidate.NotBefore = "yesterday"
			}
			if name == "invalid expiry" {
				candidate.ExpiresAt = "tomorrow"
			}
			err := checkLeaseWindow(candidate, tc.now)
			if (err == nil) != tc.valid {
				t.Fatalf("checkLeaseWindow() error = %v, valid=%t", err, tc.valid)
			}
			if name == "before start" && err != nil && !strings.Contains(err.Error(), "not started") {
				t.Fatalf("before-start error = %v", err)
			}
			if name == "at expiry" && err != nil && !strings.Contains(err.Error(), "expired") {
				t.Fatalf("expiry error = %v", err)
			}
		})
	}
}

func TestStoredLeaseValidationAndSessionSafetyAreFailClosed(t *testing.T) {
	notBefore := "2026-11-29T10:00:00Z"
	expiresAt := "2026-11-29T11:00:00Z"
	valid := leaseRecord{LeaseID: "res-1", Kind: "reservation", LabID: "lab-1", ReservationKey: "booking-1", Generation: 1, NotBefore: notBefore, ExpiresAt: expiresAt}
	if !validStoredLease(valid) {
		t.Fatal("complete reservation lease was rejected")
	}
	for name, candidate := range map[string]leaseRecord{
		"unknown kind":                 {LeaseID: "res-1", Kind: "unknown", Generation: 1, NotBefore: notBefore, ExpiresAt: expiresAt},
		"zero generation":              {LeaseID: "res-1", Kind: "reservation", LabID: "lab-1", ReservationKey: "booking-1", Generation: 0, NotBefore: notBefore, ExpiresAt: expiresAt},
		"demo missing prefix":          {LeaseID: "res-1", Kind: "demo", Generation: 1, NotBefore: notBefore, ExpiresAt: expiresAt},
		"reservation missing identity": {LeaseID: "res-1", Kind: "reservation", Generation: 1, NotBefore: notBefore, ExpiresAt: expiresAt},
		"bad dates":                    {LeaseID: "res-1", Kind: "reservation", LabID: "lab-1", ReservationKey: "booking-1", Generation: 1, NotBefore: "bad", ExpiresAt: expiresAt},
		"reversed dates":               {LeaseID: "res-1", Kind: "reservation", LabID: "lab-1", ReservationKey: "booking-1", Generation: 1, NotBefore: expiresAt, ExpiresAt: notBefore},
	} {
		t.Run(name, func(t *testing.T) {
			if validStoredLease(candidate) {
				t.Fatal("invalid stored lease was accepted")
			}
		})
	}
	if ok, reason := expiredLeaseSessionSafety("dedicated", nil, nil); !ok || reason != "" {
		t.Fatalf("empty session inventory safety = %t, %q", ok, reason)
	}
	for name, tc := range map[string]struct {
		profile string
		local   []map[string]any
		remote  []map[string]any
		want    string
	}{
		"hybrid local user":             {"hybrid", []map[string]any{{"user": "alice"}}, nil, "a protected local session is active"},
		"dedicated other profile local": {"fmu-only", []map[string]any{{"user": "alice"}}, nil, "a protected local session is active"},
		"remote LabUser without X11":    {"dedicated", nil, []map[string]any{{"user": "LABUSER", "type": "wayland"}}, "a remote LABUSER session outside Tiny Desk is active"},
		"remote other account":          {"dedicated", nil, []map[string]any{{"user": "alice", "type": "x11"}}, "a protected remote session is active"},
	} {
		t.Run(name, func(t *testing.T) {
			if ok, reason := expiredLeaseSessionSafety(tc.profile, tc.local, tc.remote); ok || reason != tc.want {
				t.Fatalf("expired lease session check = %t, %q; want blocked by %q", ok, reason, tc.want)
			}
		})
	}
}

func TestLeaseReconciliationHelpersRespectRetryableHistoryAndTime(t *testing.T) {
	active := leaseRecord{LeaseID: "res-2", Generation: 2, UpdatedAt: "2026-11-29T09:00:00Z"}
	state := leaseState{Operations: map[string]leaseOperation{
		"unrelated": {LeaseID: "other", Generation: 99, UpdatedAt: "2026-11-29T10:00:00Z"},
		"malformed": {LeaseID: active.LeaseID, Generation: active.Generation, UpdatedAt: "not-a-date"},
	}}
	if got, want := latestLeaseOperationTime(state, active), mustParseUTC(active.UpdatedAt); !got.Equal(want) {
		t.Fatalf("latest operation fallback = %s, want %s", got, want)
	}
	newer := "2026-11-29T10:30:00Z"
	state.Operations["latest"] = leaseOperation{LeaseID: active.LeaseID, Generation: active.Generation, UpdatedAt: newer}
	if got, want := latestLeaseOperationTime(state, active), mustParseUTC(newer); !got.Equal(want) {
		t.Fatalf("latest matching operation = %s, want %s", got, want)
	}

	retryable := leaseOperation{LeaseID: active.LeaseID, Generation: active.Generation, Command: "release-session", State: "completed", Result: &Result{ExitCode: 2, Metadata: map[string]any{"retryable": true}}, RequireRDPDisconnected: true}
	state.Operations["failed-release"] = retryable
	if args := leaseExpiryReleaseArgs(state, active, mustParseUTC("2026-11-29T10:00:00Z"), mustParseUTC("2026-11-29T11:00:00Z")); len(args) != 2 || args[1] != "--require-rdp-disconnected" {
		t.Fatalf("pre-expiry cleanup args = %#v", args)
	}
	if args := leaseExpiryReleaseArgs(state, active, mustParseUTC("2026-11-29T11:00:00Z"), mustParseUTC("2026-11-29T11:00:00Z")); len(args) != 1 || args[0] != "--protect-local-sessions" {
		t.Fatalf("post-expiry cleanup args = %#v", args)
	}
}

func TestLeaseStatePathRejectsSymlinksAndWritableParents(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "data")
	if err := os.Mkdir(stateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := validateLeaseStatePath(root, stateDir); err == nil || !strings.Contains(err.Error(), "state file permissions") {
		t.Fatalf("missing state file error = %v", err)
	}
	statePath := filepath.Join(stateDir, "lease-state.json")
	if err := os.WriteFile(statePath, []byte(`{"active":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(statePath, 0o622); err != nil {
		t.Fatal(err)
	}
	if err := validateLeaseStatePath(root, stateDir); err == nil || !strings.Contains(err.Error(), "state file permissions") {
		t.Fatalf("group/world writable state file error = %v", err)
	}
	if err := os.Chmod(statePath, 0o600); err != nil {
		t.Fatal(err)
	}
	linkedRoot := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, linkedRoot); err != nil {
		t.Fatal(err)
	}
	if err := validateLeaseStatePath(linkedRoot, filepath.Join(linkedRoot, "data")); err == nil {
		t.Fatal("symlinked managed root was accepted")
	}
	if err := os.Chmod(root, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := validateLeaseStatePath(root, stateDir); err == nil {
		t.Fatal("world-writable state directory ancestor was accepted")
	}
}
