package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/decentralabs/lab-station-linux/internal/agent"
	"github.com/decentralabs/lab-station-linux/internal/config"
)

func TestApplicationLaunchEnvironmentForwardsTinyDeskTMPDIR(t *testing.T) {
	t.Setenv("HOME", "/var/lib/decentralabs/lab-station/tiny-desk-home")
	t.Setenv("DISPLAY", ":10")
	t.Setenv("XAUTHORITY", "/var/lib/decentralabs/lab-station/tiny-desk-home/.Xauthority")
	t.Setenv("TMPDIR", "/var/lib/decentralabs/lab-station/tiny-desk-home/tmp")

	env := strings.Join(applicationLaunchEnvironment(), "\n")
	if !strings.Contains(env, "TMPDIR=/var/lib/decentralabs/lab-station/tiny-desk-home/tmp") {
		t.Fatalf("application environment omitted Tiny Desk TMPDIR: %q", env)
	}
}

func TestLoadApplicationProfileValidatesProtectedFileAndManagedStateDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app-profile.json")
	valid := `{"stateDir":"/var/lib/decentralabs/lab-station/data","application":{"id":"lab-app","command":"/opt/lab/apps/demo/run","args":["--safe"],"user":"labuser","closeTimeoutSeconds":15,"closeCoordinates":[394,395]}}`
	if err := os.WriteFile(path, []byte(valid), 0o644); err != nil {
		t.Fatal(err)
	}
	owner := uint32(os.Geteuid())
	profile, err := loadApplicationProfileOwnedBy(path, owner)
	if err != nil {
		t.Fatal(err)
	}
	if profile.Application.ID != "lab-app" || profile.Application.Command != "/opt/lab/apps/demo/run" || profile.StateDir != "/var/lib/decentralabs/lab-station/data" || len(profile.Application.CloseCoordinates) != 2 || profile.Application.CloseCoordinates[0] != 394 || profile.Application.CloseCoordinates[1] != 395 {
		t.Fatalf("loaded profile = %#v", profile)
	}

	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := loadApplicationProfileOwnedBy(path, owner); err == nil {
		t.Fatal("world-writable application profile was accepted")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"stateDir":"/tmp/elsewhere","application":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadApplicationProfileOwnedBy(path, owner); err == nil {
		t.Fatal("application profile outside the managed station state was accepted")
	}
}

func TestLoadApplicationProfilePreservesPrimaryWorkspaceCloseCoordinates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app-profile.json")
	profileJSON := `{"stateDir":"/var/lib/decentralabs/lab-station/data","application":{"user":"labuser","closeTimeoutSeconds":10},"applications":[{"id":"primary","command":"/opt/lab/apps/primary","closeCoordinates":[120,240]},{"id":"secondary","command":"/opt/lab/apps/secondary"}]}`
	if err := os.WriteFile(path, []byte(profileJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	profile, err := loadApplicationProfileOwnedBy(path, uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	if err := config.ValidateApplicationLaunches(profile.Applications); err != nil {
		t.Fatal(err)
	}
	if len(profile.Applications) != 2 || len(profile.Applications[0].CloseCoordinates) != 2 || profile.Applications[0].CloseCoordinates[1] != 240 || len(profile.Applications[1].CloseCoordinates) != 0 {
		t.Fatalf("workspace close coordinates = %#v", profile.Applications)
	}
}

func TestLoadApplicationProfileEnforcesRootOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app-profile.json")
	valid := `{"stateDir":"/var/lib/decentralabs/lab-station/data","application":{"id":"lab-app","command":"/opt/lab/apps/demo/run","user":"labuser","closeTimeoutSeconds":15}}`
	if err := os.WriteFile(path, []byte(valid), 0o644); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(path, 65534, -1); err != nil {
			t.Skipf("cannot create a non-root-owned profile fixture: %v", err)
		}
	}
	if _, err := loadApplicationProfile(path); err == nil {
		t.Fatal("profile not owned by root was accepted")
	}
}

