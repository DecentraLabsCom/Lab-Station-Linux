package agent

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/decentralabs/lab-station-linux/internal/config"
	"github.com/decentralabs/lab-station-linux/internal/host"
	"github.com/decentralabs/lab-station-linux/internal/privileged"
)

type fakeSupervisor struct {
	name   string
	states map[string]string
	err    error
}

func (f fakeSupervisor) Name() string    { return f.name }
func (f fakeSupervisor) Available() bool { return true }
func (f fakeSupervisor) ServiceState(unit string) (string, error) {
	if f.err != nil {
		return "unknown", f.err
	}
	if state, ok := f.states[unit]; ok {
		return state, nil
	}
	return "inactive", nil
}
func (f fakeSupervisor) ServiceAction(string, string) error { return f.err }

type fakeRuntime struct {
	supervisor            host.Supervisor
	interfaces            []map[string]string
	local                 []map[string]any
	sessionSnapshots      [][]map[string]any
	sessionSnapshotIndex  int
	sessionKnownSnapshots []bool
	sessionKnownIndex     int
	remoteSnapshots       [][]map[string]any
	remoteSnapshotIndex   int
	remote                []map[string]any
	sessionsOK            bool
	wakeOK                bool
	wakeOn                bool
	wakeSaved             bool
	rdpConnected          bool
	rdpStateKnown         bool
	hibernate             bool
	notifyErr             error
	notices               []string
	confirmationErr       error
	confirmations         []string
	notifyStarted         chan struct{}
	notifyRelease         <-chan struct{}
}

func (f *fakeRuntime) Supervisor() host.Supervisor            { return f.supervisor }
func (f *fakeRuntime) NetworkInterfaces() []map[string]string { return f.interfaces }
func (f *fakeRuntime) Sessions() ([]map[string]any, []map[string]any, bool) {
	sessionsOK := f.sessionsOK
	if len(f.sessionKnownSnapshots) > 0 {
		index := f.sessionKnownIndex
		if index >= len(f.sessionKnownSnapshots) {
			index = len(f.sessionKnownSnapshots) - 1
		} else if f.sessionKnownIndex < len(f.sessionKnownSnapshots)-1 {
			f.sessionKnownIndex++
		}
		sessionsOK = f.sessionKnownSnapshots[index]
	}
	remote := f.remote
	if len(f.remoteSnapshots) > 0 {
		index := f.remoteSnapshotIndex
		if index >= len(f.remoteSnapshots) {
			index = len(f.remoteSnapshots) - 1
		} else if f.remoteSnapshotIndex < len(f.remoteSnapshots)-1 {
			f.remoteSnapshotIndex++
		}
		remote = f.remoteSnapshots[index]
	}
	if len(f.sessionSnapshots) > 0 {
		index := f.sessionSnapshotIndex
		if index >= len(f.sessionSnapshots) {
			index = len(f.sessionSnapshots) - 1
		} else if f.sessionSnapshotIndex < len(f.sessionSnapshots)-1 {
			f.sessionSnapshotIndex++
		}
		return append([]map[string]any(nil), f.sessionSnapshots[index]...), append([]map[string]any(nil), remote...), sessionsOK
	}
	return append([]map[string]any(nil), f.local...), append([]map[string]any(nil), remote...), sessionsOK
}
func (f *fakeRuntime) RDPClientsConnected() (bool, bool)           { return f.rdpConnected, f.rdpStateKnown }
func (f *fakeRuntime) WakeStatus([]map[string]string) (bool, bool) { return f.wakeOK, f.wakeOn }
func (f *fakeRuntime) WakePersistent([]map[string]string) bool     { return f.wakeSaved }
func (f *fakeRuntime) EnergyStatus() host.EnergyStatus {
	return host.EnergyStatus{SuspendStates: []string{"mem", "disk"}, ActiveSwap: true, HibernateSupported: f.hibernate, Supervisor: f.supervisor.Name(), InhibitorsAvailable: true, ActiveInhibitors: 1, AutomaticSuspendPolicy: "managed"}
}
func (f *fakeRuntime) KernelRelease() string              { return "test-kernel" }
func (f *fakeRuntime) LocalGraphicsPresent() bool         { return true }
func (f *fakeRuntime) UserPasswordConfigured(string) bool { return true }
func (f *fakeRuntime) NotifyLocalUsers(message string) error {
	f.notices = append(f.notices, message)
	if f.notifyStarted != nil {
		select {
		case f.notifyStarted <- struct{}{}:
		default:
		}
	}
	if f.notifyRelease != nil {
		<-f.notifyRelease
	}
	return f.notifyErr
}
func (f *fakeRuntime) HibernateSupported() bool { return f.hibernate }

func newTestAgent(t *testing.T, profile string, runtime *fakeRuntime) (*Agent, *[]map[string]any) {
	t.Helper()
	cfg := config.Defaults()
	cfg.Name = "station-test"
	cfg.Profile = profile
	cfg.GuardGraceSeconds = 0
	stationRoot := t.TempDir()
	cfg.StateDir = filepath.Join(stationRoot, "data")
	if err := os.MkdirAll(cfg.StateDir, 0o750); err != nil {
		t.Fatal(err)
	}
	workHome := filepath.Join(stationRoot, "tiny-desk-home")
	if err := os.MkdirAll(workHome, 0o700); err != nil {
		t.Fatal(err)
	}
	calls := &[]map[string]any{}
	a := &Agent{Config: cfg, Runtime: runtime}
	a.cleanWorkData = func() error { return cleanTinyDeskWorkingDataAt(workHome, stationRoot) }
	a.runHelper = func(_ context.Context, raw []byte) error {
		var request map[string]any
		if err := json.Unmarshal(raw, &request); err != nil {
			return err
		}
		*calls = append(*calls, request)
		if request["operation"] == "confirm-local-session" {
			runtime.confirmations = append(runtime.confirmations, fmt.Sprint(request["sessionId"]))
			return runtime.confirmationErr
		}
		if request["operation"] == "terminate-session" {
			if sessionID, ok := request["sessionId"].(string); ok {
				runtime.local = removeSessionByID(runtime.local, sessionID)
				runtime.remote = removeSessionByID(runtime.remote, sessionID)
			}
		}
		return nil
	}
	return a, calls
}

func removeSessionByID(sessions []map[string]any, id string) []map[string]any {
	remaining := sessions[:0]
	for _, session := range sessions {
		if session["id"] != id {
			remaining = append(remaining, session)
		}
	}
	return remaining
}

func TestTinyDeskCloseCoordinatesConfiguredForSingleAndPrimaryMultiAppOnly(t *testing.T) {
	if tinyDeskCloseCoordinatesConfigured(config.Defaults()) {
		t.Fatal("default single-app configuration unexpectedly has close coordinates")
	}

	single := config.Defaults()
	single.Application.CloseCoordinates = []int{120, 240}
	if !tinyDeskCloseCoordinatesConfigured(single) {
		t.Fatal("single-app close coordinates were not detected")
	}

	multi := config.Defaults()
	multi.Applications = []config.ApplicationLaunch{
		{ID: "primary", Command: "/opt/lab/apps/primary", CloseCoordinates: []int{120, 240}},
		{ID: "secondary", Command: "/opt/lab/apps/secondary"},
	}
	if !tinyDeskCloseCoordinatesConfigured(multi) {
		t.Fatal("primary multi-app close coordinates were not detected")
	}
	multi.Applications[0].CloseCoordinates = nil
	multi.Applications[1].CloseCoordinates = []int{20, 30}
	if tinyDeskCloseCoordinatesConfigured(multi) {
		t.Fatal("secondary app coordinates were treated as workspace close coordinates")
	}
}

func TestValidateCommandAllowlistAndInjectionBoundary(t *testing.T) {
	allowed := []struct {
		command string
		args    []string
	}{
		{"identity", nil},
		{"status-json", nil},
		{"prepare-session", []string{"--guard-grace=0", "--guard-notify=false"}},
		{"release-session", []string{"--reboot=false"}},
		{"session guard", []string{"--user=instructor_1", "--no-guard"}},
		{"power", []string{"shutdown", "--require-wake=false"}},
		{"recovery reboot-if-needed", []string{"--force", "--timeout=10"}},
		{"local-mode", []string{"set", "--ttl=60"}},
		{"service", []string{"status"}},
		{"fmu-executor", []string{"restart"}},
	}
	for _, test := range allowed {
		t.Run(test.command+"/allowed", func(t *testing.T) {
			if err := ValidateCommand(test.command, test.args); err != nil {
				t.Fatalf("allowed command rejected: %v", err)
			}
		})
	}

	denied := []struct {
		command string
		args    []string
	}{
		{"bash", []string{"-c", "id"}},
		{"status-json", []string{"--anything"}},
		{"prepare-session", []string{"--unknown"}},
		{"prepare-session", []string{"--guard-message=hello;id"}},
		{"release-session", []string{"--reboot=true\n"}},
		{"session guard", []string{"--user=../root"}},
		{"power", []string{"reboot"}},
		{"power", []string{"shutdown", "--delay=1;id"}},
		{"local-mode", []string{"set", "--ttl=59"}},
		{"local-mode", []string{"set", "--ttl=86401"}},
		{"service", []string{"restart"}},
		{"fmu-executor", []string{"exec", "--", "id"}},
	}
	for _, test := range denied {
		t.Run(test.command+"/denied", func(t *testing.T) {
			if err := ValidateCommand(test.command, test.args); err == nil {
				t.Fatalf("unsafe command accepted: %q %#v", test.command, test.args)
			}
		})
	}
	if err := ValidateCommand("prepare-session", make([]string, 13)); err == nil {
		t.Fatal("accepted more than the global argument limit")
	}
}

func TestOperationBudgetsAreBoundedByCommandClass(t *testing.T) {
	for _, test := range []struct {
		command string
		args    []string
		want    time.Duration
	}{
		{"identity", nil, 15 * time.Second},
		{"prepare-session", nil, 150 * time.Second},
		{"session guard", nil, 150 * time.Second},
		{"release-session", nil, 90 * time.Second},
		{"fmu-executor", []string{"status"}, 15 * time.Second},
		{"fmu-executor", []string{"restart"}, 90 * time.Second},
		{"power", []string{"reboot"}, 90 * time.Second},
	} {
		if got := operationBudget(test.command, test.args); got != test.want {
			t.Errorf("operationBudget(%q, %v) = %v, want %v", test.command, test.args, got, test.want)
		}
	}
}

