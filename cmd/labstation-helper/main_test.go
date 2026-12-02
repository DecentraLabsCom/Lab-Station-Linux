package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDecodeRequestAcceptsOneBoundedStrictObject(t *testing.T) {
	got, err := decodeRequest(strings.NewReader(`{"operation":"service-action","unit":"decentralabs-labstation.service","action":"restart"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Operation != "service-action" || got.Unit != "decentralabs-labstation.service" || got.Action != "restart" {
		t.Fatalf("decoded request = %#v", got)
	}
}

func TestInternalCleanupRejectsUnlistedOperations(t *testing.T) {
	if _, _, _, err := internalCleanupIdentity("--internal-clean-anything"); err == nil {
		t.Fatal("internal cleanup accepted an unlisted operation")
	}
}

func TestAuthorizeCallerIdentitySeparatesSudoAndServiceRoles(t *testing.T) {
	lookup := func(id string) (*user.User, error) {
		switch id {
		case "1001":
			return &user.User{Username: "labuser"}, nil
		case "1002":
			return &user.User{Username: "labstationd"}, nil
		case "0":
			return &user.User{Username: "root"}, nil
		default:
			return nil, errors.New("unknown uid")
		}
	}
	for _, test := range []struct {
		name      string
		effective int
		caller    int
		sudoUID   string
		operation string
		wantError bool
	}{
		{name: "non-root process", effective: 1002, caller: 1002, operation: "secret-status", wantError: true},
		{name: "root direct call", effective: 0, caller: 0, operation: "secret-status"},
		{name: "missing sudo caller", effective: 0, caller: 1002, operation: "secret-status", wantError: true},
		{name: "invalid sudo identity", effective: 0, caller: 0, sudoUID: "9999", operation: "secret-status", wantError: true},
		{name: "labuser can check reservation only", effective: 0, caller: 0, sudoUID: "1001", operation: "lease-admission"},
		{name: "labuser cannot mutate secret", effective: 0, caller: 0, sudoUID: "1001", operation: "secret-status", wantError: true},
		{name: "daemon can control helper", effective: 0, caller: 0, sudoUID: "1002", operation: "secret-status"},
		{name: "unknown operation denied", effective: 0, caller: 0, sudoUID: "1002", operation: "shell", wantError: true},
		{name: "root sudo caller", effective: 0, caller: 0, sudoUID: "0", operation: "power-reboot"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := authorizeCallerIdentity(test.effective, test.caller, test.sudoUID, test.operation, lookup)
			if (err != nil) != test.wantError {
				t.Fatalf("authorization error = %v, wantError=%t", err, test.wantError)
			}
		})
	}

	t.Setenv("SUDO_UID", "")
	err := authorizeCaller("secret-status")
	if os.Geteuid() == 0 && err != nil {
		t.Fatalf("root caller was rejected: %v", err)
	}
	if os.Geteuid() != 0 && err == nil {
		t.Fatal("non-root helper process was accepted")
	}
}

func TestManagedCleanupIdentityAndExecutionUseOnlyResolvedOwner(t *testing.T) {
	oldLookup := lookupManagedCleanupUser
	oldCleanTinyDesk, oldCleanFMU := cleanTinyDeskData, cleanFMUData
	oldUID, oldGID := cleanupEffectiveUID, cleanupEffectiveGID
	t.Cleanup(func() {
		lookupManagedCleanupUser = oldLookup
		cleanTinyDeskData, cleanFMUData = oldCleanTinyDesk, oldCleanFMU
		cleanupEffectiveUID, cleanupEffectiveGID = oldUID, oldGID
	})
	lookupManagedCleanupUser = func(username string) (*user.User, error) {
		return &user.User{Username: username, Uid: "1234", Gid: "2345"}, nil
	}
	cleanupEffectiveUID = func() int { return 1234 }
	cleanupEffectiveGID = func() int { return 2345 }
	var cleanedTinyDesk, cleanedFMU int
	cleanTinyDeskData = func() error { cleanedTinyDesk++; return nil }
	cleanFMUData = func(context.Context) error { cleanedFMU++; return nil }

	for _, operation := range []string{internalTinyDeskCleanup, internalFMUCleanup} {
		if err := executeInternalCleanup(operation); err != nil {
			t.Fatalf("managed cleanup %s failed: %v", operation, err)
		}
	}
	if cleanedTinyDesk != 1 || cleanedFMU != 1 {
		t.Fatalf("cleanup dispatch counts = tiny-desk:%d FMU:%d", cleanedTinyDesk, cleanedFMU)
	}

	cleanupEffectiveUID = func() int { return 9999 }
	if err := executeInternalCleanup(internalTinyDeskCleanup); err == nil || !strings.Contains(err.Error(), "workspace owner") {
		t.Fatalf("wrong workspace owner was not rejected: %v", err)
	}
	if cleanedTinyDesk != 1 {
		t.Fatal("cleanup ran after the workspace owner check failed")
	}
	lookupManagedCleanupUser = func(username string) (*user.User, error) {
		return &user.User{Username: username, Uid: "bad", Gid: "2345"}, nil
	}
	if _, _, _, err := internalCleanupIdentity(internalFMUCleanup); err == nil {
		t.Fatal("malformed managed account identifiers were accepted")
	}
}

func TestManagedCleanupCommandBindsExpectedAccountAndOperation(t *testing.T) {
	oldLookup := lookupManagedCleanupUser
	t.Cleanup(func() { lookupManagedCleanupUser = oldLookup })
	lookupManagedCleanupUser = func(username string) (*user.User, error) {
		return &user.User{Username: username, Uid: "2345", Gid: "3456"}, nil
	}
	command, err := managedCleanupCommand(context.Background(), "labuser", internalTinyDeskCleanup)
	if err != nil {
		t.Fatal(err)
	}
	credentials := command.SysProcAttr.Credential
	if command.Args[len(command.Args)-1] != internalTinyDeskCleanup || credentials == nil || credentials.Uid != 2345 || credentials.Gid != 3456 {
		t.Fatalf("managed cleanup command = %#v, credentials = %#v", command.Args, credentials)
	}
	if _, err := managedCleanupCommand(context.Background(), "labstationd", internalTinyDeskCleanup); err == nil {
		t.Fatal("cleanup launcher accepted a caller other than the account owner")
	}
	if _, err := managedCleanupCommand(context.Background(), "labuser", "--internal-clean-unknown"); err == nil {
		t.Fatal("cleanup launcher accepted an unlisted operation")
	}
}

func TestManagedCleanupLauncherChecksPrivilegeAndRunsOwnerScopedCommand(t *testing.T) {
	oldLookup, oldRequireRoot, oldStart := lookupManagedCleanupUser, requireManagedCleanupRoot, startManagedCleanupProcess
	t.Cleanup(func() {
		lookupManagedCleanupUser, requireManagedCleanupRoot, startManagedCleanupProcess = oldLookup, oldRequireRoot, oldStart
	})
	lookupManagedCleanupUser = func(username string) (*user.User, error) {
		return &user.User{Username: username, Uid: "2345", Gid: "3456"}, nil
	}
	var launched *exec.Cmd
	startManagedCleanupProcess = func(command *exec.Cmd) error {
		launched = command
		return nil
	}
	requireManagedCleanupRoot = func() bool { return false }
	if err := runManagedCleanup(context.Background(), "labstation-fmu", internalFMUCleanup); err == nil || !strings.Contains(err.Error(), "must run as root") {
		t.Fatalf("unprivileged cleanup launch error = %v", err)
	}
	if launched != nil {
		t.Fatal("cleanup command ran before the root authorization check")
	}

	requireManagedCleanupRoot = func() bool { return true }
	if err := runManagedCleanup(context.Background(), "labstation-fmu", internalFMUCleanup); err != nil {
		t.Fatal(err)
	}
	if launched == nil || launched.Args[len(launched.Args)-1] != internalFMUCleanup ||
		launched.SysProcAttr.Credential == nil || launched.SysProcAttr.Credential.Uid != 2345 || launched.SysProcAttr.Credential.Gid != 3456 {
		t.Fatalf("cleanup command was not bound to the workspace account: %#v", launched)
	}
	if err := runManagedCleanup(context.Background(), "labuser", internalFMUCleanup); err == nil {
		t.Fatal("cleanup launcher accepted a username that does not own the cleanup operation")
	}
}

func TestFMUTemporaryStateWrapperUsesManagedRootAndParents(t *testing.T) {
	oldRoot, oldParents := fmuTemporaryDataRoot, fmuTemporaryManagedParents
	t.Cleanup(func() { fmuTemporaryDataRoot, fmuTemporaryManagedParents = oldRoot, oldParents })
	base := t.TempDir()
	fmuTemporaryManagedParents = []string{base}
	fmuTemporaryDataRoot = filepath.Join(base, "fmu-data")
	temporary := filepath.Join(fmuTemporaryDataRoot, ".tmp", "request")
	if err := os.MkdirAll(temporary, 0700); err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(temporary, "frame.bin")
	if err := os.WriteFile(scratch, []byte("discard"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cleanFMUTemporaryState(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scratch); !os.IsNotExist(err) {
		t.Fatalf("FMU temporary state remains: %v", err)
	}
}

func TestSecretWriteFailuresNeverLeavePartialTemporaryCredentials(t *testing.T) {
	root := t.TempDir()
	parentFile := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(parentFile, []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeSecretFile(filepath.Join(parentFile, "secrets"), "fixture-secret-value-over-32-characters"); err == nil {
		t.Fatal("secret write accepted a non-directory parent")
	}

	temporaryConflict := filepath.Join(root, "temporary-conflict")
	if err := os.MkdirAll(temporaryConflict, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(temporaryConflict, "fmu-internal-token.env.new"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeSecretFile(temporaryConflict, "fixture-secret-value-over-32-characters"); err == nil {
		t.Fatal("secret write replaced an occupied temporary path")
	}

	targetConflict := filepath.Join(root, "target-conflict")
	if err := os.MkdirAll(targetConflict, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(targetConflict, "fmu-internal-token.env")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeSecretFile(targetConflict, "fixture-secret-value-over-32-characters"); err == nil {
		t.Fatal("secret write replaced a non-file destination")
	}
	if _, err := os.Stat(target + ".new"); !os.IsNotExist(err) {
		t.Fatalf("failed atomic replacement left a plaintext staging file: %v", err)
	}
}

func TestLeaseAdmissionRequestFailsClosedWithoutAnActiveReservation(t *testing.T) {
	response, err := executeRequest(request{Operation: "lease-admission", StateDir: t.TempDir()})
	if err == nil || response != nil || err.Error() != "no active reservation permits application access" {
		t.Fatalf("lease admission result = %q, %v", response, err)
	}
}

func TestHelperOperationBudgetsCoverInteractiveCleanupPowerAndDefaultWork(t *testing.T) {
	for operation, want := range map[string]time.Duration{
		"terminate-session":     25 * time.Second,
		"confirm-local-session": 2 * time.Minute,
		"service-action":        90 * time.Second,
		"fmu-clean-temp":        90 * time.Second,
		"tiny-desk-clean":       90 * time.Second,
		"secret-set":            90 * time.Second,
		"secret-clear":          90 * time.Second,
		"power-shutdown":        30 * time.Second,
		"power-hibernate":       30 * time.Second,
		"power-reboot":          30 * time.Second,
		"identity":              15 * time.Second,
	} {
		if got := helperOperationBudget(operation); got != want {
			t.Errorf("helperOperationBudget(%q) = %s, want %s", operation, got, want)
		}
	}
}

func TestOpenRCServiceActionUsesTheAllowlistedServiceNameAndVerb(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "openrc")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(root, "rc-service.log")
	rcService := filepath.Join(root, "rc-service")
	writeExecutable(t, rcService, "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$TEST_RC_SERVICE_LOG\"\n")
	oldMarker, oldCommand := openRCMarker, rcServiceBinary
	openRCMarker, rcServiceBinary = marker, rcService
	t.Cleanup(func() { openRCMarker, rcServiceBinary = oldMarker, oldCommand })
	t.Setenv("TEST_RC_SERVICE_LOG", log)
	if err := executeWithContext(context.Background(), request{Operation: "service-action", Unit: "decentralabs-labstation-fmu.service", Action: "restart"}); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(log)
	if err != nil || string(args) != "decentralabs-labstation-fmu restart\n" {
		t.Fatalf("OpenRC action = %q, error = %v", args, err)
	}
}

func TestOpenRCFMUServiceTransitionsChooseStartRestartAndStopSafely(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "openrc")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(root, "rc-service.log")
	rcService := filepath.Join(root, "rc-service")
	writeExecutable(t, rcService, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TEST_RC_SERVICE_LOG\"\nif [ \"$2\" = status ]; then exit \"${TEST_OPENRC_ACTIVE:-1}\"; fi\n")
	oldMarker, oldCommand := openRCMarker, rcServiceBinary
	openRCMarker, rcServiceBinary = marker, rcService
	t.Cleanup(func() { openRCMarker, rcServiceBinary = oldMarker, oldCommand })
	t.Setenv("TEST_RC_SERVICE_LOG", log)
	t.Setenv("TEST_OPENRC_ACTIVE", "0")
	if err := startOrRestartFMU(context.Background()); err != nil {
		t.Fatalf("restart active OpenRC service: %v", err)
	}
	if err := stopFMU(context.Background()); err != nil {
		t.Fatalf("stop active OpenRC service: %v", err)
	}
	t.Setenv("TEST_OPENRC_ACTIVE", "1")
	if err := startOrRestartFMU(context.Background()); err != nil {
		t.Fatalf("start inactive OpenRC service: %v", err)
	}
	if err := stopFMU(context.Background()); err != nil {
		t.Fatalf("leave inactive OpenRC service stopped: %v", err)
	}
	commands, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := "decentralabs-labstation-fmu status\ndecentralabs-labstation-fmu restart\n" +
		"decentralabs-labstation-fmu status\ndecentralabs-labstation-fmu stop\n" +
		"decentralabs-labstation-fmu status\ndecentralabs-labstation-fmu start\n" +
		"decentralabs-labstation-fmu status\n"
	if string(commands) != want {
		t.Fatalf("OpenRC FMU service transitions = %q", commands)
	}
}

func TestApprovedCommandRunnerSkipsRelativeMissingAndNonExecutableCandidates(t *testing.T) {
	root := t.TempDir()
	plain := filepath.Join(root, "plain")
	if err := os.WriteFile(plain, []byte("not executable"), 0600); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "directory")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	err := runApprovedCommand(context.Background(), []string{"", "relative-command", filepath.Join(root, "missing"), directory, plain}, "unused")
	if err == nil || !strings.Contains(err.Error(), "approved host command is unavailable") {
		t.Fatalf("unsafe command candidates error = %v", err)
	}
}

func TestSessionScopeAndCloseTimeoutParsersRejectUnsafeValues(t *testing.T) {
	for _, value := range []string{"", "scope", "../session.scope", "session/one.scope", "session\\one.scope", "session\nname.scope"} {
		if validSessionScope(value) {
			t.Errorf("validSessionScope(%q) accepted unsafe scope", value)
		}
	}
	for _, value := range []string{"session-1.scope", "user.slice-session.scope"} {
		if !validSessionScope(value) {
			t.Errorf("validSessionScope(%q) rejected a valid scope", value)
		}
	}
	for _, seconds := range []int{-1, 0, 11} {
		if got := effectiveCloseTimeout(seconds); got != maxTinyDeskCloseTimeout {
			t.Errorf("effectiveCloseTimeout(%d) = %s", seconds, got)
		}
	}
	if got := effectiveCloseTimeout(4); got != 4*time.Second {
		t.Fatalf("effectiveCloseTimeout(4) = %s", got)
	}
}

func TestTemporaryFMUCleanupValidatesParentsAndPreservesPersistentAssets(t *testing.T) {
	root := filepath.Join(t.TempDir(), "managed")
	data := filepath.Join(root, "fmu-data")
	parents := []string{root}
	if err := os.MkdirAll(filepath.Join(data, ".tmp", "request-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	persistent := filepath.Join(data, "BouncingBall.fmu")
	if err := os.WriteFile(persistent, []byte("persistent model"), 0o600); err != nil {
		t.Fatal(err)
	}
	transient := filepath.Join(data, ".tmp", "request-1", "scratch.bin")
	if err := os.WriteFile(transient, []byte("scratch"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanFMUTemporaryStateAt(context.Background(), parents, data); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(transient); !os.IsNotExist(err) {
		t.Fatalf("temporary FMU data remains: %v", err)
	}
	if contents, err := os.ReadFile(persistent); err != nil || string(contents) != "persistent model" {
		t.Fatalf("persistent FMU asset changed: %q, %v", contents, err)
	}

	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(root, "linked-parent")
	if err := os.Symlink(outside, linked); err != nil {
		t.Fatal(err)
	}
	if err := cleanFMUTemporaryStateAt(context.Background(), []string{linked}, data); err == nil {
		t.Fatal("cleanup followed a symlinked managed parent")
	}
	if err := cleanFMUTemporaryStateAt(context.Background(), []string{filepath.Join(root, "missing")}, data); err != nil {
		t.Fatalf("missing managed root should be an empty cleanup: %v", err)
	}
}

func TestFMUServiceTransitionsAndSecretLifecycleUseScopedPaths(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, "systemctl")
	log := filepath.Join(root, "systemctl.log")
	writeExecutable(t, bin, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TEST_SYSTEMCTL_LOG\"\nif [ \"$1\" = is-active ]; then exit \"${TEST_FMU_ACTIVE:-1}\"; fi\n")
	oldSystemctl, oldSecrets, oldOpenRC := systemctlBinary, secretDirectory, openRCMarker
	t.Cleanup(func() { systemctlBinary, secretDirectory, openRCMarker = oldSystemctl, oldSecrets, oldOpenRC })
	systemctlBinary = bin
	secretDirectory = filepath.Join(root, "secrets")
	openRCMarker = filepath.Join(root, "no-openrc")
	t.Setenv("TEST_SYSTEMCTL_LOG", log)
	t.Setenv("TEST_FMU_ACTIVE", "1")
	secret := "camera-independent-fmu-secret-with-adequate-length"
	if err := writeSecret(context.Background(), secret); err != nil {
		t.Fatalf("store FMU secret and start service: %v", err)
	}
	secretPath := filepath.Join(secretDirectory, "fmu-internal-token.env")
	if contents, err := os.ReadFile(secretPath); err != nil || strings.Contains(string(contents), secret) {
		t.Fatalf("secret was missing or persisted as plaintext: %q, %v", contents, err)
	}

	t.Setenv("TEST_FMU_ACTIVE", "0")
	if err := startOrRestartFMU(context.Background()); err != nil {
		t.Fatalf("restart active FMU service: %v", err)
	}
	if err := stopFMU(context.Background()); err != nil {
		t.Fatalf("stop active FMU service: %v", err)
	}
	t.Setenv("TEST_FMU_ACTIVE", "1")
	if err := stopFMU(context.Background()); err != nil {
		t.Fatalf("inactive FMU service should remain stopped: %v", err)
	}
	t.Setenv("TEST_FMU_ACTIVE", "0")
	if err := executeWithContext(context.Background(), request{Operation: "secret-clear", SecretID: "fmu-internal-token"}); err != nil {
		t.Fatalf("clear FMU secret: %v", err)
	}
	if _, err := os.Stat(secretPath); !os.IsNotExist(err) {
		t.Fatalf("secret-clear left the secret file behind: %v", err)
	}

	commands, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := "is-active --quiet decentralabs-labstation-fmu.service\nstart decentralabs-labstation-fmu.service\n" +
		"is-active --quiet decentralabs-labstation-fmu.service\nrestart decentralabs-labstation-fmu.service\n" +
		"is-active --quiet decentralabs-labstation-fmu.service\nstop decentralabs-labstation-fmu.service\n" +
		"is-active --quiet decentralabs-labstation-fmu.service\n" +
		"is-active --quiet decentralabs-labstation-fmu.service\nstop decentralabs-labstation-fmu.service\n"
	if string(commands) != want {
		t.Fatalf("unexpected FMU systemd lifecycle:\n%s", commands)
	}
}

func TestPasswordAndHelperStatusOperationsReportOnlyState(t *testing.T) {
	oldPasswd, oldSecretDirectory := passwdBinary, secretDirectory
	t.Cleanup(func() { passwdBinary, secretDirectory = oldPasswd, oldSecretDirectory })
	root := t.TempDir()
	passwdBinary = filepath.Join(root, "passwd")
	secretDirectory = filepath.Join(root, "secrets")
	writeExecutable(t, passwdBinary, "#!/bin/sh\nprintf 'labuser P 01/01/2026 0 99999 7 -1\\n'\n")
	configured, err := labuserPasswordConfigured()
	if err != nil || !configured {
		t.Fatalf("configured password status = %t, %v", configured, err)
	}

	writeExecutable(t, passwdBinary, "#!/bin/sh\nprintf 'labuser L 01/01/2026 0 99999 7 -1\\n'\n")
	configured, err = labuserPasswordConfigured()
	if err != nil || configured {
		t.Fatalf("locked password status = %t, %v", configured, err)
	}
	writeExecutable(t, passwdBinary, "#!/bin/sh\nprintf 'unexpected-output\\n'\n")
	if _, err := labuserPasswordConfigured(); err == nil {
		t.Fatal("malformed passwd output was accepted")
	}
	writeExecutable(t, passwdBinary, "#!/bin/sh\nexit 7\n")
	if _, err := labuserPasswordConfigured(); err == nil {
		t.Fatal("passwd execution failure was ignored")
	}

	status, err := executeRequest(request{Operation: "secret-status"})
	if err != nil || string(status) != `{"configured":false}` {
		t.Fatalf("secret status response = %q, %v", status, err)
	}
	passwordStatus, err := executeRequest(request{Operation: "labuser-password-status"})
	if err == nil || passwordStatus != nil {
		t.Fatal("helper exposed malformed account status")
	}
}

func TestCleanupIdentityMatchesWithoutNarrowingUnsignedIDs(t *testing.T) {
	if !cleanupIdentityMatches(2300, 2301, 2300, 2301) {
		t.Fatal("matching positive process IDs were rejected")
	}
	if cleanupIdentityMatches(^uint32(0), 1, -1, 1) {
		t.Fatal("negative effective UID matched a wrapped unsigned UID")
	}
	if cleanupIdentityMatches(1, ^uint32(0), 1, -1) {
		t.Fatal("negative effective GID matched a wrapped unsigned GID")
	}

	if strconv.IntSize == 64 {
		maxID := ^uint32(0)
		if !cleanupIdentityMatches(maxID, maxID, int(int64(maxID)), int(int64(maxID))) {
			t.Fatal("a valid 32-bit UID/GID was not compared without truncation")
		}
	}
}

func TestManagedCleanupCommandUsesOnlyTargetAccountCredentials(t *testing.T) {
	command := commandWithCredentials(context.Background(), "/usr/bin/labstation-helper", []string{internalTinyDeskCleanup}, 1234, 2345)
	credentials := command.SysProcAttr.Credential
	if credentials == nil || credentials.Uid != 1234 || credentials.Gid != 2345 {
		t.Fatalf("cleanup child credentials = %#v", credentials)
	}
	if len(credentials.Groups) != 1 || credentials.Groups[0] != 2345 {
		t.Fatalf("cleanup child supplementary groups = %#v", credentials.Groups)
	}
	if strings.Join(command.Env, ",") != "PATH=/usr/bin:/bin" {
		t.Fatalf("cleanup child inherited an unexpected environment: %#v", command.Env)
	}
	if command.SysProcAttr.Cloneflags != 0 || command.SysProcAttr.Credential.NoSetGroups {
		t.Fatal("cleanup child did not use explicit group credentials")
	}
}

func TestFMUCleanupRejectsSymlinkedTemporaryDirectory(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	protected := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(protected, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, ".tmp")); err != nil {
		t.Fatal(err)
	}
	if err := cleanFMUTemporaryDirectory(context.Background(), root); err == nil {
		t.Fatal("FMU cleaner accepted a symlinked temporary directory")
	}
	if contents, err := os.ReadFile(protected); err != nil || string(contents) != "keep" {
		t.Fatalf("FMU cleaner changed data outside its temporary directory: contents=%q err=%v", contents, err)
	}
}

func TestFMUCleanupRemovesOnlyTemporaryChildrenAndHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	temporary := filepath.Join(root, ".tmp")
	if err := os.Mkdir(temporary, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(temporary, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(temporary, "nested", "partial.fmu"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "result.fmu"), []byte("published"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanFMUTemporaryDirectory(context.Background(), root); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(temporary)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary directory entries = %#v, %v", entries, err)
	}
	if result, err := os.ReadFile(filepath.Join(root, "result.fmu")); err != nil || string(result) != "published" {
		t.Fatalf("cleanup changed a published FMU result: %q, %v", result, err)
	}

	if err := os.WriteFile(filepath.Join(temporary, "cancelled.tmp"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := cleanFMUTemporaryDirectory(ctx, root); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled cleanup error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(temporary, "cancelled.tmp")); err != nil {
		t.Fatalf("cancelled cleanup removed work unexpectedly: %v", err)
	}
	if err := cleanFMUTemporaryDirectory(context.Background(), filepath.Join(root, "missing")); err != nil {
		t.Fatalf("missing managed directory should be a no-op: %v", err)
	}
}

func TestDecodeRequestRejectsMalformedUnknownTrailingAndOversizedInput(t *testing.T) {
	tests := map[string][]byte{
		"malformed": []byte(`{"operation":`),
		"unknown":   []byte(`{"operation":"identity","shell":"id"}`),
		"duplicate": []byte(`{"operation":"identity","operation":"power-reboot"}`),
		"trailing":  []byte(`{"operation":"identity"}{"operation":"power-reboot"}`),
		"oversized": bytes.Repeat([]byte(" "), 8193),
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeRequest(bytes.NewReader(input)); err == nil {
				t.Fatal("decodeRequest accepted invalid input")
			}
		})
	}
}

func TestHelperCallerMatrixSeparatesAdmissionControlAndSecretOperations(t *testing.T) {
	for _, tc := range []struct {
		user      string
		operation string
		allowed   bool
	}{
		{"labuser", "lease-admission", true},
		{"labuser", "secret-status", false},
		{"labuser", "terminate-session", false},
		{"labstationd", "terminate-session", true},
		{"labstationd", "tiny-desk-clean", true},
		{"labstationd", "secret-status", true},
		{"labstation-ops", "secret-set", false},
		{"labstation-fmu", "service-action", false},
		{"root", "power-reboot", true},
	} {
		t.Run(tc.user+"/"+tc.operation, func(t *testing.T) {
			if got := callerCanRunOperation(tc.user, tc.operation); got != tc.allowed {
				t.Fatalf("callerCanRunOperation() = %t, want %t", got, tc.allowed)
			}
		})
	}
}

func TestExecuteRejectsOperationsAndPrivilegedArgumentsOutsideAllowlist(t *testing.T) {
	tests := []struct {
		name string
		req  request
	}{
		{"unknown operation", request{Operation: "shell", Action: "id"}},
		{"invalid session id", request{Operation: "terminate-session", SessionID: "1;id"}},
		{"unapproved service", request{Operation: "service-action", Unit: "ssh.service", Action: "stop"}},
		{"unapproved action", request{Operation: "service-action", Unit: "decentralabs-labstation.service", Action: "enable"}},
		{"unapproved secret id", request{Operation: "secret-clear", SecretID: "other-token"}},
		{"short secret", request{Operation: "secret-set", SecretID: "fmu-internal-token", SecretValue: "too-short"}},
		{"secret with newline", request{Operation: "secret-set", SecretID: "fmu-internal-token", SecretValue: strings.Repeat("a", 32) + "\n"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := execute(tc.req); err == nil {
				t.Fatal("execute accepted a request outside the allowlist")
			}
		})
	}
}

func TestExecuteRequestHidesPrivilegedOperationFailureDetails(t *testing.T) {
	for _, operation := range []request{
		{Operation: "unlisted-operation"},
		{Operation: "service-action", Unit: "ssh.service", Action: "restart"},
	} {
		output, err := executeRequest(operation)
		if err == nil || err.Error() != "privileged operation rejected" || output != nil {
			t.Errorf("executeRequest(%#v) = %q, %v; want a generic failure and no output", operation, output, err)
		}
	}
}

func TestExecuteServiceActionUsesOnlyAllowlistedSystemctlArguments(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(root, "systemctl.log")
	systemctl := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TEST_SYSTEMCTL_LOG\"\n"
	writeExecutable(t, filepath.Join(binDir, "systemctl"), systemctl)
	oldSystemctl := systemctlBinary
	systemctlBinary = filepath.Join(binDir, "systemctl")
	t.Cleanup(func() { systemctlBinary = oldSystemctl })
	t.Setenv("TEST_SYSTEMCTL_LOG", logPath)

	if err := execute(request{Operation: "service-action", Unit: "decentralabs-labstation-fmu.service", Action: "restart"}); err != nil {
		t.Fatal(err)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(logged) != "restart decentralabs-labstation-fmu.service\n" {
		t.Fatalf("systemctl arguments = %q", logged)
	}
}

func TestExecutePowerOperationsUseOnlyExpectedSystemctlVerbs(t *testing.T) {
	if fileExists("/run/openrc") {
		t.Skip("systemd command routing is not used on OpenRC hosts")
	}
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(root, "systemctl.log")
	fake := filepath.Join(binDir, "systemctl")
	writeExecutable(t, fake, "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$TEST_SYSTEMCTL_LOG\"\n")
	oldSystemctl := systemctlBinary
	systemctlBinary = fake
	t.Cleanup(func() { systemctlBinary = oldSystemctl })
	t.Setenv("PATH", binDir)
	t.Setenv("TEST_SYSTEMCTL_LOG", logPath)
	for _, operation := range []struct {
		name string
		want string
	}{
		{"power-shutdown", "poweroff"},
		{"power-hibernate", "hibernate"},
		{"power-reboot", "reboot"},
	} {
		if err := executeWithContext(context.Background(), request{Operation: operation.name}); err != nil {
			t.Fatalf("%s failed: %v", operation.name, err)
		}
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(logged) != "poweroff\nhibernate\nreboot\n" {
		t.Fatalf("systemctl power commands = %q", logged)
	}
}

func TestHelperCommandsAreBoundedByCallerDeadline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "loginctl")
	writeExecutable(t, path, "#!/bin/sh\nexec sleep 2\n")
	oldLoginctl := loginctlBinary
	loginctlBinary = path
	t.Cleanup(func() { loginctlBinary = oldLoginctl })
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := readSessionIdentity(ctx, "opaque-session-1")
	if err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("loginctl command ignored its deadline: err=%v ctx=%v", err, ctx.Err())
	}
	if time.Since(started) > time.Second {
		t.Fatalf("deadline-bound helper command took too long: %s", time.Since(started))
	}
}

func TestTerminateSessionOnlyKillsApprovedLocalOrTinyDeskSessions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		properties string
		wantErr    bool
		sessionID  string
	}{
		{"local seat", "Name=alice\nRemote=no\nSeat=seat0\nType=wayland\n", false, "42"},
		{"tiny desk", "Name=labuser\nRemote=yes\nSeat=\nType=x11\n", false, "42"},
		{"opaque Tiny Desk id", "Name=labuser\nRemote=yes\nSeat=\nType=x11\n", false, "xrdp-ses_a:12"},
		{"unapproved remote", "Name=alice\nRemote=yes\nSeat=\nType=x11\n", true, "42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			binDir := filepath.Join(root, "bin")
			if err := os.MkdirAll(binDir, 0o700); err != nil {
				t.Fatal(err)
			}
			fakeLoginctl := filepath.Join(binDir, "loginctl")
			writeExecutable(t, fakeLoginctl, `#!/bin/sh
if [ "$1" = show-session ]; then
  if [ -f "$TEST_SESSION_KILLED" ]; then exit 1; fi
  printf '%s' "$TEST_SESSION_PROPERTIES"
  exit 0
fi
if [ "$1" = kill-session ]; then touch "$TEST_SESSION_KILLED"; exit 0; fi
exit 4
`)
			oldLoginctl := loginctlBinary
			loginctlBinary = fakeLoginctl
			t.Cleanup(func() { loginctlBinary = oldLoginctl })
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("TEST_SESSION_PROPERTIES", tc.properties)
			t.Setenv("TEST_SESSION_KILLED", filepath.Join(root, "killed"))
			values := map[string]string{}
			for _, line := range strings.Split(tc.properties, "\n") {
				key, value, ok := strings.Cut(line, "=")
				if ok {
					values[key] = value
				}
			}
			err := execute(request{Operation: "terminate-session", SessionID: tc.sessionID, SessionUser: values["Name"], SessionRemote: values["Remote"], SessionSeat: values["Seat"], SessionType: values["Type"]})
			if tc.wantErr && err == nil {
				t.Fatal("unapproved session was terminated")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("approved session was rejected: %v", err)
			}
			_, killedErr := os.Stat(filepath.Join(root, "killed"))
			if tc.wantErr && killedErr == nil {
				t.Fatal("unapproved session reached loginctl kill-session")
			}
			if !tc.wantErr && killedErr != nil {
				t.Fatal("approved session did not reach loginctl kill-session")
			}
		})
	}
}

func TestTerminateSessionRevalidatesIdentityImmediatelyBeforeEffect(t *testing.T) {
	root := t.TempDir()
	loginctl := filepath.Join(root, "loginctl")
	writeExecutable(t, loginctl, `#!/bin/sh
if [ "$1" = show-session ]; then
  count=0
  [ -f "$TEST_SESSION_READS" ] && count=$(cat "$TEST_SESSION_READS")
  count=$((count + 1))
  echo "$count" > "$TEST_SESSION_READS"
  if [ "$count" -ge 2 ]; then echo "Name=alice"; else echo "Name=labuser"; fi
  echo "Remote=yes"
  echo "Seat="
  echo "Type=x11"
  exit 0
fi
if [ "$1" = kill-session ]; then touch "$TEST_SESSION_KILLED"; exit 0; fi
exit 4
`)
	oldLoginctl := loginctlBinary
	loginctlBinary = loginctl
	t.Cleanup(func() { loginctlBinary = oldLoginctl })
	killed := filepath.Join(root, "killed")
	t.Setenv("TEST_SESSION_READS", filepath.Join(root, "reads"))
	t.Setenv("TEST_SESSION_KILLED", killed)
	err := execute(request{Operation: "terminate-session", SessionID: "xrdp-9", SessionUser: "labuser", SessionRemote: "yes", SessionType: "x11"})
	if err == nil {
		t.Fatal("session ID reuse was not rejected")
	}
	if _, err := os.Stat(killed); err == nil {
		t.Fatal("changed session identity reached loginctl kill-session")
	}
}

func TestWriteSecretFileIsAtomicEncodedAndOwnerOnly(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "secrets")
	secret := "test-token-with-more-than-thirty-two-characters"
	if err := writeSecretFile(directory, secret); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(directory)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Errorf("secret directory mode = %04o, want 0700", info.Mode().Perm())
	}
	secretPath := filepath.Join(directory, "fmu-internal-token.env")
	info, err = os.Stat(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("secret file mode = %04o, want 0600", info.Mode().Perm())
	}
	contents, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	want := "FMU_INTERNAL_TOKEN_B64=" + base64.RawURLEncoding.EncodeToString([]byte(secret)) + "\n"
	if string(contents) != want {
		t.Fatalf("secret file contents = %q, want encoded value", contents)
	}
	if strings.Contains(string(contents), secret) {
		t.Fatal("secret was persisted in plaintext")
	}
	if _, err := os.Stat(secretPath + ".new"); !os.IsNotExist(err) {
		t.Fatalf("temporary secret file remained after successful write: %v", err)
	}
}

func TestSecretStatusProbeChecksMetadataWithoutReadingSecret(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("secret ownership probe requires root")
	}
	directory := filepath.Join(t.TempDir(), "secrets")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "fmu-internal-token.env"), []byte("FMU_INTERNAL_TOKEN_B64=not-read\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !secretConfiguredAt(directory) {
		t.Fatal("valid root-only token metadata was not reported as configured")
	}
	if err := os.Chmod(filepath.Join(directory, "fmu-internal-token.env"), 0o640); err != nil {
		t.Fatal(err)
	}
	if secretConfiguredAt(directory) {
		t.Fatal("insecure token file permissions were reported as configured")
	}
}

func TestSecretStatusRejectsSymlinksAndUnexpectedObjects(t *testing.T) {
	root := t.TempDir()
	if secretConfiguredAt(filepath.Join(root, "missing")) {
		t.Fatal("missing secret directory was reported as configured")
	}
	regular := filepath.Join(root, "regular")
	if err := os.WriteFile(regular, []byte("not a directory"), 0o700); err != nil {
		t.Fatal(err)
	}
	if secretConfiguredAt(regular) {
		t.Fatal("regular file was reported as a secret directory")
	}
	linkedDir := filepath.Join(root, "linked-dir")
	if err := os.Symlink(regular, linkedDir); err != nil {
		t.Fatal(err)
	}
	if secretConfiguredAt(linkedDir) {
		t.Fatal("symlinked secret directory was accepted")
	}

	directory := filepath.Join(root, "secrets")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if secretConfiguredAt(directory) {
		t.Fatal("directory without a token file was reported as configured")
	}
	outside := filepath.Join(root, "outside.env")
	if err := os.WriteFile(outside, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(directory, "fmu-internal-token.env")); err != nil {
		t.Fatal(err)
	}
	if secretConfiguredAt(directory) {
		t.Fatal("symlinked token file was accepted")
	}
}

func writeExecutable(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
		t.Fatal(err)
	}
}