func TestLoadApplicationProfileRejectsSymlinks(t *testing.T) {
	directory := t.TempDir()
	target := filepath.Join(directory, "target.json")
	if err := os.WriteFile(target, []byte(`{"stateDir":"/var/lib/decentralabs/lab-station/data"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(directory, "app-profile.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadApplicationProfile(link); err == nil {
		t.Fatal("symbolic link application profile was accepted")
	}
}

func TestSubmitQueuePersistsProtocolOneAndValidatedLeaseRequests(t *testing.T) {
	stateDir := t.TempDir()
	cfg := config.Defaults()
	cfg.StateDir = stateDir
	if err := submitQueue(cfg, []string{"--id", "status-1", "--command", "identity"}); err != nil {
		t.Fatal(err)
	}
	var legacy agent.Request
	readQueueSubmission(t, stateDir, "status-1", &legacy)
	if legacy.SchemaVersion != 1 || legacy.Command != "identity" || legacy.Context != nil {
		t.Fatalf("legacy queue request changed contract: %#v", legacy)
	}

	now := time.Now().UTC().Add(-time.Second)
	args := []string{
		"--id", "prepare-1", "--command", "prepare-session", "--schema-version", "2",
		"--kind", "reservation", "--lab-id", "lab-7", "--reservation-key", "reservation-19", "--lease-id", "lease-19",
		"--issued-at", now.Format(time.RFC3339Nano), "--execute-before", now.Add(4 * time.Minute).Format(time.RFC3339Nano),
		"--not-before", now.Format(time.RFC3339Nano), "--expires-at", now.Add(time.Hour).Format(time.RFC3339Nano),
	}
	if err := submitQueue(cfg, args); err != nil {
		t.Fatal(err)
	}
	var lifecycle agent.Request
	readQueueSubmission(t, stateDir, "prepare-1", &lifecycle)
	if lifecycle.SchemaVersion != 2 || lifecycle.Context == nil || lifecycle.Context.LeaseID != "lease-19" || lifecycle.Context.Generation != 0 || lifecycle.IssuedAt == "" || lifecycle.ExecuteBefore == "" {
		t.Fatalf("protocol 2 lease envelope was not persisted: %#v", lifecycle)
	}

	original, err := os.ReadFile(filepath.Join(stateDir, "commands", "inbox", "status-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := submitQueue(cfg, []string{"--id", "status-1", "--command", "power", "--", "--reboot"}); err == nil {
		t.Fatal("duplicate queue operation id replaced an existing request")
	}
	current, err := os.ReadFile(filepath.Join(stateDir, "commands", "inbox", "status-1.json"))
	if err != nil || string(current) != string(original) {
		t.Fatalf("duplicate queue operation changed existing payload: err=%v", err)
	}
}

func TestSubmitQueueRejectsInvalidProtocolAndLeaseInputs(t *testing.T) {
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	for _, args := range [][]string{
		{"--id", "bad/id", "--command", "identity"},
		{"--id", "unknown-schema", "--command", "identity", "--schema-version", "3"},
		{"--id", "mutating-v2", "--command", "power", "--schema-version", "2"},
		{"--id", "missing-lease", "--command", "prepare-session", "--schema-version", "2"},
	} {
		if err := submitQueue(cfg, args); err == nil {
			t.Errorf("submitQueue accepted invalid arguments %#v", args)
		}
	}
}

func readQueueSubmission(t *testing.T, stateDir, id string, target any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stateDir, "commands", "inbox", id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatal(err)
	}
}

func TestRunCLIHandlesUsageAndMalformedConfigurationWithoutExiting(t *testing.T) {
	code, stdout, stderr := runCLIWithOutput(t)
	if code != 2 || stdout != "" || !strings.Contains(stderr, "usage: labstationctl") {
		t.Fatalf("empty CLI invocation = code:%d stdout:%q stderr:%q", code, stdout, stderr)
	}

	invalidConfig := filepath.Join(t.TempDir(), "invalid.toml")
	if err := os.WriteFile(invalidConfig, []byte("[station\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LABSTATION_CONFIG", invalidConfig)
	code, stdout, stderr = runCLIWithOutput(t, "config-check")
	if code != 2 || stdout != "" || !strings.Contains(stderr, "unable to load station configuration") {
		t.Fatalf("malformed station config result = code:%d stdout:%q stderr:%q", code, stdout, stderr)
	}

	code, _, stderr = runCLIWithOutput(t, "app", "apply")
	if code != 2 || stderr == "" {
		t.Fatalf("app profile apply with malformed config = code:%d stderr:%q", code, stderr)
	}
}

func TestRunCLILoadsConfiguredStationForValidationAndHeartbeat(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "station.toml")
	if err := os.WriteFile(configPath, []byte(`[station]
name = "course-station"
profile = "hybrid"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LABSTATION_CONFIG", configPath)

	code, stdout, stderr := runCLIWithOutput(t, "config-check")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "station configuration valid") {
		t.Fatalf("configuration check result = code:%d stdout:%q stderr:%q", code, stdout, stderr)
	}

	code, stdout, stderr = runCLIWithOutput(t, "heartbeat")
	var status map[string]any
	if code != 0 || stderr != "" || json.Unmarshal([]byte(strings.TrimSpace(stdout)), &status) != nil || len(status) == 0 {
		t.Fatalf("heartbeat result = code:%d stdout:%q stderr:%q", code, stdout, stderr)
	}

	code, stdout, stderr = runCLIWithOutput(t, "identity")
	if code != 0 || stderr != "" || !json.Valid([]byte(strings.TrimSpace(stdout))) {
		t.Fatalf("operator identity result = code:%d stdout:%q stderr:%q", code, stdout, stderr)
	}
}

func TestRunCLIRejectsInvalidSetupQueueAndCameraCommands(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
	}{{
		name: "unknown setup option",
		args: []string{"setup", "--unknown-option"},
	}, {
		name: "invalid queue identifier",
		args: []string{"queue", "submit", "--id", "bad/id", "--command", "identity"},
	}, {
		name: "invalid camera identifier",
		args: []string{"camera", "configure-ip", "bad/id"},
	}} {
		t.Run(test.name, func(t *testing.T) {
			code, _, _ := runCLIWithOutput(t, test.args...)
			if code != 2 {
				t.Fatalf("runCLI(%q) exit = %d, want 2", test.args, code)
			}
		})
	}
}

func runCLIWithOutput(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	oldStdout, oldStderr := os.Stdout, os.Stderr
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderrReader, stderrWriter, err := os.Pipe()
	if err != nil {
		_ = stdoutReader.Close()
		_ = stdoutWriter.Close()
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = stdoutWriter, stderrWriter
	code := runCLI(args)
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()
	os.Stdout, os.Stderr = oldStdout, oldStderr
	stdout, stdoutErr := io.ReadAll(stdoutReader)
	stderr, stderrErr := io.ReadAll(stderrReader)
	_ = stdoutReader.Close()
	_ = stderrReader.Close()
	if stdoutErr != nil || stderrErr != nil {
		t.Fatalf("read captured CLI output: stdout=%v stderr=%v", stdoutErr, stderrErr)
	}
	return code, string(stdout), string(stderr)
}
