package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/decentralabs/lab-station-linux/internal/config"
)

func decodeResult(t *testing.T, raw []byte) Result {
	t.Helper()
	var result Result
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatalf("invalid dispatcher JSON %q: %v", raw, err)
	}
	return result
}

func runServeDispatcher(t *testing.T, configPath string) ([]byte, error) {
	t.Helper()
	directory := t.TempDir()
	inputPath := filepath.Join(directory, "stdin.json")
	outputPath := filepath.Join(directory, "stdout.json")
	request := `{"schemaVersion":1,"id":"serve-1","operation":"execute","command":"identity","args":[]}`
	if err := os.WriteFile(inputPath, []byte(request), 0o600); err != nil {
		t.Fatal(err)
	}
	input, err := os.Open(inputPath)
	if err != nil {
		t.Fatal(err)
	}
	output, err := os.Create(outputPath)
	if err != nil {
		_ = input.Close()
		t.Fatal(err)
	}
	previousInput, previousOutput := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = input, output
	t.Setenv("LABSTATION_CONFIG", configPath)
	dispatchErr := ServeDispatcher()
	os.Stdin, os.Stdout = previousInput, previousOutput
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	return raw, dispatchErr
}

func TestServeDispatcherUsesConfiguredAndFallbackConfigSafely(t *testing.T) {
	missingPath := filepath.Join(t.TempDir(), "missing.toml")
	if cfg, err := loadConfigWithFallback(missingPath); err != nil || cfg.Profile != "dedicated" || cfg.Name == "" {
		t.Fatalf("missing config did not use safe defaults: %#v, %v", cfg, err)
	}
	invalidPath := filepath.Join(t.TempDir(), "invalid.toml")
	if err := os.WriteFile(invalidPath, []byte("profile = [broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := loadConfigWithFallback(invalidPath); err == nil || cfg.Profile != "dedicated" {
		t.Fatalf("invalid config did not fail closed: %#v, %v", cfg, err)
	}

	for _, testCase := range []struct {
		name        string
		config      string
		wantHost    string
		wantFailure bool
	}{
		{name: "missing config fallback", config: missingPath},
		{name: "configured profile", config: func() string {
			path := filepath.Join(t.TempDir(), "station.toml")
			if err := os.WriteFile(path, []byte("[station]\nname = \"dispatcher-test-host\"\nprofile = \"hybrid\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}(), wantHost: "dispatcher-test-host"},
		{name: "invalid config", config: func() string {
			path := filepath.Join(t.TempDir(), "invalid.toml")
			if err := os.WriteFile(path, []byte("profile = [broken\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}(), wantFailure: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			raw, err := runServeDispatcher(t, testCase.config)
			if testCase.wantFailure {
				if err == nil {
					t.Fatal("dispatcher started with an invalid existing config")
				}
				return
			}
			if err != nil {
				t.Fatalf("ServeDispatcher(): %v", err)
			}
			result := decodeResult(t, raw)
			if result.ExitCode != 0 {
				t.Fatalf("identity request failed: %#v", result)
			}
			var identity map[string]any
			if err := json.Unmarshal([]byte(result.Stdout), &identity); err != nil {
				t.Fatal(err)
			}
			if testCase.wantHost != "" && identity["host"] != testCase.wantHost {
				t.Fatalf("dispatcher used host %v, want %q", identity["host"], testCase.wantHost)
			}
		})
	}
}

func TestDispatchRejectsMalformedUnknownAndMultiObjectRequests(t *testing.T) {
	a := New(config.Defaults())
	cases := []struct {
		name  string
		input string
		code  string
	}{
		{"malformed JSON", "{not-json", "STATION_COMMAND_REJECTED"},
		{"unknown field", `{"schemaVersion":1,"operation":"execute","command":"status-json","args":[],"shell":"id"}`, "STATION_COMMAND_REJECTED"},
		{"multiple objects", `{"schemaVersion":1,"operation":"execute","command":"identity","args":[]}{}`, "STATION_COMMAND_REJECTED"},
		{"unsupported protocol", `{"schemaVersion":3,"id":"unsupported-1","operation":"execute","command":"identity","args":[]}`, "STATION_COMMAND_REJECTED"},
		{"unknown operation", `{"schemaVersion":1,"operation":"shell","command":"id","args":[]}`, "STATION_COMMAND_REJECTED"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			if err := Dispatch(strings.NewReader(test.input), &output, a); err != nil {
				t.Fatal(err)
			}
			result := decodeResult(t, output.Bytes())
			if result.ExitCode != 2 || result.Metadata["code"] != test.code {
				t.Fatalf("request was not rejected: %#v", result)
			}
		})
	}
}

func TestJSONValidationAndResultWritingCoverBoundaryFailures(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  string
		bad  bool
	}{
		{name: "nested objects and arrays", raw: `{"items":[{"id":1},{"id":2}]}`},
		{name: "duplicate nested key", raw: `{"items":[{"id":1,"id":2}]}`, bad: true},
		{name: "trailing second value", raw: `{} {}`, bad: true},
		{name: "malformed object", raw: `{"items":[}`, bad: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := RejectDuplicateJSONKeys([]byte(test.raw))
			if test.bad && err == nil {
				t.Fatal("invalid JSON input was accepted")
			}
			if !test.bad && err != nil {
				t.Fatalf("valid JSON input was rejected: %v", err)
			}
		})
	}

	var output bytes.Buffer
	if err := writeJSONResult(&output, Result{ID: "large-result", Command: "identity", Stdout: strings.Repeat("x", maxDispatcherResponseBytes)}); err != nil {
		t.Fatalf("bounded result serialization: %v", err)
	}
	bounded := decodeResult(t, output.Bytes())
	if bounded.ExitCode != 2 || bounded.Metadata["code"] != "STATION_OUTPUT_LIMIT" {
		t.Fatalf("oversized result was not replaced with the output-limit envelope: %#v", bounded)
	}

	writerErr := errors.New("client disconnected")
	if err := writeJSONResult(failingResultWriter{err: writerErr}, Result{ID: "result-1"}); !errors.Is(err, writerErr) {
		t.Fatalf("result writer error = %v, want client disconnect", err)
	}
}

type failingResultWriter struct{ err error }

func (w failingResultWriter) Write([]byte) (int, error) { return 0, w.err }

func TestDispatchRunsIdentityAndReturnsOneContractEnvelope(t *testing.T) {
	cfg := config.Defaults()
	cfg.Name = "station-dispatch-test"
	cfg.StateDir = t.TempDir()
	runtime := &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}
	a := &Agent{Config: cfg, Runtime: runtime}
	request := `{"schemaVersion":1,"id":"request-9","operation":"execute","command":"identity","args":[]}`
	var output bytes.Buffer
	if err := Dispatch(strings.NewReader(request), &output, a); err != nil {
		t.Fatal(err)
	}
	result := decodeResult(t, output.Bytes())
	if result.ID != "request-9" || result.ExitCode != 0 || result.Command != "identity" {
		t.Fatalf("unexpected dispatcher result: %#v", result)
	}
	var identity map[string]any
	if err := json.Unmarshal([]byte(result.Stdout), &identity); err != nil {
		t.Fatal(err)
	}
	if identity["contractVersion"] != "3.0.0" || identity["host"] != cfg.Name || identity["platform"].(map[string]any)["os"] != "linux" {
		t.Fatalf("identity contract is incomplete: %#v", identity)
	}
}

func TestDispatchSecretSetIsAllowlistedAndDoesNotReturnSecret(t *testing.T) {
	cfg := config.Defaults()
	cfg.StateDir = t.TempDir()
	calls := 0
	const secret = "0123456789abcdef0123456789abcdef"
	a := &Agent{Config: cfg, Runtime: &fakeRuntime{supervisor: fakeSupervisor{name: "systemd"}, sessionsOK: true}}
	a.runHelper = func(_ context.Context, raw []byte) error {
		calls++
		var helperRequest map[string]any
		if err := json.Unmarshal(raw, &helperRequest); err != nil {
			return err
		}
		if helperRequest["operation"] != "secret-set" || helperRequest["secretValue"] != secret {
			t.Fatalf("wrong helper request: %#v", helperRequest)
		}
		return nil
	}
	input, _ := json.Marshal(map[string]any{"schemaVersion": 1, "id": "secret-1", "operation": "secret.set", "secretId": "fmu-internal-token", "secretValue": secret})
	var output bytes.Buffer
	if err := Dispatch(bytes.NewReader(input), &output, a); err != nil {
		t.Fatal(err)
	}
	result := decodeResult(t, output.Bytes())
	if result.ExitCode != 0 || calls != 1 || strings.Contains(output.String(), secret) {
		t.Fatalf("secret result leaked or was not provisioned: result=%#v output=%s", result, output.String())
	}
	if strings.Contains(result.Message, secret) || strings.Contains(result.Stdout, secret) || strings.Contains(result.Stderr, secret) {
		t.Fatal("secret appeared in dispatcher result")
	}
}

func TestDispatchRejectsSecretReuseAndInvalidPayloadWithoutCallingHelper(t *testing.T) {
	a := New(config.Defaults())
	calls := 0
	a.runHelper = func(context.Context, []byte) error { calls++; return nil }
	for _, request := range []string{
		`{"schemaVersion":1,"operation":"secret.set","secretId":"root-password","secretValue":"0123456789abcdef0123456789abcdef"}`,
		`{"schemaVersion":1,"operation":"secret.set","secretId":"fmu-internal-token","secretValue":"short"}`,
		`{"schemaVersion":1,"operation":"secret.clear","secretId":"root-password"}`,
	} {
		var output bytes.Buffer
		if err := Dispatch(strings.NewReader(request), &output, a); err != nil {
			t.Fatal(err)
		}
		if decodeResult(t, output.Bytes()).ExitCode != 2 {
			t.Errorf("invalid secret operation was accepted: %s", request)
		}
	}
	if calls != 0 {
		t.Fatalf("invalid secret requests reached the helper %d times", calls)
	}
}

func TestDispatchSecretHelperFailureReturnsGenericError(t *testing.T) {
	a := New(config.Defaults())
	const secret = "0123456789abcdef0123456789abcdef"
	a.runHelper = func(context.Context, []byte) error { return errors.New(secret) }
	request := `{"schemaVersion":1,"id":"secret-failure-1","operation":"secret.set","secretId":"fmu-internal-token","secretValue":"` + secret + `"}`
	var output bytes.Buffer
	if err := Dispatch(strings.NewReader(request), &output, a); err != nil {
		t.Fatal(err)
	}
	result := decodeResult(t, output.Bytes())
	if result.ExitCode != 2 || strings.Contains(output.String(), secret) || !strings.Contains(result.Stderr, "secret provisioning failed") {
		t.Fatalf("helper error exposed a secret: %#v", result)
	}
}

func TestDispatchRejectsInputLargerThanProtocolLimit(t *testing.T) {
	a := New(config.Defaults())
	request := `{"schemaVersion":1,"operation":"execute","command":"identity","args":[],"x":"` + strings.Repeat("x", 70*1024) + `"}`
	var output bytes.Buffer
	if err := Dispatch(strings.NewReader(request), &output, a); err != nil {
		t.Fatal(err)
	}
	result := decodeResult(t, output.Bytes())
	if result.ExitCode != 2 {
		t.Fatalf("oversized request was accepted: %#v", result)
	}
}