func TestExecutePropagatesCancellationToPrivilegedHelper(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}}
	a, _ := newTestAgent(t, "fmu-only", runtime)
	a.runHelper = func(ctx context.Context, _ []byte) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := a.Execute(ctx, "cancelled-fmu-action", "fmu-executor", []string{"restart"})
	if result.ExitCode != 2 || result.Metadata["backend"] != "systemd" {
		t.Fatalf("cancelled helper operation did not return a bounded failure: %#v", result)
	}
}

func TestSessionGuardOptionsValidateValuesAndTargeting(t *testing.T) {
	options, err := parseSessionGuardOptions([]string{"--guard-grace=5", "--guard-message=Save now", "--guard-notify=false", "--no-guard=false"}, 30, true)
	if err != nil {
		t.Fatal(err)
	}
	if options.GraceSeconds != 5 || options.Message != "Save now" || options.Notify || options.NoGuard {
		t.Fatalf("unexpected parsed options: %#v", options)
	}
	for _, args := range [][]string{
		{"--guard-grace=91"}, {"--guard-grace=-1"}, {"--guard-message="},
		{"--guard-notify=maybe"}, {"--no-guard=maybe"}, {"--user=student"},
	} {
		if _, err := parseSessionGuardOptions(args, 30, false); err == nil {
			t.Errorf("prepare-session accepted invalid options %#v", args)
		}
	}
	if _, err := parseSessionGuardOptions([]string{"--user=bad user"}, 30, true); err == nil {
		t.Fatal("accepted a username with shell whitespace")
	}
}

func TestLocalModeSetStatusExpiryAndClear(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, _ := newTestAgent(t, "hybrid", runtime)

	set := a.Execute(context.Background(), "set-1", "local-mode", []string{"set", "--ttl=60"})
	if set.ExitCode != 0 {
		t.Fatalf("set failed: %#v", set)
	}
	status := a.Execute(context.Background(), "status-1", "local-mode", []string{"status"})
	var value map[string]any
	if err := json.Unmarshal([]byte(status.Stdout), &value); err != nil {
		t.Fatal(err)
	}
	if value["enabled"] != true {
		t.Fatalf("local mode should be active: %#v", value)
	}
	expires, err := time.Parse(time.RFC3339Nano, value["expiresAt"].(string))
	if err != nil || time.Until(expires) < 55*time.Second || time.Until(expires) > 65*time.Second {
		t.Fatalf("local mode expiry outside requested TTL: %v (%v)", expires, err)
	}
	cleared := a.Execute(context.Background(), "clear-1", "local-mode", []string{"clear"})
	if cleared.ExitCode != 0 || a.localModeEnabled() {
		t.Fatalf("clear did not disable local mode: result=%#v", cleared)
	}
}

func TestLocalModeLegacyMarkerExpiresAfterEightHours(t *testing.T) {
	created := time.Now().UTC().Add(-9 * time.Hour)
	if got := localModeExpiry([]byte(created.Format(time.RFC3339Nano))); !got.Equal(created.Add(8 * time.Hour)) {
		t.Fatalf("legacy marker expires at %v, want %v", got, created.Add(8*time.Hour))
	}
	if got := localModeExpiry([]byte(`{"expiresAt":"invalid"}`)); !got.IsZero() {
		t.Fatalf("malformed marker should not manufacture an expiry: %v", got)
	}
}

