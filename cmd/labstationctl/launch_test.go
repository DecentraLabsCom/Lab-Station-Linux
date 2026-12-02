package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/decentralabs/lab-station-linux/internal/config"
)

func TestLaunchApplicationStartsValidatedMultiAppProfileWithRestrictedEnvironment(t *testing.T) {
	root := t.TempDir()
	firstOutput := filepath.Join(t.TempDir(), "first.out")
	secondOutput := filepath.Join(t.TempDir(), "second.out")
	writeLaunchFixture(t, root, "primary", "#!/bin/sh\nprintf '%s|%s|%s|%s|%s\\n' \"$HOME\" \"$DISPLAY\" \"$XAUTHORITY\" \"$TMPDIR\" \"$PATH\" > \"$1\"\nprintf '%s\\n' \"$2\" >> \"$1\"\n")
	writeLaunchFixture(t, root, "secondary", "#!/bin/sh\nprintf 'secondary:%s\\n' \"$1\" > \"$1\"\n")
	t.Setenv("HOME", "/tmp/station-home")
	t.Setenv("DISPLAY", ":19")
	t.Setenv("XAUTHORITY", "/tmp/station-home/.Xauthority")
	t.Setenv("TMPDIR", "/tmp/station-home/tmp")

	profile := applicationProfile{Applications: []config.ApplicationLaunch{
		{ID: "primary", Command: "/opt/lab/apps/primary/run", Args: []string{firstOutput, "--primary-arg"}},
		{ID: "secondary", Command: "/opt/lab/apps/secondary/run", Args: []string{secondOutput}},
	}}
	if err := launchApplicationAt(profile, root); err != nil {
		t.Fatalf("launchApplicationAt() failed: %v", err)
	}

	first, err := os.ReadFile(firstOutput)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(first), "/tmp/station-home|:19|/tmp/station-home/.Xauthority|/tmp/station-home/tmp|/usr/bin:/bin") || !strings.Contains(string(first), "--primary-arg") {
		t.Fatalf("primary app environment and arguments = %q", first)
	}
	second, err := os.ReadFile(secondOutput)
	if err != nil || !strings.Contains(string(second), "secondary:") {
		t.Fatalf("secondary app output = %q, %v", second, err)
	}
}

func TestLaunchApplicationSupportsLegacyProfileAndRejectsUnsafeTargets(t *testing.T) {
	root := t.TempDir()
	output := filepath.Join(t.TempDir(), "legacy.out")
	writeLaunchFixture(t, root, "legacy", "#!/bin/sh\nprintf '%s\\n' \"$1\" > \"$1\"\n")
	writeLaunchFixture(t, root, "sh", "#!/bin/sh\nexit 0\n")
	legacy := applicationProfile{Application: config.Application{Command: "/opt/lab/apps/legacy/run", Args: []string{output}}}
	if err := launchApplicationAt(legacy, root); err != nil {
		t.Fatalf("legacy application profile failed: %v", err)
	}
	if _, err := os.Stat(output); err != nil {
		t.Fatalf("legacy app did not run: %v", err)
	}

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "run"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "run"), filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	for name, profile := range map[string]applicationProfile{
		"empty legacy command":             {},
		"legacy invalid close coordinates": {Application: config.Application{Command: "/opt/lab/apps/legacy/run", CloseCoordinates: []int{2}}},
		"command outside catalog":          {Application: config.Application{Command: "/opt/lab/apps-evil/run"}},
		"symlink escapes catalog":          {Application: config.Application{Command: "/opt/lab/apps/escape"}},
		"shell launcher":                   {Application: config.Application{Command: "/opt/lab/apps/sh"}},
		"missing executable":               {Application: config.Application{Command: "/opt/lab/apps/missing/run"}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := launchApplicationAt(profile, root); err == nil {
				t.Fatal("unsafe application launch configuration was accepted")
			}
		})
	}
	if err := launchApplicationAt(legacy, filepath.Join(t.TempDir(), "missing-root")); err == nil || !strings.Contains(err.Error(), "catalog is unavailable") {
		t.Fatalf("missing application catalog error = %v", err)
	}
}

