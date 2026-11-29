package agent

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func runLeaseAdmissionIntegrationCases(t *testing.T, managedStateRoot string) {
	t.Helper()
	now := time.Now().UTC()
	if err := CheckLeaseAdmission(t.TempDir(), now); err == nil || !strings.Contains(err.Error(), "outside the managed station directory") {
		t.Fatalf("lease admission accepted a state path outside the managed root: %v", err)
	}

	group, err := user.LookupGroup("labstation")
	if err != nil {
		t.Fatalf("lookup managed station group: %v", err)
	}
	groupID, err := strconv.ParseUint(group.Gid, 10, 32)
	if err != nil {
		t.Fatalf("parse managed station group id: %v", err)
	}
	stateDir := filepath.Join(managedStateRoot, "coverage-admission-"+newID())
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatalf("create isolated lease admission directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(stateDir) })
	writeState := func(t *testing.T, state leaseState) string {
		t.Helper()
		path := filepath.Join(stateDir, "lease-state.json")
		_ = os.Remove(path)
		if err := saveLeaseState(stateDir, state); err != nil {
			t.Fatalf("write lease state: %v", err)
		}
		if err := os.Chown(path, 0, int(groupID)); err != nil {
			t.Fatalf("set lease-state group ownership: %v", err)
		}
		if err := os.Chmod(path, 0o640); err != nil {
			t.Fatalf("set lease-state permissions: %v", err)
		}
		return path
	}
	active := func(notBefore, expires time.Time) leaseState {
		return leaseState{Active: &leaseRecord{
			LeaseID:   "coverage-lease",
			State:     "active",
			NotBefore: notBefore.Format(time.RFC3339Nano),
			ExpiresAt: expires.Format(time.RFC3339Nano),
		}}
	}
	if err := CheckLeaseAdmission(stateDir, now); err == nil || !strings.Contains(err.Error(), "lease state file permissions are unsafe") {
		t.Fatalf("lease admission accepted a missing state file: %v", err)
	}
	if err := CheckLeaseAdmission(filepath.Join(managedStateRoot, "..", "outside"), now); err == nil {
		t.Fatal("lease admission accepted a normalized path that escapes the managed root")
	}
	path := writeState(t, leaseState{})
	if err := CheckLeaseAdmission(stateDir, now); err == nil || !strings.Contains(err.Error(), "no active lease is available") {
		t.Fatalf("lease admission accepted an empty journal: %v", err)
	}
	path = writeState(t, active(now.Add(time.Minute), now.Add(2*time.Minute)))
	if err := CheckLeaseAdmission(stateDir, now); err == nil || !strings.Contains(err.Error(), "lease admission has not started") {
		t.Fatalf("lease admission accepted a future lease: %v", err)
	}
	path = writeState(t, active(now.Add(-2*time.Minute), now.Add(-time.Minute)))
	if err := CheckLeaseAdmission(stateDir, now); err == nil || !strings.Contains(err.Error(), "lease has expired") {
		t.Fatalf("lease admission accepted an expired lease: %v", err)
	}
	path = writeState(t, active(now.Add(-time.Minute), now.Add(time.Minute)))
	if err := CheckLeaseAdmission(stateDir, now); err != nil {
		t.Fatalf("lease admission rejected the current active window: %v", err)
	}
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	if err := CheckLeaseAdmission(stateDir, now); err == nil || !strings.Contains(err.Error(), "lease state file permissions are unsafe") {
		t.Fatalf("lease admission accepted a world-writable state file: %v", err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	linkedDir := filepath.Join(managedStateRoot, "coverage-admission-link-"+newID())
	if err := os.Symlink(stateDir, linkedDir); err != nil {
		t.Fatalf("create lease-directory symlink: %v", err)
	}
	t.Cleanup(func() { _ = os.Remove(linkedDir) })
	if err := CheckLeaseAdmission(linkedDir, now); err == nil || !strings.Contains(err.Error(), "permissions are unsafe") {
		t.Fatalf("lease admission followed a symlinked state directory: %v", err)
	}

	missingDir := filepath.Join(managedStateRoot, fmt.Sprintf("coverage-admission-missing-%s", newID()))
	if err := os.Mkdir(missingDir, 0o700); err != nil {
		t.Fatalf("create incomplete admission directory: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(missingDir) })
	if err := CheckLeaseAdmission(missingDir, now); err == nil || !strings.Contains(err.Error(), "lease state file permissions are unsafe") {
		t.Fatalf("lease admission accepted a missing journal: %v", err)
	}
}

func validV2LeaseRequest(now time.Time, command string) Request {
	return Request{
		SchemaVersion: 2,
		ID:            "operation-1",
		Operation:     "execute",
		Command:       command,
		IssuedAt:      now.Format(time.RFC3339Nano),
		ExecuteBefore: now.Add(time.Minute).Format(time.RFC3339Nano),
		Context: &LeaseContext{
			Kind:           "reservation",
			LabID:          "lab-1",
			ReservationKey: "reservation-1",
			LeaseID:        "lease-1",
			NotBefore:      now.Format(time.RFC3339Nano),
			ExpiresAt:      now.Add(time.Hour).Format(time.RFC3339Nano),
		},
	}
}

func TestValidateLeaseRequestAcceptsReservationAndDemoLifecycle(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	prepare := validV2LeaseRequest(now, "prepare-session")
	if err := ValidateLeaseRequest(prepare, now); err != nil {
		t.Fatalf("valid reservation prepare was rejected: %v", err)
	}

	release := validV2LeaseRequest(now, "release-session")
	release.Context.Generation = 1
	if err := ValidateLeaseRequest(release, now); err != nil {
		t.Fatalf("valid reservation release was rejected: %v", err)
	}

	demo := validV2LeaseRequest(now, "prepare-session")
	demo.Context.Kind = "demo"
	demo.Context.LabID = ""
	demo.Context.ReservationKey = ""
	demo.Context.LeaseID = "demo:lease-1"
	if err := ValidateLeaseRequest(demo, now); err != nil {
		t.Fatalf("valid demo prepare was rejected: %v", err)
	}
}

func TestValidateLeaseRequestRejectsInvalidLifecycleInputs(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		change func(*Request)
	}{
		{"missing context", func(r *Request) { r.Context = nil }},
		{"wrong operation", func(r *Request) { r.Operation = "status" }},
		{"wrong command", func(r *Request) { r.Command = "power shutdown" }},
		{"invalid issuedAt", func(r *Request) { r.IssuedAt = "yesterday" }},
		{"invalid execution deadline", func(r *Request) { r.ExecuteBefore = "yesterday" }},
		{"execution deadline before issue", func(r *Request) { r.ExecuteBefore = r.IssuedAt }},
		{"execution window too long", func(r *Request) { r.ExecuteBefore = now.Add(6 * time.Minute).Format(time.RFC3339Nano) }},
		{"future issue time", func(r *Request) { r.IssuedAt = now.Add(time.Second).Format(time.RFC3339Nano) }},
		{"expired execution window", func(r *Request) { r.ExecuteBefore = now.Add(-time.Second).Format(time.RFC3339Nano) }},
		{"non UTC issue time", func(r *Request) { r.IssuedAt = now.In(time.FixedZone("plus one", 3600)).Format(time.RFC3339Nano) }},
		{"invalid lease kind", func(r *Request) { r.Context.Kind = "other" }},
		{"invalid lease id", func(r *Request) { r.Context.LeaseID = "bad id" }},
		{"reservation missing lab id", func(r *Request) { r.Context.LabID = "" }},
		{"reservation missing key", func(r *Request) { r.Context.ReservationKey = "" }},
		{"demo without demo prefix", func(r *Request) { r.Context.Kind = "demo" }},
		{"invalid notBefore", func(r *Request) { r.Context.NotBefore = "later" }},
		{"invalid expiry", func(r *Request) { r.Context.ExpiresAt = "later" }},
		{"expiry before notBefore", func(r *Request) { r.Context.ExpiresAt = now.Format(time.RFC3339Nano) }},
		{"prepare generation set", func(r *Request) { r.Context.Generation = 1 }},
		{"prepare already expired", func(r *Request) { r.Context.ExpiresAt = now.Format(time.RFC3339Nano) }},
		{"release generation missing", func(r *Request) { r.Command = "release-session" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := validV2LeaseRequest(now, "prepare-session")
			test.change(&request)
			if err := ValidateLeaseRequest(request, now); err == nil {
				t.Fatal("invalid lease request was accepted")
			}
		})
	}
}

func TestIsReadOnlyV2CommandRequiresExactAllowlistedArguments(t *testing.T) {
	tests := []struct {
		command string
		args    []string
		want    bool
	}{
		{"identity", nil, true},
		{"status-json", nil, true},
		{"energy audit", nil, true},
		{"service", []string{"status"}, true},
		{"fmu-executor", []string{"status"}, true},
		{"local-mode", []string{"status"}, true},
		{"service", []string{"status", "--verbose"}, false},
		{"prepare-session", nil, false},
	}
	for _, test := range tests {
		if got := isReadOnlyV2Command(test.command, test.args); got != test.want {
			t.Errorf("isReadOnlyV2Command(%q, %v) = %v, want %v", test.command, test.args, got, test.want)
		}
	}
}

func TestCheckLeaseAdmissionRejectsPathsOutsideManagedRoot(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	for _, path := range []string{"relative/state", "/tmp/station", "/var/lib/decentralabs/lab-station/../other"} {
		if err := CheckLeaseAdmission(path, now); err == nil {
			t.Errorf("CheckLeaseAdmission(%q) accepted a path outside the managed state root", path)
		}
	}
}