func TestLocalModeMarkerPolicyMatchesSharedMatrix(t *testing.T) {
	matrix := loadPortableParityMatrix(t)
	policy := matrix.LocalMode
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, _ := newTestAgent(t, "hybrid", runtime)
	markerPath := filepath.Join(a.Config.StateDir, "local-mode.flag")

	if err := os.WriteFile(markerPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if policy.MalformedLegacyMarker != "active-until-explicit-clear" || !a.localModeEnabled() {
		t.Fatal("malformed local-mode marker must remain active until explicitly cleared")
	}

	expired := time.Now().UTC().Add(-9 * time.Hour).Format(time.RFC3339Nano)
	if err := os.WriteFile(markerPath, []byte(expired), 0o600); err != nil {
		t.Fatal(err)
	}
	if policy.ExpiredLegacyTimestamp != "inactive" || a.localModeEnabled() {
		t.Fatal("expired legacy local-mode timestamp must be cleared")
	}
	if _, err := os.Stat(markerPath); !os.IsNotExist(err) {
		t.Fatalf("expired marker was not removed: %v", err)
	}
}

func TestStatusSummaryTracksPrimaryCapability(t *testing.T) {
	matrix := loadPortableParityMatrix(t)
	for _, profile := range matrix.PortableStatus.Profiles {
		t.Run(profile, func(t *testing.T) {
			runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
			a, _ := newTestAgent(t, profile, runtime)
			raw, err := json.Marshal(a.Status())
			if err != nil {
				t.Fatal(err)
			}
			var status map[string]any
			if err := json.Unmarshal(raw, &status); err != nil {
				t.Fatal(err)
			}
			assertPortableStatusContract(t, status, "linux", matrix)
		})
	}
}

func TestArtifactAllowlistUsesLiveStatusAndSessionEventFile(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, _ := newTestAgent(t, "hybrid", runtime)

	for _, name := range []string{"status", "heartbeat"} {
		raw, err := a.Artifact(name)
		if err != nil {
			t.Fatalf("Artifact(%q): %v", name, err)
		}
		var status map[string]any
		if err := json.Unmarshal(raw, &status); err != nil || status["schemaVersion"] != "3.0.0" {
			t.Fatalf("Artifact(%q) did not return current status JSON: %s, %v", name, raw, err)
		}
	}

	a.appendEvent(map[string]any{"event": "guarded", "user": "student"})
	raw, err := a.Artifact("session-events")
	if err != nil || !strings.Contains(string(raw), `"event":"guarded"`) {
		t.Fatalf("session-events artifact = %q, %v", raw, err)
	}
	if _, err := a.Artifact("unlisted-secret"); err == nil {
		t.Fatal("Artifact accepted an unlisted path")
	}
	if _, err := (&Agent{Config: config.Config{StateDir: filepath.Join(t.TempDir(), "missing")}}).Artifact("session-events"); err == nil {
		t.Fatal("Artifact hid an unavailable session event file")
	}
}

func TestNewIDProducesUniqueFixedWidthHexIdentifiers(t *testing.T) {
	first, second := newID(), newID()
	if len(first) != 32 || len(second) != 32 || first == second {
		t.Fatalf("newID() values = %q and %q; want distinct 32-character IDs", first, second)
	}
	if _, err := hex.DecodeString(first); err != nil {
		t.Fatalf("newID() returned non-hex data: %q", first)
	}
}

func TestArchitectureMappingCoversSupportedReleaseTargets(t *testing.T) {
	for goarch, want := range map[string]string{
		"amd64":   "x86_64",
		"arm64":   "aarch64",
		"386":     "x86",
		"arm":     "armv7",
		"riscv64": "",
	} {
		if got := architectureFor(goarch); got != want {
			t.Errorf("architectureFor(%q) = %q, want %q", goarch, got, want)
		}
	}
	if got := architecture(); got != architectureFor(runtime.GOARCH) {
		t.Fatalf("host architecture = %q, want mapping for %q", got, runtime.GOARCH)
	}
}

func TestFMUCleanupRestartsActiveServiceBeforeClearingTemporaryState(t *testing.T) {
	oldEntry := fmuExecutorApplicationEntry
	t.Cleanup(func() { fmuExecutorApplicationEntry = oldEntry })
	entry := filepath.Join(t.TempDir(), "fmu", "app", "main.py")
	if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(entry, []byte("installed"), 0o600); err != nil {
		t.Fatal(err)
	}
	fmuExecutorApplicationEntry = entry

	tests := []struct {
		name                string
		supervisor          host.Supervisor
		state               string
		helpErrorAt         string
		deactivateOnRestart bool
		wantError           string
		wantOperations      []string
	}{
		{name: "active service restarts then cleans", state: "active", wantOperations: []string{"service-action:restart", "fmu-clean-temp"}},
		{name: "inactive service only cleans", state: "inactive", wantOperations: []string{"fmu-clean-temp"}},
		{name: "supervisor unavailable", wantError: "supervisor is unavailable"},
		{name: "unknown state", state: "unknown", wantError: "service state is unavailable"},
		{name: "restart rejected", state: "active", helpErrorAt: "service-action", wantError: "could not be restarted", wantOperations: []string{"service-action:restart"}},
		{name: "restart did not remain active", state: "active", deactivateOnRestart: true, wantError: "did not return to the active state", wantOperations: []string{"service-action:restart"}},
		{name: "cleanup rejected", state: "inactive", helpErrorAt: "fmu-clean-temp", wantError: "temporary state could not be removed", wantOperations: []string{"fmu-clean-temp"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			states := map[string]string{}
			unit := serviceUnit("systemd", "decentralabs-labstation-fmu.service")
			if test.state != "" {
				states[unit] = test.state
			}
			supervisor := test.supervisor
			if supervisor == nil && test.name != "supervisor unavailable" {
				supervisor = fakeSupervisor{name: "systemd", states: states}
			}
			runtime := &fakeRuntime{supervisor: supervisor}
			agent := &Agent{Config: config.Defaults(), Runtime: runtime}
			var operations []string
			agent.runHelper = func(_ context.Context, encoded []byte) error {
				var call map[string]any
				if err := json.Unmarshal(encoded, &call); err != nil {
					return err
				}
				operation, _ := call["operation"].(string)
				label := operation
				if action, ok := call["action"].(string); ok {
					label += ":" + action
				}
				operations = append(operations, label)
				if label == test.helpErrorAt || test.helpErrorAt != "" && operation == test.helpErrorAt {
					return errors.New("synthetic helper refusal")
				}
				if operation == "service-action" && test.deactivateOnRestart {
					states[unit] = "inactive"
				}
				return nil
			}
			err := agent.cleanFMUExecutorState(context.Background())
			if test.wantError == "" {
				if err != nil {
					t.Fatalf("cleanFMUExecutorState() error = %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("cleanFMUExecutorState() error = %v, want text %q", err, test.wantError)
			}
			if strings.Join(operations, ",") != strings.Join(test.wantOperations, ",") {
				t.Fatalf("helper operations = %v, want %v", operations, test.wantOperations)
			}
		})
	}

	fmuExecutorApplicationEntry = filepath.Join(t.TempDir(), "not-installed")
	agentWithoutInstall := &Agent{Config: config.Defaults()}
	if err := agentWithoutInstall.cleanFMUExecutorState(context.Background()); err != nil {
		t.Fatalf("absent FMU Executor should require no cleanup: %v", err)
	}
}

func TestHostRuntimeUsesSystemFallbackAndAtomicWriteRefusesUnwritableTargets(t *testing.T) {
	if (&Agent{}).hostRuntime() == nil {
		t.Fatal("agent without an injected runtime did not use the Linux host runtime")
	}

	root := t.TempDir()
	t.Run("temporary path cannot be opened", func(t *testing.T) {
		path := filepath.Join(root, "blocked")
		if err := os.Mkdir(path+".tmp", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := atomicWrite(path, []byte("replacement"), 0o600); err == nil {
			t.Fatal("atomicWrite accepted a directory at its temporary-file path")
		}
	})
	t.Run("destination cannot be atomically replaced", func(t *testing.T) {
		path := filepath.Join(root, "directory-target")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := atomicWrite(path, []byte("replacement"), 0o600); err == nil {
			t.Fatal("atomicWrite replaced a directory with a regular file")
		}
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			t.Fatalf("failed atomic replacement changed the destination: info=%v err=%v", info, err)
		}
	})
	unlockState(nil)
}

func TestShutdownIdleGuardExplainsEveryActiveBlocker(t *testing.T) {
	cases := []struct {
		name     string
		runtime  *fakeRuntime
		local    bool
		wantText string
	}{
		{name: "unavailable inventory", runtime: &fakeRuntime{sessionsOK: false}, wantText: "session inventory is unavailable"},
		{name: "invalid inventory entry", runtime: &fakeRuntime{sessionsOK: true, local: []map[string]any{{"kind": "local"}}}, wantText: "session inventory is invalid"},
		{name: "active user", runtime: &fakeRuntime{sessionsOK: true, remote: []map[string]any{{"kind": "remote", "active": true}}}, wantText: "a user session is active"},
		{name: "only service sessions", runtime: &fakeRuntime{sessionsOK: true, local: []map[string]any{{"kind": "service", "active": true}}, remote: []map[string]any{{"kind": "management", "active": true}}}},
		{name: "local mode", runtime: &fakeRuntime{sessionsOK: true}, local: true, wantText: "local mode is active"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			a, _ := newTestAgent(t, "hybrid", testCase.runtime)
			if testCase.local {
				if err := os.WriteFile(filepath.Join(a.Config.StateDir, "local-mode.flag"), []byte("active"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if got := a.shutdownIdleBlockReason(testCase.runtime); got != testCase.wantText {
				t.Fatalf("shutdown idle block reason = %q, want %q", got, testCase.wantText)
			}
		})
	}
}

func TestDedicatedReleaseTargetsOnlyActiveNonLabuserLocalSessions(t *testing.T) {
	sessions := []map[string]any{
		{"id": "not-local", "kind": "remote", "user": "instructor", "active": true},
		{"id": "ended", "kind": "local", "user": "instructor", "active": false},
		{"id": "protected-labuser", "kind": "local", "user": "labuser", "active": true},
		{"id": "empty-user", "kind": "local", "user": "  ", "active": true},
		{"id": "instructor", "kind": "local", "user": " instructor ", "active": true},
		{"id": "unknown-active", "kind": "local", "user": "student"},
	}
	targets := dedicatedLocalReleaseTargets(sessions)
	if len(targets) != 2 || targets[0]["id"] != "instructor" || targets[1]["id"] != "unknown-active" {
		t.Fatalf("dedicated release targets = %#v", targets)
	}
}

func TestAgentStateAndPrivilegedHelpersFailClosedOnUnavailableResources(t *testing.T) {
	stateDir := t.TempDir()
	a := &Agent{Config: config.Config{StateDir: stateDir}, secretProbe: func() bool { return true }}
	if len(a.latestOperation()) != 0 {
		t.Fatal("missing operation state should be empty")
	}
	if err := os.WriteFile(filepath.Join(stateDir, "service-state.json"), []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(a.latestOperation()) != 0 {
		t.Fatal("malformed operation state should be ignored")
	}
	if err := os.WriteFile(filepath.Join(stateDir, "service-state.json"), []byte(`{"command":"release-session","exitCode":0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := a.latestOperation()["command"]; got != "release-session" {
		t.Fatalf("latest operation command = %v", got)
	}
	if !a.fmuSecretConfigured() {
		t.Fatal("configured secret probe was not used")
	}
	a.secretProbe = func() bool { return false }
	if a.fmuSecretConfigured() {
		t.Fatal("unconfigured secret probe was reported as ready")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.helper(canceled, map[string]any{"operation": "power-shutdown"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("helper did not preserve cancellation before sudo fallback: %v", err)
	}
	if err := atomicJSON(filepath.Join(stateDir, "invalid.json"), make(chan int)); err == nil {
		t.Fatal("atomic JSON write accepted an unmarshalable value")
	}
	blocker := filepath.Join(stateDir, "not-a-directory")
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(blocker, "state"), []byte("value"), 0o600); err == nil {
		t.Fatal("atomic write created state beneath a regular file")
	}
	a.rebootMarker = func() bool { return false }
	if a.rebootRequired() {
		t.Fatal("configured reboot marker unexpectedly reported a reboot")
	}
	a.rebootMarker = func() bool { return true }
	if !a.rebootRequired() {
		t.Fatal("configured reboot marker was ignored")
	}

	for _, testCase := range []struct {
		name string
		sup  host.Supervisor
		want string
	}{
		{name: "missing supervisor", want: "unknown"},
		{name: "failed state query", sup: fakeSupervisor{name: "systemd", err: errors.New("manager unavailable")}, want: "unknown"},
		{name: "known state", sup: fakeSupervisor{name: "openrc", states: map[string]string{"station": "started"}}, want: "started"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if got := serviceState(testCase.sup, "station"); got != testCase.want {
				t.Fatalf("serviceState() = %q, want %q", got, testCase.want)
			}
		})
	}
	textPath := filepath.Join(stateDir, "text")
	if err := os.WriteFile(textPath, []byte("  configured\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if fileText(textPath) != "configured" || fileText(filepath.Join(stateDir, "missing")) != "" {
		t.Fatal("fileText did not trim content or handle a missing file")
	}
	if firstValue("", []string{"unused"}) != "unknown" || firstValue("apt", nil) != "apt" {
		t.Fatal("package manager fallback did not preserve the effective manager")
	}
	if got := capabilityIssues(true, "not ready"); len(got) != 0 {
		t.Fatalf("ready capability issues = %v", got)
	}
	if got := capabilityIssues(false, "not ready"); len(got) != 1 || got[0] != "not ready" {
		t.Fatalf("unready capability issues = %v", got)
	}
}

func runPrivilegedHelperContractCases(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("privileged helper fallback integration requires the disposable root test container")
	}
	helperPath := "/usr/lib/decentralabs/lab-station/labstation-helper"
	originalHelper, err := os.ReadFile(helperPath)
	if err != nil {
		t.Fatalf("save installed privileged helper wrapper: %v", err)
	}
	helperInfo, err := os.Stat(helperPath)
	if err != nil {
		t.Fatalf("inspect installed privileged helper wrapper: %v", err)
	}
	t.Cleanup(func() { _ = os.WriteFile(helperPath, originalHelper, helperInfo.Mode().Perm()) })
	if err := os.MkdirAll(filepath.Dir(privileged.SocketPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(privileged.SocketPath); err == nil {
		t.Fatalf("refusing to replace an existing helper socket at %s", privileged.SocketPath)
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	withSocketResponse := func(response string, call func()) {
		t.Helper()
		listener, err := net.Listen("unix", privileged.SocketPath)
		if err != nil {
			t.Fatalf("listen for privileged helper request: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				done <- err
				return
			}
			defer conn.Close()
			if _, err := io.ReadAll(conn); err != nil {
				done <- err
				return
			}
			_, err = io.WriteString(conn, response+"\n")
			done <- err
		}()
		call()
		_ = listener.Close()
		_ = os.Remove(privileged.SocketPath)
		if err := <-done; err != nil {
			t.Fatalf("serve privileged helper response: %v", err)
		}
	}

	a := &Agent{}
	withSocketResponse(`{"ok":true}`, func() {
		if err := a.helper(context.Background(), map[string]any{"operation": "power-shutdown"}); err != nil {
			t.Fatalf("connected helper request failed: %v", err)
		}
	})
	withSocketResponse(`{"ok":false,"error":"policy denied"}`, func() {
		if err := a.helper(context.Background(), map[string]any{"operation": "power-shutdown"}); err == nil || err.Error() != "policy denied" {
			t.Fatalf("connected helper rejection was not preserved: %v", err)
		}
	})
	withSocketResponse(`{"ok":true,"output":{"configured":true}}`, func() {
		if !a.fmuSecretConfigured() {
			t.Fatal("connected secret-status response was not decoded")
		}
	})
	withSocketResponse(`{"ok":true,"output":{"configured":"yes"}}`, func() {
		if a.fmuSecretConfigured() {
			t.Fatal("malformed connected secret-status output was accepted")
		}
	})

	fallback := "#!/bin/sh\nrequest=$(cat)\ncase \"$request\" in *secret-status*) printf '{\"configured\":true}\\n' ;; *) printf '{\"ok\":true}\\n' ;; esac\n"
	if err := os.WriteFile(helperPath, []byte(fallback), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.helper(context.Background(), map[string]any{"operation": "power-shutdown"}); err != nil {
		t.Fatalf("sudo helper fallback failed after the socket was unavailable: %v", err)
	}
	if !a.fmuSecretConfigured() {
		t.Fatal("sudo secret-status fallback was not decoded")
	}
	denied := "#!/bin/sh\necho 'synthetic helper denial' >&2\nexit 7\n"
	if err := os.WriteFile(helperPath, []byte(denied), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := a.helper(context.Background(), map[string]any{"operation": "power-shutdown"}); err == nil || !strings.Contains(err.Error(), "sudo fallback failed: synthetic helper denial") {
		t.Fatalf("sudo fallback denial did not include its diagnostic: %v", err)
	}
	if a.fmuSecretConfigured() {
		t.Fatal("secret-status fallback accepted a failed helper")
	}
}

func TestApplicationCatalogAvailabilityAndHashesInstalledPrograms(t *testing.T) {
	if os.Getenv("LABSTATION_SETUP_E2E") != "1" {
		t.Skip("uses the disposable root-owned /opt/lab/apps installation tree")
	}
	requireSetupRoot(t)
	appRoot := filepath.Join("/opt/lab/apps", "coverage-probe-"+newID())
	if err := os.MkdirAll(appRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(appRoot) })
	firstCommand := filepath.Join(appRoot, "water-tank")
	secondCommand := filepath.Join(appRoot, "thermostat")
	for path, contents := range map[string]string{
		firstCommand:  "#!/bin/sh\necho tank\n",
		secondCommand: "#!/bin/sh\necho thermostat\n",
	} {
		if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Defaults()
	cfg.Profile = "hybrid"
	cfg.SourcePath = filepath.Join(t.TempDir(), "station.toml")
	if err := os.WriteFile(cfg.SourcePath, []byte("profile = hybrid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Applications = []config.ApplicationLaunch{
		{ID: "water-tank", Command: firstCommand},
		{ID: "thermostat", Command: secondCommand},
	}
	a := &Agent{Config: cfg}
	if !a.applicationAvailable() {
		t.Fatal("valid installed application catalog was reported unavailable")
	}
	firstHash := a.applicationHash()
	firstConfigHash := a.configurationHash()
	if firstHash == "" || firstConfigHash == "" {
		t.Fatal("valid installed programs did not produce application and config hashes")
	}
	if err := os.WriteFile(secondCommand, []byte("#!/bin/sh\necho updated\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if secondHash := a.applicationHash(); secondHash == firstHash {
		t.Fatal("application hash did not change after an installed executable changed")
	}
	if secondConfigHash := a.configurationHash(); secondConfigHash == firstConfigHash {
		t.Fatal("configuration hash did not bind the installed application hash")
	}

	cfg.Applications[1].ID = cfg.Applications[0].ID
	a.Config = cfg
	if a.applicationAvailable() || a.applicationHash() != "" {
		t.Fatal("duplicate application IDs were treated as an available catalog")
	}
	cfg.Applications = nil
	cfg.Application.Command = firstCommand
	a.Config = cfg
	if !a.applicationAvailable() || a.applicationHash() == "" {
		t.Fatal("single-application installations should remain available and hashable")
	}
	cfg.Application.Command = "/usr/bin/bash"
	a.Config = cfg
	if a.applicationAvailable() {
		t.Fatal("shell commands must not be exposed as catalog applications")
	}
	shellCommand := filepath.Join(appRoot, "bash")
	if err := os.WriteFile(shellCommand, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Application.Command = shellCommand
	a.Config = cfg
	if applicationPathAvailable(shellCommand) {
		t.Fatal("an installed shell was accepted as a catalog application")
	}
	outside := filepath.Join(t.TempDir(), "outside-app")
	if err := os.WriteFile(outside, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(appRoot, "escape")
	if err := os.Symlink(outside, escape); err != nil {
		t.Fatal(err)
	}
	if applicationPathAvailable(escape) {
		t.Fatal("application symlink escaping /opt/lab/apps was accepted")
	}
}

func TestStatusLocalSessionIncludesLABUSERPhysicalConsole(t *testing.T) {
	runtime := &fakeRuntime{
		supervisor: fakeSupervisor{name: "systemd"},
		local:      []map[string]any{{"id": "console-1", "user": "labuser", "kind": "local", "active": true}},
		sessionsOK: true,
	}
	a, _ := newTestAgent(t, "dedicated", runtime)
	status := a.Status()
	sessions, ok := status["sessions"].(map[string]any)
	if !ok || sessions["localSessionActive"] != true {
		t.Fatalf("a physical LABUSER console session must be reported as local: %#v", status["sessions"])
	}
}

func TestPrepareLocalSessionPolicyMatchesSharedMatrix(t *testing.T) {
	matrix := loadPortableParityMatrix(t)
	policy := matrix.SessionSafety.PrepareDecision
	cases := []struct {
		name, profile, expected string
		count                   int
		allowEviction           bool
	}{
		{name: "no-local-session", profile: "hybrid", expected: policy["noLocalSession"]},
		{name: "dedicated-warns-and-evicts-local-user", profile: "dedicated", count: 1, expected: policy["dedicatedLocalSession"]},
		{name: "hybrid-protects-unless-authorized", profile: "hybrid", count: 1, expected: policy["hybridLocalSessionWithoutAuthorization"]},
		{name: "hybrid-evicts-after-authorization", profile: "hybrid", count: 1, allowEviction: true, expected: policy["hybridLocalSessionWithAuthorization"]},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := localSessionPrepareDecision(testCase.profile, testCase.count, testCase.allowEviction); got != testCase.expected {
				t.Fatalf("prepare decision = %q, want shared matrix value %q", got, testCase.expected)
			}
		})
	}
}

func TestPrepareUsesDedicatedHandoffAndHybridAuthorizationPolicies(t *testing.T) {
	matrix := loadPortableParityMatrix(t)
	if matrix.SessionSafety.LocalSession != "profile-specific" {
		t.Fatalf("shared local-session policy = %q", matrix.SessionSafety.LocalSession)
	}
	instructor := map[string]any{"id": "local-1", "user": "instructor", "kind": "local"}
	dedicatedRuntime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, local: []map[string]any{instructor}, sessionsOK: true}
	dedicated, calls := newTestAgent(t, "dedicated", dedicatedRuntime)
	var graceSeconds int
	dedicated.waitGraceFn = func(_ context.Context, seconds int) error { graceSeconds = seconds; return nil }
	result := dedicated.Execute(context.Background(), "prepare-dedicated", "prepare-session", nil)
	if result.ExitCode != 0 || result.Metadata["releasedSessions"] != 1 || graceSeconds != 30 || len(dedicatedRuntime.notices) != 1 || len(dedicatedRuntime.confirmations) != 0 || len(*calls) != 1 || (*calls)[0]["operation"] != "terminate-session" {
		t.Fatalf("dedicated Prepare must notify, wait, and hand off without a prompt: result=%#v grace=%d notices=%#v confirmations=%#v helper=%#v", result, graceSeconds, dedicatedRuntime.notices, dedicatedRuntime.confirmations, *calls)
	}

	hybridRuntime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, local: []map[string]any{instructor}, sessionsOK: true}
	hybrid, _ := newTestAgent(t, "hybrid", hybridRuntime)
	hybrid.Config.AllowLocalSessionEviction = false
	result = hybrid.Execute(context.Background(), "prepare-hybrid", "prepare-session", nil)
	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_LOCAL_SESSION_ACTIVE" {
		t.Fatalf("hybrid station should protect instructor session unless eviction was opted in: %#v", result)
	}
}

func TestPrepareRequiresLocalSessionAcknowledgementBeforeEviction(t *testing.T) {
	if policy := loadPortableParityMatrix(t).SessionSafety.LocalEvictionAcknowledgement; policy != "required-for-hybrid-only" {
		t.Fatalf("shared local-session acknowledgement policy = %q", policy)
	}
	teacher := map[string]any{"id": "seat-7", "user": "teacher", "remote": false, "seat": "seat0", "type": "wayland", "kind": "local"}
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, local: []map[string]any{teacher}, sessionsOK: true, confirmationErr: errors.New("instructor declined")}
	a, calls := newTestAgent(t, "hybrid", runtime)
	a.Config.AllowLocalSessionEviction = true
	cleaned := false
	a.cleanWorkData = func() error { cleaned = true; return nil }

	result := a.Execute(context.Background(), "prepare-needs-ack", "prepare-session", nil)
	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_SESSION_ACKNOWLEDGEMENT_REQUIRED" || result.Metadata["retryable"] != true {
		t.Fatalf("Prepare must fail retryably when the instructor does not acknowledge: %#v", result)
	}
	if len(runtime.confirmations) != 1 || runtime.confirmations[0] != "seat-7" || len(*calls) != 1 || (*calls)[0]["operation"] != "confirm-local-session" {
		t.Fatalf("Prepare must request acknowledgement for the local session and stop before logoff: confirmation=%#v helper=%#v", runtime.confirmations, *calls)
	}
	if cleaned || len(runtime.local) != 1 {
		t.Fatalf("Prepare changed session/workspace state without acknowledgement: cleaned=%v local=%#v", cleaned, runtime.local)
	}
}

func TestPrepareEvictsOnlyAfterLocalSessionAcknowledgementAndGrace(t *testing.T) {
	teacher := map[string]any{"id": "seat-8", "user": "teacher", "remote": false, "seat": "seat0", "type": "x11", "kind": "local"}
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, local: []map[string]any{teacher}, sessionsOK: true}
	a, calls := newTestAgent(t, "hybrid", runtime)
	a.Config.AllowLocalSessionEviction = true
	var graceSeconds int
	a.waitGraceFn = func(_ context.Context, seconds int) error { graceSeconds = seconds; return nil }

	result := a.Execute(context.Background(), "prepare-after-ack", "prepare-session", nil)
	if result.ExitCode != 0 || result.Metadata["acknowledgedSessions"] != 1 {
		t.Fatalf("Prepare did not record the instructor acknowledgement: %#v", result)
	}
	if graceSeconds != 30 || len(runtime.confirmations) != 1 || len(*calls) != 2 || (*calls)[0]["operation"] != "confirm-local-session" || (*calls)[1]["operation"] != "terminate-session" {
		t.Fatalf("Prepare must acknowledge, wait the minimum grace, then evict: grace=%d confirmations=%#v helper=%#v", graceSeconds, runtime.confirmations, *calls)
	}
}

func TestSameSessionSnapshotAllowsVoluntaryLogoutButRejectsNewOrChangedSessions(t *testing.T) {
	teacher := map[string]any{"id": "local-1", "user": "teacher", "remote": false, "seat": "seat0", "type": "wayland"}
	student := map[string]any{"id": "local-2", "user": "student", "remote": false, "seat": "seat0", "type": "wayland"}
	newUser := map[string]any{"id": "local-3", "user": "new-user", "remote": false, "seat": "seat0", "type": "wayland"}
	changedTeacher := map[string]any{"id": "local-1", "user": "teacher", "remote": true, "seat": "seat0", "type": "wayland"}

	if !sameSessionSnapshot([]map[string]any{teacher, student}, []map[string]any{student}) {
		t.Fatal("a user voluntarily signing out during the warning period should be accepted")
	}
	if sameSessionSnapshot([]map[string]any{teacher}, []map[string]any{teacher, newUser}) {
		t.Fatal("a new session during the warning period should be rejected")
	}
	if sameSessionSnapshot([]map[string]any{teacher}, []map[string]any{changedTeacher}) {
		t.Fatal("a changed session identity should be rejected")
	}
}

func TestPrepareContinuesWhenInstructorSignsOutDuringGuard(t *testing.T) {
	teacher := map[string]any{"id": "local-1", "user": "teacher", "kind": "local"}
	runtime := &fakeRuntime{
		supervisor:       fakeSupervisor{name: "systemd"},
		sessionSnapshots: [][]map[string]any{{teacher}, {}, {}},
		sessionsOK:       true,
	}
	a, calls := newTestAgent(t, "hybrid", runtime)
	a.Config.AllowLocalSessionEviction = true

	result := a.Execute(context.Background(), "prepare-voluntary-signout", "prepare-session", []string{"--no-guard"})

	if result.ExitCode != 0 || result.Metadata["releasedSessions"] != 0 || len(*calls) != 0 {
		t.Fatalf("a voluntary instructor sign-out should complete without a forced termination: result=%#v helper=%#v", result, *calls)
	}
}

func TestPrepareSessionFailsClosedWhenSessionInventoryUnavailable(t *testing.T) {
	matrix := loadPortableParityMatrix(t)
	if matrix.SessionSafety.UnavailableInventory != "fail-closed" {
		t.Fatalf("shared session-inventory policy = %q", matrix.SessionSafety.UnavailableInventory)
	}
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: false}
	a, _ := newTestAgent(t, "hybrid", runtime)
	result := a.Execute(context.Background(), "prepare", "prepare-session", nil)
	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_SESSION_QUERY_FAILED" {
		t.Fatalf("preparation should fail closed: %#v", result)
	}
}

func TestManualPrepareRefusesRemoteLabUserSessionBeforeCleanup(t *testing.T) {
	runtime := &fakeRuntime{
		supervisor: fakeSupervisor{name: "systemd"},
		remote: []map[string]any{{
			"id":     "xrdp-session-1",
			"user":   "labuser",
			"type":   "x11",
			"seat":   "",
			"remote": false,
			"kind":   "service",
		}},
		sessionsOK: true,
	}
	a, calls := newTestAgent(t, "hybrid", runtime)

	result := a.ExecuteOperator(context.Background(), "operator-prepare", "prepare-session", nil)

	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_REMOTE_SESSION_ACTIVE" {
		t.Fatalf("manual prepare did not refuse the active Tiny Desk session: %#v", result)
	}
	if !strings.Contains(result.Message, "Downloads") || !strings.Contains(result.Message, "no cleanup ran") {
		t.Fatalf("manual prepare did not explain its cleanup effect: %#v", result)
	}
	if len(*calls) != 0 {
		t.Fatalf("manual prepare changed files or closed Tiny Desk while the session remained active: %#v", *calls)
	}
}

func TestPrepareRunsTinyDeskCleanupThroughPrivilegedHelper(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, calls := newTestAgent(t, "hybrid", runtime)
	a.cleanWorkData = nil

	result := a.Execute(context.Background(), "prepare-cleanup", "prepare-session", nil)
	if result.ExitCode != 0 {
		t.Fatalf("prepare failed while exercising Tiny Desk cleanup routing: %#v", result)
	}
	if len(*calls) != 1 || (*calls)[0]["operation"] != "tiny-desk-clean" {
		t.Fatalf("Tiny Desk cleanup did not use the privileged helper: %#v", *calls)
	}
}

func TestManualPrepareRechecksRemoteLabUserBeforeCleanup(t *testing.T) {
	remoteLabUser := map[string]any{
		"id":     "xrdp-session-1",
		"user":   "labuser",
		"type":   "x11",
		"seat":   "",
		"remote": false,
		"kind":   "service",
	}
	runtime := &fakeRuntime{
		supervisor:      fakeSupervisor{name: "systemd"},
		remoteSnapshots: [][]map[string]any{{}, {remoteLabUser}},
		sessionsOK:      true,
	}
	a, calls := newTestAgent(t, "hybrid", runtime)

	result := a.ExecuteOperator(context.Background(), "operator-prepare-race", "prepare-session", nil)

	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_REMOTE_SESSION_ACTIVE" {
		t.Fatalf("manual prepare did not detect the session before cleanup: %#v", result)
	}
	if !result.Metadata["cleanupSkipped"].(bool) || len(*calls) != 0 {
		t.Fatalf("the newly connected LABUSER session must prevent all cleanup: result=%#v helper=%#v", result, *calls)
	}
}

func TestLeasePrepareRequiresGatewayAuthorizationForRemoteLabUserHandoff(t *testing.T) {
	runtime := &fakeRuntime{
		supervisor: fakeSupervisor{name: "systemd"},
		remote: []map[string]any{{
			"id":     "xrdp-session-1",
			"user":   "labuser",
			"type":   "x11",
			"seat":   "",
			"remote": false,
			"kind":   "service",
		}},
		sessionsOK: true,
	}
	a, calls := newTestAgent(t, "dedicated", runtime)
	var graceSeconds int
	a.waitGraceFn = func(_ context.Context, seconds int) error { graceSeconds = seconds; return nil }
	now := time.Now().UTC()
	request := v2LeaseRequest("reservation-prepare", "prepare-session", "lease-prepare-remote", 0, now, now.Add(time.Minute), now.Add(time.Hour))
	refused := dispatchTestRequest(t, a, request)
	if refused.ExitCode != 2 || refused.Metadata["code"] != "STATION_REMOTE_SESSION_ACTIVE" || len(*calls) != 0 {
		t.Fatalf("lease Prepare must fail closed without Gateway proof that the remote session is unreserved: %#v helper=%#v", refused, *calls)
	}

	authorized := strings.Replace(request, `"args":[]`, `"args":["--unreserved-remote-labuser-sessions=xrdp-session-1"]`, 1)
	result := dispatchTestRequest(t, a, authorized)
	if result.ExitCode != 0 || graceSeconds != 30 || len(runtime.notices) != 1 || len(runtime.confirmations) != 0 || len(*calls) != 1 || (*calls)[0]["operation"] != "terminate-session" || (*calls)[0]["sessionId"] != "xrdp-session-1" {
		t.Fatalf("authorized Dedicated reservation Prepare must warn and hand off the exact unreserved session without a prompt: result=%#v grace=%d notices=%#v confirmations=%#v helper=%#v", result, graceSeconds, runtime.notices, runtime.confirmations, *calls)
	}
}

func TestPrepareCleanupFailureIsARecoveryRequiredFailure(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, _ := newTestAgent(t, "hybrid", runtime)
	a.cleanWorkData = func() error { return errors.New("permission denied") }

	result := a.Execute(context.Background(), "prepare-cleanup-fails", "prepare-session", nil)

	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_PREPARE_CLEANUP_FAILED" {
		t.Fatalf("incomplete workspace cleanup must not be reported as a successful warning: %#v", result)
	}
}

func TestPrepareCancellationDuringCleanupCannotSucceed(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, _ := newTestAgent(t, "hybrid", runtime)
	ctx, cancel := context.WithCancel(context.Background())
	a.cleanWorkData = func() error {
		cancel()
		return context.Canceled
	}

	result := a.Execute(ctx, "prepare-cancelled", "prepare-session", nil)
	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_OPERATION_CANCELLED" {
		t.Fatalf("cancelled preparation was reported as successful or warning-only: %#v", result)
	}
}

func TestGuardTargetsOnlyRequestedLocalUserAndRecordsOutcome(t *testing.T) {
	runtime := &fakeRuntime{
		supervisor: fakeSupervisor{name: "systemd"},
		local:      []map[string]any{{"id": "1", "user": "teacher"}, {"id": "2", "user": "student"}},
		sessionsOK: true,
		notifyErr:  errors.New("wall unavailable"),
	}
	a, _ := newTestAgent(t, "hybrid", runtime)
	result := a.Execute(context.Background(), "guard-1", "session guard", []string{"--user=teacher", "--guard-grace=0"})
	if result.ExitCode != 1 || result.Outcome != "warning" {
		t.Fatalf("notification failure should be visible as a warning: %#v", result)
	}
	var metadata map[string]any
	if err := json.Unmarshal(mustJSON(t, result.Metadata), &metadata); err != nil {
		t.Fatal(err)
	}
	sessions := metadata["localSessions"].([]any)
	if len(sessions) != 1 || sessions[0].(map[string]any)["user"] != "teacher" {
		t.Fatalf("guard did not filter to selected user: %#v", metadata)
	}
	if len(runtime.notices) != 1 || !strings.Contains(runtime.notices[0], "reservation") {
		t.Fatalf("expected one default local warning, got %#v", runtime.notices)
	}
}

func TestGuardCanSkipNotificationAndReportsQueryFailure(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, local: []map[string]any{{"user": "teacher"}}, sessionsOK: true}
	a, _ := newTestAgent(t, "hybrid", runtime)
	result := a.Execute(context.Background(), "guard-2", "session guard", []string{"--no-guard", "--guard-notify=false"})
	if result.ExitCode != 1 || len(runtime.notices) != 0 || result.Metadata["noGuard"] != true {
		t.Fatalf("no-guard must avoid notifications and waits while warning that a session remains: %#v", result)
	}
	runtime.sessionsOK = false
	result = a.Execute(context.Background(), "guard-3", "session guard", nil)
	if result.ExitCode != 1 || result.Metadata["queryOk"] != false {
		t.Fatalf("guard must surface unavailable session inventory: %#v", result)
	}
}

func TestReleaseTerminatesOnlyTinyDeskAndNeverRebootsWhileLocalUsersRemain(t *testing.T) {
	runtime := &fakeRuntime{
		supervisor: fakeSupervisor{name: "openrc"},
		local:      []map[string]any{{"id": "seat-1", "user": "teacher"}},
		remote: []map[string]any{
			{"id": "rdp-1", "user": "labuser", "remote": false, "seat": "", "type": "x11"},
			{"id": "ssh-1", "user": "labstation-ops", "type": "tty"},
		},
		sessionsOK: true,
	}
	a, calls := newTestAgent(t, "hybrid", runtime)
	result := a.Execute(context.Background(), "release-1", "release-session", []string{"--reboot", "--reboot-timeout=0"})
	if result.ExitCode != 1 || result.Metadata["rebootRequested"] != true || result.Metadata["rebootScheduled"] != false || result.Metadata["rebootDeferred"] != true || result.Metadata["rebootReason"] != "active user sessions" {
		t.Fatalf("release must defer reboot while a local user remains: %#v", result)
	}
	if len(*calls) != 1 || (*calls)[0]["sessionId"] != "rdp-1" || (*calls)[0]["operation"] != "terminate-session" {
		t.Fatalf("only the labuser X11 session may be terminated: %#v", *calls)
	}
	if (*calls)[0]["sessionRemote"] != "no" || (*calls)[0]["sessionSeat"] != "" || (*calls)[0]["forceSession"] != true || (*calls)[0]["terminateOnCloseFailure"] != true {
		t.Fatalf("release did not preserve the seatless XRDP identity reported by logind: %#v", *calls)
	}
	if (*calls)[0]["closeTimeoutSeconds"] != float64(10) {
		t.Fatalf("release did not pass the shared 10 second close deadline: %#v", *calls)
	}
	if _, ok := (*calls)[0]["action"]; ok {
		t.Fatal("management SSH or local user session reached privileged action")
	}
}

func TestReleaseRejectsUncertainSessionsAndRDPStateBeforeCleanup(t *testing.T) {
	remoteLabUser := map[string]any{"id": "rdp-1", "user": "labuser", "type": "x11", "remote": true, "seat": ""}
	cases := []struct {
		name      string
		profile   string
		args      []string
		runtime   *fakeRuntime
		cancel    bool
		localMode bool
		operator  bool
		wantCode  string
	}{
		{name: "FMU-only profile", profile: "fmu-only", runtime: &fakeRuntime{sessionsOK: true}, wantCode: "STATION_PROFILE_UNSUPPORTED"},
		{name: "protect flag rejects values", profile: "hybrid", args: []string{"--protect-local-sessions=true"}, runtime: &fakeRuntime{sessionsOK: true}, wantCode: "STATION_COMMAND_REJECTED"},
		{name: "reboot flag rejects unknown values", profile: "hybrid", args: []string{"--reboot=maybe"}, runtime: &fakeRuntime{sessionsOK: true}, wantCode: "STATION_COMMAND_REJECTED"},
		{name: "reboot timeout requires value", profile: "hybrid", args: []string{"--reboot-timeout"}, runtime: &fakeRuntime{sessionsOK: true}, wantCode: "STATION_COMMAND_REJECTED"},
		{name: "reboot timeout rejects non-number", profile: "hybrid", args: []string{"--reboot-timeout=later"}, runtime: &fakeRuntime{sessionsOK: true}, wantCode: "STATION_COMMAND_REJECTED"},
		{name: "reboot timeout is bounded", profile: "hybrid", args: []string{"--reboot-timeout=31"}, runtime: &fakeRuntime{sessionsOK: true}, wantCode: "STATION_COMMAND_REJECTED"},
		{name: "session inventory unavailable", profile: "hybrid", runtime: &fakeRuntime{sessionsOK: false}, wantCode: "STATION_SESSION_QUERY_FAILED"},
		{name: "local mode protects automatic release", profile: "hybrid", args: []string{"--protect-local-sessions"}, runtime: &fakeRuntime{sessionsOK: true}, localMode: true, wantCode: "STATION_LOCAL_MODE_ACTIVE"},
		{name: "active local user protects automatic release", profile: "hybrid", args: []string{"--protect-local-sessions"}, runtime: &fakeRuntime{sessionsOK: true, local: []map[string]any{{"id": "seat-1", "user": "teacher", "kind": "local", "active": true}}}, wantCode: "STATION_RELEASE_PROTECTED_SESSION_ACTIVE"},
		{name: "unknown RDP state blocks conditional release", profile: "hybrid", args: []string{"--require-rdp-disconnected"}, runtime: &fakeRuntime{sessionsOK: true}, wantCode: "STATION_RDP_CLIENT_STATE_UNKNOWN"},
		{name: "connected RDP client blocks conditional release", profile: "hybrid", args: []string{"--require-rdp-disconnected"}, runtime: &fakeRuntime{sessionsOK: true, rdpConnected: true, rdpStateKnown: true}, wantCode: "STATION_RDP_CLIENT_CONNECTED"},
		{name: "administrative release protects remote LABUSER", profile: "hybrid", runtime: &fakeRuntime{sessionsOK: true, remote: []map[string]any{remoteLabUser}}, operator: true, wantCode: "STATION_REMOTE_SESSION_ACTIVE"},
		{name: "canceled release stops before session query", profile: "hybrid", runtime: &fakeRuntime{sessionsOK: true}, cancel: true, wantCode: "STATION_OPERATION_CANCELLED"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			runtime := testCase.runtime
			a, calls := newTestAgent(t, testCase.profile, runtime)
			if testCase.localMode {
				if err := os.WriteFile(filepath.Join(a.Config.StateDir, "local-mode.flag"), []byte("active"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx := context.Background()
			if testCase.cancel {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
			}
			var result Result
			if testCase.operator {
				result = a.ExecuteOperator(ctx, "release-safety", "release-session", testCase.args)
			} else {
				result = a.Execute(ctx, "release-safety", "release-session", testCase.args)
			}
			if result.ExitCode != 2 || result.Metadata["code"] != testCase.wantCode || len(*calls) != 0 {
				t.Fatalf("unsafe release was not rejected before cleanup: result=%#v helper=%#v", result, *calls)
			}
		})
	}
}

func TestReleaseCleansFMUExecutorAfterTerminatingTinyDesk(t *testing.T) {
	runtime := &fakeRuntime{
		supervisor: fakeSupervisor{name: "systemd"},
		remote: []map[string]any{{
			"id": "rdp-1", "user": "labuser", "type": "x11", "remote": false, "seat": "",
		}},
		sessionsOK: true,
	}
	a, calls := newTestAgent(t, "dedicated", runtime)
	cleanupFollowedSessionTermination := false
	a.cleanFMUExecutorStateOverride = func(context.Context) error {
		cleanupFollowedSessionTermination = len(*calls) == 1 && (*calls)[0]["operation"] == "terminate-session"
		return nil
	}

	result := a.Execute(context.Background(), "release-fmu-cleanup", "release-session", nil)

	if result.ExitCode != 0 || result.Metadata["fmuCleanupCompleted"] != true {
		t.Fatalf("Release should complete after cleaning FMU sessions and temporary state: %#v", result)
	}
	if !cleanupFollowedSessionTermination {
		t.Fatalf("FMU cleanup should run after the remote Tiny Desk session ends: %#v", *calls)
	}
}

func TestReleaseFMUCleanupFailureBlocksRebootAndRequiresRecovery(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, calls := newTestAgent(t, "hybrid", runtime)
	a.cleanFMUExecutorStateOverride = func(context.Context) error { return errors.New("synthetic FMU cleanup failure") }

	result := a.Execute(context.Background(), "release-fmu-cleanup-fails", "release-session", []string{"--reboot"})

	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_FMU_CLEANUP_FAILED" || result.Metadata["fmuCleanupCompleted"] != false {
		t.Fatalf("incomplete FMU cleanup must make Release a hard failure: %#v", result)
	}
	for _, call := range *calls {
		if call["operation"] == "power-reboot" {
			t.Fatalf("Release must not reboot before FMU cleanup completes: %#v", *calls)
		}
	}
}

func TestReleaseRevalidatesDedicatedLocalSessionsAndReportsRecoveryState(t *testing.T) {
	teacher := map[string]any{"id": "seat-1", "user": "teacher", "kind": "local", "active": true}
	changedTeacher := map[string]any{"id": "seat-2", "user": "teacher", "kind": "local", "active": true}
	cases := []struct {
		name             string
		runtime          *fakeRuntime
		failTermination  bool
		signOutOnFailure bool
		wantCode         string
		wantRetryable    bool
		wantClosedLocal  int
	}{
		{
			name:             "session exits despite helper reporting an error",
			runtime:          &fakeRuntime{local: []map[string]any{teacher}, sessionsOK: true},
			failTermination:  true,
			signOutOnFailure: true,
			wantClosedLocal:  1,
		},
		{
			name:            "active session remains after termination failure",
			runtime:         &fakeRuntime{local: []map[string]any{teacher}, sessionsOK: true},
			failTermination: true,
			wantCode:        "STATION_SESSION_TERMINATION_FAILED",
			wantRetryable:   true,
		},
		{
			name: "session inventory changes during termination",
			runtime: &fakeRuntime{
				sessionSnapshots: [][]map[string]any{{teacher}, {teacher}, {changedTeacher}},
				sessionsOK:       true,
			},
			wantCode:      "STATION_SESSION_CHANGED",
			wantRetryable: true,
		},
		{
			name: "session inventory becomes unknown before termination",
			runtime: &fakeRuntime{
				sessionSnapshots:      [][]map[string]any{{teacher}, {teacher}, {teacher}},
				sessionKnownSnapshots: []bool{true, true, false},
				sessionsOK:            true,
			},
			wantCode:      "STATION_SESSION_QUERY_FAILED",
			wantRetryable: true,
		},
		{
			name: "session inventory becomes unknown after logout",
			runtime: &fakeRuntime{
				local:                 []map[string]any{teacher},
				sessionKnownSnapshots: []bool{true, true, true, false},
				sessionsOK:            true,
			},
			wantCode:        "STATION_SESSION_QUERY_FAILED",
			wantRetryable:   true,
			wantClosedLocal: 1,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			a, _ := newTestAgent(t, "dedicated", testCase.runtime)
			if testCase.failTermination {
				baseHelper := a.runHelper
				a.runHelper = func(ctx context.Context, request []byte) error {
					var operation map[string]any
					if err := json.Unmarshal(request, &operation); err != nil {
						return err
					}
					if operation["operation"] == "terminate-session" {
						if testCase.signOutOnFailure {
							_ = baseHelper(ctx, request)
						}
						return errors.New("synthetic termination failure")
					}
					return baseHelper(ctx, request)
				}
			}
			result := a.Execute(context.Background(), "release-session-snapshot", "release-session", nil)
			if testCase.wantCode == "" {
				if result.ExitCode != 0 || result.Metadata["closedLocalSessions"] != testCase.wantClosedLocal {
					t.Fatalf("Release should count the session that logged out during helper failure: %#v", result)
				}
				return
			}
			if result.ExitCode != 2 || result.Metadata["code"] != testCase.wantCode || result.Metadata["retryable"] != testCase.wantRetryable || result.Metadata["closedLocalSessions"] != testCase.wantClosedLocal {
				t.Fatalf("Release did not report the latest local session state: %#v", result)
			}
		})
	}
}

func TestReleaseReportsDeferredRebootOutcomesAndTimeout(t *testing.T) {
	t.Run("timeout metadata without reboot request", func(t *testing.T) {
		runtime := &fakeRuntime{sessionsOK: true}
		a, _ := newTestAgent(t, "hybrid", runtime)
		result := a.Execute(context.Background(), "release-timeout-metadata", "release-session", []string{"--reboot-timeout=5"})
		if result.ExitCode != 0 || result.Metadata["rebootTimeout"] != 5 || result.Metadata["rebootRequested"] != false {
			t.Fatalf("timeout metadata was not preserved when reboot was not requested: %#v", result)
		}
	})

	t.Run("canceled wait for an active local user", func(t *testing.T) {
		runtime := &fakeRuntime{local: []map[string]any{{"id": "seat-1", "user": "teacher", "kind": "local", "active": true}}, sessionsOK: true}
		a, _ := newTestAgent(t, "hybrid", runtime)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		a.cleanFMUExecutorStateOverride = func(context.Context) error {
			cancel()
			return nil
		}
		result := a.Execute(ctx, "release-reboot-cancel", "release-session", []string{"--reboot", "--reboot-timeout=5"})
		if result.ExitCode != 1 || result.Metadata["rebootDeferred"] != true || result.Metadata["rebootReason"] != "reboot wait cancelled" {
			t.Fatalf("canceled reboot wait was not reported as deferred: %#v", result)
		}
	})

	t.Run("reboot helper failure", func(t *testing.T) {
		runtime := &fakeRuntime{sessionsOK: true}
		a, _ := newTestAgent(t, "hybrid", runtime)
		baseHelper := a.runHelper
		a.runHelper = func(ctx context.Context, request []byte) error {
			var operation map[string]any
			if err := json.Unmarshal(request, &operation); err != nil {
				return err
			}
			if operation["operation"] == "power-reboot" {
				return errors.New("synthetic reboot helper failure")
			}
			return baseHelper(ctx, request)
		}
		result := a.Execute(context.Background(), "release-reboot-failure", "release-session", []string{"--reboot"})
		if result.ExitCode != 1 || result.Metadata["rebootDeferred"] != true || result.Metadata["rebootReason"] != "reboot request failed" {
			t.Fatalf("reboot helper failure was not reported as deferred: %#v", result)
		}
	})
}

func TestPowerHonorsWakeRequirementAndHibernateCapability(t *testing.T) {
	vector := loadPortableParityMatrix(t).Power
	if vector.Action != "shutdown" || !vector.RequireWake || vector.Expected != "blocked" {
		t.Fatalf("unexpected shared power vector: %#v", vector)
	}
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, calls := newTestAgent(t, "dedicated", runtime)
	args := []string{vector.Action}
	if vector.RequireWake {
		args = append(args, "--require-wake")
	}
	result := a.Execute(context.Background(), "power-1", "power", args)
	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_WAKE_NOT_READY" || len(*calls) != 0 {
		t.Fatalf("required WoL failure must block shutdown: %#v", result)
	}
	runtime.wakeOK, runtime.wakeOn, runtime.wakeSaved = true, true, true
	result = a.Execute(context.Background(), "power-2", "power", []string{"shutdown"})
	if result.ExitCode != 0 || len(*calls) != 1 || (*calls)[0]["operation"] != "power-shutdown" {
		t.Fatalf("ready shutdown should dispatch only an allowlisted power operation: %#v", result)
	}
	result = a.Execute(context.Background(), "power-3", "power", []string{"hibernate"})
	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_POWER_UNSUPPORTED" {
		t.Fatalf("unsupported hibernation must be rejected: %#v", result)
	}
}

func TestPowerWarningsWhenWakeIsNotReadyButDoesNotRequireIt(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, calls := newTestAgent(t, "dedicated", runtime)
	result := a.Execute(context.Background(), "power-warning", "power", []string{"shutdown", "--reason=maintenance"})
	if result.ExitCode != 1 || result.Outcome != "warning" || result.Metadata["wakeReady"] != false {
		t.Fatalf("shutdown without a configured WoL policy should report a warning: %#v", result)
	}
	if len(*calls) != 1 || (*calls)[0]["operation"] != "power-shutdown" {
		t.Fatalf("non-required WoL warning should still dispatch the shutdown action: %#v", *calls)
	}
}

func TestPowerIdleRequirementBlocksUsersAndRevalidatesAfterDelay(t *testing.T) {
	activeSession := []map[string]any{{"id": "seat-1", "kind": "local", "user": "teacher", "active": true}}
	for _, testCase := range []struct {
		name    string
		runtime *fakeRuntime
		args    []string
		want    string
	}{
		{name: "active user blocks shutdown", runtime: &fakeRuntime{sessionsOK: true, local: activeSession}, args: []string{"shutdown", "--require-idle"}, want: "STATION_SHUTDOWN_BLOCKED"},
		{name: "unknown inventory blocks shutdown", runtime: &fakeRuntime{sessionsOK: false}, args: []string{"shutdown", "--require-idle"}, want: "STATION_SHUTDOWN_BLOCKED"},
		{name: "idle-only option rejects reboot", runtime: &fakeRuntime{sessionsOK: true}, args: []string{"reboot", "--require-idle"}, want: "STATION_COMMAND_REJECTED"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			a, calls := newTestAgent(t, "dedicated", testCase.runtime)
			result := a.Execute(context.Background(), "power-idle", "power", testCase.args)
			if result.ExitCode != 2 || result.Metadata["code"] != testCase.want || len(*calls) != 0 {
				t.Fatalf("power request did not fail closed: result=%#v helper=%#v", result, *calls)
			}
		})
	}

	runtime := &fakeRuntime{
		sessionsOK: true,
		sessionSnapshots: [][]map[string]any{
			{},
			activeSession,
		},
	}
	a, calls := newTestAgent(t, "dedicated", runtime)
	result := a.Execute(context.Background(), "power-idle-race", "power", []string{"shutdown", "--require-idle", "--delay=1"})
	if result.ExitCode != 2 || result.Metadata["code"] != "STATION_SHUTDOWN_BLOCKED" || len(*calls) != 0 {
		t.Fatalf("power did not recheck sessions after its delay: result=%#v helper=%#v", result, *calls)
	}
}

func TestReleaseRequestsRebootOnlyAfterAllUserSessionsAreGone(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, calls := newTestAgent(t, "hybrid", runtime)
	result := a.Execute(context.Background(), "release-reboot", "release-session", []string{"--reboot"})
	if result.ExitCode != 0 || result.Metadata["rebootRequested"] != true || result.Metadata["rebootScheduled"] != true {
		t.Fatalf("empty station should request a release reboot: %#v", result)
	}
	if len(*calls) != 1 || (*calls)[0]["operation"] != "power-reboot" {
		t.Fatalf("release reboot did not use the privileged allowlist: %#v", *calls)
	}
}

func TestRecoveryRequiresMarkerAndHonorsSessionLocalModeAndCooldownGates(t *testing.T) {
	vector := loadPortableParityMatrix(t).Recovery
	if vector.SafeStationExpected != "no-reboot" {
		t.Fatalf("unexpected shared safe-station recovery result: %#v", vector)
	}
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, calls := newTestAgent(t, "hybrid", runtime)
	marked := false
	a.rebootMarker = func() bool { return marked }
	result := a.Execute(context.Background(), "recovery-empty", "recovery reboot-if-needed", nil)
	if result.ExitCode != 1 || result.Metadata["reason"] != "no supported reboot-required marker is present" {
		t.Fatalf("recovery must do nothing without an OS marker: %#v", result)
	}
	marked = true
	result = a.Execute(context.Background(), "recovery-1", "recovery reboot-if-needed", []string{"--reason=kernel update"})
	if result.ExitCode != 0 || result.Metadata["rebootRequested"] != true || len(*calls) != 1 {
		t.Fatalf("marked station without active users should reboot once: %#v", result)
	}
	result = a.Execute(context.Background(), "recovery-2", "recovery reboot-if-needed", []string{"--force"})
	if result.ExitCode != 1 || result.Metadata["reason"] != "reboot cooldown is active" || len(*calls) != 1 {
		t.Fatalf("24-hour recovery cooldown was not enforced: %#v", result)
	}
	if err := os.Remove(filepath.Join(a.Config.StateDir, "recovery-last.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.Config.StateDir, "local-mode.flag"), []byte(`{"enabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	result = a.Execute(context.Background(), "recovery-local", "recovery reboot-if-needed", nil)
	if result.ExitCode != 1 || result.Metadata["reason"] != "local mode is active" || len(*calls) != 1 {
		t.Fatalf("recovery must defer while local mode is active: %#v", result)
	}
}

func TestRecoveryDefersForActiveUsersAndRemovesCooldownRecordOnHelperFailure(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, local: []map[string]any{{"user": "teacher"}}, sessionsOK: true}
	a, calls := newTestAgent(t, "hybrid", runtime)
	a.rebootMarker = func() bool { return true }
	result := a.Execute(context.Background(), "recovery-user", "recovery reboot-if-needed", nil)
	if result.ExitCode != 1 || result.Metadata["reason"] != "active user sessions" || len(*calls) != 0 {
		t.Fatalf("recovery must not interrupt an active instructor: %#v", result)
	}
	runtime.local = nil
	a.runHelper = func(context.Context, []byte) error { return errors.New("helper unavailable") }
	result = a.Execute(context.Background(), "recovery-failure", "recovery reboot-if-needed", nil)
	if result.ExitCode != 2 || fileExists(filepath.Join(a.Config.StateDir, "recovery-last.json")) {
		t.Fatalf("failed reboot dispatch must be retryable and remove the cooldown marker: %#v", result)
	}
}

func TestRecoveryValidatesOptionsAndRecordsSuccessfulForcedRequest(t *testing.T) {
	for _, args := range [][]string{
		{"--reason="},
		{"--reason=" + strings.Repeat("x", 129)},
		{"--timeout=later"},
		{"--timeout=31"},
		{"--unknown=value"},
		{"bare-option"},
	} {
		t.Run(strings.Join(args, "/"), func(t *testing.T) {
			runtime := &fakeRuntime{sessionsOK: true}
			a, calls := newTestAgent(t, "hybrid", runtime)
			a.rebootMarker = func() bool { return true }
			result := a.Execute(context.Background(), "recovery-invalid-options", "recovery reboot-if-needed", args)
			if result.ExitCode != 2 || result.Metadata["code"] != "STATION_COMMAND_REJECTED" || len(*calls) != 0 {
				t.Fatalf("recovery did not reject malformed options before dispatch: %#v", result)
			}
		})
	}

	runtime := &fakeRuntime{sessionsOK: true}
	a, calls := newTestAgent(t, "hybrid", runtime)
	a.rebootMarker = func() bool { return true }
	result := a.Execute(context.Background(), "recovery-forced", "recovery reboot-if-needed", []string{"--force", "--reason=kernel update", "--timeout=10"})
	if result.ExitCode != 0 || result.Metadata["rebootRequested"] != true || result.Metadata["reason"] != "kernel update" || result.Metadata["forced"] != true || len(*calls) != 1 || (*calls)[0]["operation"] != "power-reboot" {
		t.Fatalf("valid forced recovery was not recorded and dispatched: %#v calls=%#v", result, *calls)
	}
	if _, err := os.Stat(filepath.Join(a.Config.StateDir, "recovery-last.json")); err != nil {
		t.Fatalf("successful recovery did not preserve its cooldown record: %v", err)
	}
}

func TestRecoveryWaitCancellationLeavesNoRebootRequest(t *testing.T) {
	runtime := &fakeRuntime{
		local:      []map[string]any{{"id": "seat-1", "user": "teacher", "kind": "local", "active": true}},
		sessionsOK: true,
	}
	a, calls := newTestAgent(t, "hybrid", runtime)
	a.rebootMarker = func() bool { return true }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result := a.Execute(ctx, "recovery-wait-canceled", "recovery reboot-if-needed", []string{"--timeout=5"})
	if result.ExitCode != 1 || result.Metadata["reason"] != "recovery wait cancelled" || len(*calls) != 0 {
		t.Fatalf("canceled recovery wait was not deferred without rebooting: %#v", result)
	}
}

func TestServiceAndFmuActionsMapSupervisorNamesAndFailClosed(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "openrc", states: map[string]string{"decentralabs-labstation": "started", "decentralabs-labstation-fmu": "stopped"}}, sessionsOK: true}
	a, calls := newTestAgent(t, "fmu-only", runtime)
	status := a.Execute(context.Background(), "service-status", "service", []string{"status"})
	if status.ExitCode != 0 || status.Stdout != "started" || status.Metadata["backend"] != "openrc" {
		t.Fatalf("OpenRC unit normalization failed: %#v", status)
	}
	started := a.Execute(context.Background(), "fmu-start", "fmu-executor", []string{"start"})
	if started.ExitCode != 0 || len(*calls) != 1 || (*calls)[0]["unit"] != "decentralabs-labstation-fmu" {
		t.Fatalf("FMU service action was not allowlisted or normalized: %#v helper=%#v", started, *calls)
	}
	runtime.supervisor = nil
	unavailable := a.Execute(context.Background(), "service-start", "service", []string{"start"})
	if unavailable.ExitCode != 2 || unavailable.Metadata["code"] != "STATION_SERVICE_UNAVAILABLE" {
		t.Fatalf("missing service manager must be an error: %#v", unavailable)
	}
}

func TestFmuStatusAndActionFailuresRemainVisible(t *testing.T) {
	t.Run("missing supervisor", func(t *testing.T) {
		a, _ := newTestAgent(t, "fmu-only", &fakeRuntime{sessionsOK: true})
		result := a.Execute(context.Background(), "fmu-no-supervisor", "fmu-executor", []string{"status"})
		if result.ExitCode != 2 || !strings.Contains(result.Stderr, "service supervisor unavailable") {
			t.Fatalf("missing FMU supervisor was not surfaced: %#v", result)
		}
	})

	t.Run("service state query failure", func(t *testing.T) {
		runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd", err: errors.New("manager unavailable")}, sessionsOK: true}
		a, _ := newTestAgent(t, "fmu-only", runtime)
		result := a.Execute(context.Background(), "fmu-status-failed", "fmu-executor", []string{"status"})
		if result.ExitCode != 1 || result.Stdout != "unknown" || !strings.Contains(result.Stderr, "manager unavailable") || result.Metadata["backend"] != "systemd" {
			t.Fatalf("FMU service state query failure was hidden: %#v", result)
		}
	})

	t.Run("privileged action failure", func(t *testing.T) {
		runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
		a, _ := newTestAgent(t, "fmu-only", runtime)
		a.runHelper = func(context.Context, []byte) error { return errors.New("helper unavailable") }
		result := a.Execute(context.Background(), "fmu-start-failed", "fmu-executor", []string{"start"})
		if result.ExitCode != 2 || !strings.Contains(result.Stderr, "FMU Executor action failed") || result.Metadata["backend"] != "systemd" {
			t.Fatalf("failed FMU action did not expose its service error: %#v", result)
		}
	})
}

func TestArtifactsAreAllowlistedAndHeartbeatsCanBeSynthesized(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a, _ := newTestAgent(t, "hybrid", runtime)
	data, err := a.Artifact("status")
	if err != nil {
		t.Fatal(err)
	}
	var status map[string]any
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	if status["schemaVersion"] != "3.0.0" || status["profile"] != "hybrid" || status["localModeEnabled"] != false {
		t.Fatalf("unexpected synthetic status: %#v", status)
	}
	if _, err := a.Artifact("../../etc/shadow"); err == nil {
		t.Fatal("arbitrary artifact path was accepted")
	}
}

func TestEnergyAuditReturnsRuntimeCapabilities(t *testing.T) {
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "openrc"}, hibernate: true}
	a, _ := newTestAgent(t, "dedicated", runtime)
	result := a.Execute(context.Background(), "energy-audit", "energy audit", nil)
	if result.ExitCode != 0 {
		t.Fatalf("energy audit failed: %#v", result)
	}
	var report map[string]any
	if err := json.Unmarshal([]byte(result.Stdout), &report); err != nil {
		t.Fatal(err)
	}
	if report["supervisor"] != "openrc" || report["hibernateSupported"] != true || report["activeSwap"] != true {
		t.Fatalf("energy audit omitted runtime capabilities: %#v", report)
	}
	inhibitors := report["inhibitors"].(map[string]any)
	if inhibitors["available"] != true || inhibitors["activeCount"] != float64(1) {
		t.Fatalf("inhibitor state was not projected: %#v", inhibitors)
	}
}

func TestWaitGraceReturnsOnTimerOrContextCancellation(t *testing.T) {
	if err := waitGrace(context.Background(), 0); err != nil {
		t.Fatalf("zero grace period should return immediately: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitGrace(ctx, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled grace period error = %v, want context cancellation", err)
	}
}

func TestHelperReceivesJSONOnlyAndReturnsFailureWithoutShellingOut(t *testing.T) {
	a, _ := newTestAgent(t, "hybrid", &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true})
	a.runHelper = func(_ context.Context, raw []byte) error {
		var value map[string]any
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		if _, exists := value["command"]; exists {
			t.Fatal("helper request unexpectedly contains an arbitrary command field")
		}
		if value["operation"] != "service-action" || value["action"] != "start" {
			t.Fatalf("unexpected helper request: %#v", value)
		}
		return errors.New("injected failure")
	}
	result := a.Execute(context.Background(), "service-start", "service", []string{"start"})
	if result.ExitCode != 2 || result.Outcome != "failure" {
		t.Fatalf("helper failure should be a hard failure: %#v", result)
	}
}

func TestOperationRecordsAndAtomicArtifactsStayInsideStateDirectory(t *testing.T) {
	a, _ := newTestAgent(t, "hybrid", &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true})
	result := a.Execute(context.Background(), "operation-1", "service", []string{"start"})
	if result.ExitCode != 0 {
		t.Fatal(result)
	}
	path := filepath.Join(a.Config.StateDir, "service-state.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if record["operationId"] != "operation-1" || record["profile"] != "hybrid" {
		t.Fatalf("operation audit record is incomplete: %#v", record)
	}
	if filepath.Dir(path) != a.Config.StateDir {
		t.Fatal("audit data escaped the configured state directory")
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