func TestLaunchApplicationRejectsInvalidMultiAppEnvelopeBeforeStartingAnything(t *testing.T) {
	root := t.TempDir()
	writeLaunchFixture(t, root, "app", "#!/bin/sh\ntouch \"$1\"\n")
	marker := filepath.Join(t.TempDir(), "started")
	profile := applicationProfile{Applications: []config.ApplicationLaunch{
		{ID: "duplicate", Command: "/opt/lab/apps/app/run", Args: []string{marker}},
		{ID: "duplicate", Command: "/opt/lab/apps/app/run", Args: []string{marker}},
	}}
	if err := launchApplicationAt(profile, root); err == nil {
		t.Fatal("duplicate application IDs were accepted")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("invalid profile started an application: %v", err)
	}

	profile.Applications[1].ID = "second"
	profile.Applications[1].Args = []string{"bad;argument"}
	if err := launchApplicationAt(profile, root); err == nil {
		t.Fatal("shell-like application argument was accepted")
	}
}

func TestLaunchApplicationStopsStartedProcessGroupsWhenLaterExecutableFails(t *testing.T) {
	root := t.TempDir()
	writeLaunchFixture(t, root, "first", "#!/bin/sh\nexec sleep 30\n")
	second := filepath.Join(root, "second", "run")
	if err := os.MkdirAll(filepath.Dir(second), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, []byte("#!/missing/interpreter\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	profile := applicationProfile{Application: config.Application{CloseTimeoutSeconds: 1}, Applications: []config.ApplicationLaunch{
		{ID: "first", Command: "/opt/lab/apps/first/run"},
		{ID: "second", Command: "/opt/lab/apps/second/run"},
	}}
	started := time.Now()
	err := launchApplicationAt(profile, root)
	if err == nil {
		t.Fatal("launch unexpectedly succeeded with an unavailable executable interpreter")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("failed multi-app launch left its first process running too long: %s", elapsed)
	}
}

func TestApplicationProcessGroupHelpersHandleTimeoutsAndInvalidPIDs(t *testing.T) {
	for _, seconds := range []int{-1, 0, 11} {
		if got := applicationCloseTimeout(seconds); got != 10*time.Second {
			t.Errorf("applicationCloseTimeout(%d) = %s", seconds, got)
		}
	}
	if got := applicationCloseTimeout(4); got != 4*time.Second {
		t.Fatalf("bounded application close timeout = %s", got)
	}
	if processGroupExists(0) || processGroupExists(-1) {
		t.Fatal("invalid process group ID was reported as running")
	}
	terminateProcessGroup(0, time.Millisecond)
	terminateProcessGroup(-1, time.Millisecond)
	closeApplicationProcessGroups(nil, time.Millisecond, nil)
	waitForProcessGroups([]int{0, -1}, time.Now().Add(time.Second))

	child := exec.Command("sh", "-c", "sleep 10")
	child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	closeApplicationProcessGroups([]int{child.Process.Pid}, 200*time.Millisecond, nil)
	_ = child.Wait()
	if processGroupExists(child.Process.Pid) {
		t.Fatal("application process group survived its bounded close window")
	}
}

func TestLoadUsesDefaultsOnlyWhenConfigIsMissing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.toml")
	cfg, err := load(missing)
	if err != nil || cfg.Profile != "dedicated" || cfg.Name == "" {
		t.Fatalf("missing config fallback = %#v, %v", cfg, err)
	}
	malformed := filepath.Join(t.TempDir(), "invalid.toml")
	if err := os.WriteFile(malformed, []byte("[station\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := load(malformed); err == nil {
		t.Fatal("malformed existing config silently fell back to defaults")
	}
}

func TestLaunchApplicationWrapperAndUsageRemainActionable(t *testing.T) {
	if err := launchApplication(applicationProfile{}); err == nil || !strings.Contains(err.Error(), "no application is configured") {
		t.Fatalf("empty application launch error = %v", err)
	}
	oldStderr := os.Stderr
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = writer
	usage()
	_ = writer.Close()
	os.Stderr = oldStderr
	output, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil || !strings.Contains(string(output), "labstationctl <status-json|identity|heartbeat") {
		t.Fatalf("CLI usage = %q, %v", output, err)
	}
}

func writeLaunchFixture(t *testing.T, root, name, script string) {
	t.Helper()
	path := filepath.Join(root, name, "run")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}
