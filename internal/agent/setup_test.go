package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/decentralabs/lab-station-linux/internal/config"
	"github.com/decentralabs/lab-station-linux/internal/host"
)

func requireSetupRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("installer file ownership checks require root; production setup runs as root")
	}
}

func TestSystemIDAsIntRejectsValuesOutsideSignedChownRange(t *testing.T) {
	for _, value := range []uint32{0, 1, math.MaxInt32} {
		converted, err := systemIDAsInt(value)
		if err != nil || converted != int(value) {
			t.Errorf("systemIDAsInt(%d) = (%d, %v), want (%d, nil)", value, converted, err, int(value))
		}
	}

	if _, err := systemIDAsInt(math.MaxInt32 + 1); err == nil {
		t.Fatal("systemIDAsInt accepted an ID that overflows a signed 32-bit chown argument")
	}
}

func TestSetupRejectsInvalidOptionsBeforeAnyHostMutation(t *testing.T) {
	requireSetupRoot(t)
	previousDetectSupervisor := detectSetupSupervisor
	detectSetupSupervisor = func() host.Supervisor { return host.Systemd{} }
	t.Cleanup(func() { detectSetupSupervisor = previousDetectSupervisor })
	const validKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB test"

	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"--profile=desktop"}, "profile must be dedicated, hybrid, or fmu-only"},
		{[]string{"--ssh-port=65536"}, "--ssh-port must be between 1 and 65535 when supplied"},
		{[]string{"--wake-interface=invalid/interface"}, "--wake-interface must be a valid Linux interface name"},
	} {
		t.Run(test.want, func(t *testing.T) {
			err := Setup(test.args)
			if err == nil || err.Error() != test.want {
				t.Fatalf("Setup(%q) error = %v, want %q", test.args, err, test.want)
			}
		})
	}
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{name: "invalid management key", args: []string{"--management-public-key=ssh-rsa invalid"}, want: "--management-public-key must be an ssh-ed25519 public key"},
		{name: "config outside managed directory", args: []string{"--config=/tmp/station.toml"}, want: "--config must be a file directly under /etc/decentralabs/lab-station"},
		{name: "config inside nested directory", args: []string{"--config=/etc/decentralabs/lab-station/ssh/station.toml"}, want: "--config must be a file directly under /etc/decentralabs/lab-station"},
		{name: "FMU source must be absolute", args: []string{"--management-public-key=" + validKey, "--fmu-executor-source=relative"}, want: "--fmu-executor-source must be an absolute directory"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := Setup(test.args)
			if err == nil || err.Error() != test.want {
				t.Fatalf("Setup(%q) error = %v, want %q", test.args, err, test.want)
			}
		})
	}
	if err := Setup([]string{"--unknown-option"}); err == nil {
		t.Fatal("Setup accepted an unknown option")
	}

	configRoot := "/etc/decentralabs/lab-station"
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	invalidConfig := filepath.Join(configRoot, "setup-invalid-existing.toml")
	if err := os.WriteFile(invalidConfig, []byte("profile = [broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(invalidConfig) })
	if err := Setup([]string{"--management-public-key=" + validKey, "--config=" + invalidConfig}); err == nil || !strings.Contains(err.Error(), "invalid existing station configuration") {
		t.Fatalf("Setup did not reject an invalid existing config: %v", err)
	}
	outsideConfig := filepath.Join(t.TempDir(), "outside.toml")
	if err := os.WriteFile(outsideConfig, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkConfig := filepath.Join(configRoot, "setup-symlink.toml")
	if err := os.Symlink(outsideConfig, symlinkConfig); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(symlinkConfig) })
	if err := Setup([]string{"--management-public-key=" + validKey, "--config=" + symlinkConfig}); err == nil || err.Error() != "station config must be a regular non-symlink file" {
		t.Fatalf("Setup followed a symlinked station config: %v", err)
	}

	detectSetupSupervisor = func() host.Supervisor { return nil }
	if err := Setup([]string{"--management-public-key=" + validKey}); err == nil || err.Error() != "setup supports systemd and OpenRC hosts only" {
		t.Fatalf("Setup did not fail closed without a supported supervisor: %v", err)
	}
}

func TestCopyExecutorTreeCopiesRegularFilesAndRejectsSymlinks(t *testing.T) {
	requireSetupRoot(t)
	root := t.TempDir()
	source := filepath.Join(root, "source")
	destination := filepath.Join(root, "destination")
	if err := os.MkdirAll(filepath.Join(source, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "main.py"), []byte("print('ok')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyExecutorTree(source, destination); err != nil {
		t.Fatalf("copyExecutorTree() failed on a regular tree: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(destination, "nested", "main.py"))
	if err != nil || string(data) != "print('ok')\n" {
		t.Fatalf("copied executor file = %q, %v", data, err)
	}
	if info, err := os.Stat(filepath.Join(destination, "nested", "main.py")); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("copied file mode = %v, %v; want 0644", info, err)
	}

	if err := os.Symlink(filepath.Join(root, "outside"), filepath.Join(source, "outside-link")); err != nil {
		t.Fatal(err)
	}
	if err := copyExecutorTree(source, filepath.Join(root, "rejected")); err == nil {
		t.Fatal("copyExecutorTree() accepted a symbolic link")
	}
}

func TestEnsureManagedDirectoryRejectsSymlinkedComponents(t *testing.T) {
	requireSetupRoot(t)
	if err := ensureManagedDirectory(filepath.Join(t.TempDir(), "oversized-owner"), 1<<31, 0, 0o700); err == nil || err.Error() != "managed directory owner is too large" {
		t.Fatalf("oversized managed-directory owner error = %v", err)
	}
	if err := ensureManagedDirectory(filepath.Join("relative", "managed"), 0, 0, 0o700); err == nil || err.Error() != "managed directory must be an absolute path" {
		t.Fatalf("relative managed-directory path error = %v", err)
	}
	base := t.TempDir()
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "linked")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := ensureManagedDirectory(filepath.Join(link, "created"), 0, 0, 0o700); err == nil {
		t.Fatal("managed directory creation followed a symlinked path component")
	}
	plain := filepath.Join(base, "plain", "nested")
	if err := ensureManagedDirectory(plain, 0, 0, 0o750); err != nil {
		t.Fatalf("managed directory creation failed for a plain path: %v", err)
	}
	if info, err := os.Stat(plain); err != nil || info.Mode().Perm() != 0o750 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Fatalf("managed directory ownership or mode = %v, %v", info, err)
	}
}

func TestMissingAccountLookupsFailClosed(t *testing.T) {
	const missing = "labstation-account-that-does-not-exist"
	if _, err := lookupUserIDs(missing); err == nil {
		t.Fatal("uid/gid lookup accepted a missing account")
	}
	if lookupGroup(missing) != 0 {
		t.Fatal("missing group lookup returned an id")
	}
	if uid, gid := lookupUser(missing); uid != 0 || gid != 0 {
		t.Fatalf("missing user lookup returned uid/gid %d/%d", uid, gid)
	}
}

func TestInstallTinyDeskSessionRejectsUnsafeLaunchConfiguration(t *testing.T) {
	for _, test := range []struct {
		name string
		cfg  config.Config
		want string
	}{
		{
			name: "command outside the application catalog",
			cfg:  config.Config{Application: config.Application{Command: "/usr/bin/xterm"}},
			want: "Tiny Desk application command must be under /opt/lab/apps",
		},
		{
			name: "legacy command and catalog both configured",
			cfg: config.Config{
				Application:  config.Application{Command: "/opt/lab/apps/editor"},
				Applications: []config.ApplicationLaunch{{ID: "editor", Command: "/opt/lab/apps/editor"}},
			},
			want: "configure either application.command or application.apps, not both",
		},
		{
			name: "catalog command escapes application root",
			cfg: config.Config{Applications: []config.ApplicationLaunch{{
				ID: "editor", Command: "/opt/lab/other/editor",
			}}},
			want: "application.apps[0].command must be an absolute path under /opt/lab/apps",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := installTinyDeskSession(test.cfg)
			if err == nil || err.Error() != test.want {
				t.Fatalf("installTinyDeskSession() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestWriteManagedConfigIsIdempotentAndDetectsChanges(t *testing.T) {
	requireSetupRoot(t)
	path := filepath.Join(t.TempDir(), "owned.conf")
	content := "managed=true\n"
	if err := writeManagedConfig(path, content, 0o640); err != nil {
		t.Fatalf("initial managed write failed: %v", err)
	}
	if err := writeManagedConfig(path, content, 0o640); err != nil {
		t.Fatalf("idempotent managed write failed: %v", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("managed file mode = %v, %v; want 0640", info, err)
	}
	if marker, err := os.ReadFile(path + ".sha256"); err != nil || len(marker) != 65 {
		t.Fatalf("managed file digest marker = %q, %v", marker, err)
	}

	unchangedPath := filepath.Join(t.TempDir(), "unchanged.conf")
	if err := os.WriteFile(unchangedPath, []byte("already-correct\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedConfig(unchangedPath, "already-correct\n", 0o640); err != nil {
		t.Fatalf("exact unmanaged content was not adopted safely: %v", err)
	}
	unmanagedPath := filepath.Join(t.TempDir(), "unmanaged.conf")
	if err := os.WriteFile(unmanagedPath, []byte("administrator-owned\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedConfig(unmanagedPath, "managed\n", 0o640); err == nil || !strings.Contains(err.Error(), "already exists outside Lab Station") {
		t.Fatalf("unmanaged content was overwritten: %v", err)
	}
	markerTarget := filepath.Join(t.TempDir(), "marker-target")
	markerPath := filepath.Join(t.TempDir(), "linked-marker.conf.sha256")
	if err := os.WriteFile(markerTarget, []byte("digest"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(markerTarget, markerPath); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedConfig(strings.TrimSuffix(markerPath, ".sha256"), "managed\n", 0o640); err == nil || !strings.Contains(err.Error(), "ownership marker must be a regular non-symlink file") {
		t.Fatalf("linked ownership marker was accepted: %v", err)
	}

	if err := os.WriteFile(path, []byte("manual edit\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedConfig(path, content, 0o640); err == nil {
		t.Fatal("managed file edit was silently overwritten")
	}
	if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".sha256", []byte("tampered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedConfig(path, content, 0o640); err == nil {
		t.Fatal("tampered ownership digest was accepted")
	}

	upgradePath := filepath.Join(t.TempDir(), "managed-upgrade.conf")
	if err := writeManagedConfig(upgradePath, "first=true\n", 0o640); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedConfig(upgradePath, "first=false\nsecond=true\n", 0o640); err != nil {
		t.Fatalf("valid managed update did not migrate to the new content: %v", err)
	}
	if upgraded, err := os.ReadFile(upgradePath); err != nil || string(upgraded) != "first=false\nsecond=true\n" {
		t.Fatalf("managed update content = %q, %v", upgraded, err)
	}

	link := filepath.Join(t.TempDir(), "managed-link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := writeManagedConfig(link, content, 0o640); err == nil {
		t.Fatal("managed config symlink was accepted")
	}
}

func TestWriteApplicationProfileOmitsGuiProfileForFmuOnly(t *testing.T) {
	if err := writeApplicationProfile(config.Config{Profile: "fmu-only"}); err != nil {
		t.Fatalf("FMU-only profile should not install a graphical app profile: %v", err)
	}
}

func TestConfiguredSshPortsParsesAndDeduplicatesEffectiveListeners(t *testing.T) {
	bin := t.TempDir()
	sshd := filepath.Join(bin, "sshd")
	if err := os.WriteFile(sshd, []byte("#!/bin/sh\n[ \"$1\" = -T ] || exit 2\nprintf 'port 22\\nport 2222\\nport 22\\nport 0\\nport 65536\\nPort 24\\n'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ports, err := configuredSshPorts()
	if err != nil {
		t.Fatal(err)
	}
	if want := []int{22, 2222}; !reflect.DeepEqual(ports, want) {
		t.Fatalf("configuredSshPorts() = %v, want %v", ports, want)
	}
	if !containsPort(ports, 2222) || containsPort(ports, 5986) || containsPort(nil, 22) {
		t.Fatalf("containsPort() did not match configured listener ports: %v", ports)
	}
}

func TestInstallDependenciesBuildsSafeProfileSpecificPackageCommand(t *testing.T) {
	bin := t.TempDir()
	argsPath := filepath.Join(t.TempDir(), "apt-args")
	apt := filepath.Join(bin, "apt-get")
	if err := os.WriteFile(apt, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$TEST_INSTALL_ARGS\"\nexit \"${TEST_INSTALL_EXIT:-0}\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("TEST_INSTALL_ARGS", argsPath)
	t.Setenv("TEST_INSTALL_EXIT", "0")

	if err := installDependencies("hybrid", true, true); err != nil {
		t.Fatalf("installDependencies() failed: %v", err)
	}
	args, err := os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"install -y",
		"openssh-server",
		"ethtool",
		"sudo",
		"python3",
		"python3-venv",
		"xrdp",
		"openbox",
		"zenity",
		"xdotool",
	} {
		if !strings.Contains(string(args), required) {
			t.Errorf("dependency command omitted %q: %s", required, args)
		}
	}

	if err := os.Remove(argsPath); err != nil {
		t.Fatal(err)
	}
	if err := installDependencies("fmu-only", false, true); err != nil {
		t.Fatalf("FMU-only dependency installation failed: %v", err)
	}
	args, err = os.ReadFile(argsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"python3", "xrdp", "openbox", "zenity", "xdotool"} {
		if strings.Contains(string(args), forbidden) {
			t.Errorf("FMU-only dependency command included %q: %s", forbidden, args)
		}
	}
}

func TestInstallDependenciesFailsClosedWithoutManagerAndReportsInstallerFailure(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	if err := installDependencies("dedicated", false, false); err == nil || !strings.Contains(err.Error(), "no supported package manager") {
		t.Fatalf("missing package manager error = %v", err)
	}

	apt := filepath.Join(bin, "apt-get")
	if err := os.WriteFile(apt, []byte("#!/bin/sh\nexit 17\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installDependencies("dedicated", false, false); err == nil || !strings.Contains(err.Error(), "package dependency installation failed") {
		t.Fatalf("installer failure error = %v", err)
	}
}

func TestCloseCoordinatesSettingOmitsEmptyAndSerializesCoordinates(t *testing.T) {
	if got := closeCoordinatesSetting(nil); got != "" {
		t.Fatalf("empty coordinates = %q", got)
	}
	if got, want := closeCoordinatesSetting([]int{15, 320, 900}), "close_coordinates = [15, 320, 900]\n"; got != want {
		t.Fatalf("configured coordinates = %q, want %q", got, want)
	}
}

func TestWriteConfigPersistsGatewayAddressForAutomaticDiscovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "station.toml")
	cfg := config.Defaults()
	cfg.GatewayConfigURL = "https://gateway.example:8443"
	if err := writeConfig(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.GatewayConfigURL != cfg.GatewayConfigURL {
		t.Fatalf("gateway_config_url = %q, want %q", loaded.GatewayConfigURL, cfg.GatewayConfigURL)
	}
}

func makeReadinessExecutable(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err == nil {
		return
	} else if !os.IsNotExist(err) {
		t.Fatalf("inspect readiness executable %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("create readiness executable %s: %v", path, err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
}

func TestFMUExecutorCleanupUsesServiceStateAndPrivilegedOperations(t *testing.T) {
	if os.Getenv("LABSTATION_SETUP_E2E") != "1" {
		t.Skip("uses the disposable FMU Executor installation tree")
	}
	requireSetupRoot(t)
	mainPath := "/opt/decentralabs/fmu-executor/app/main.py"
	if _, err := os.Stat(mainPath); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(mainPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(mainPath, []byte("print('cleanup fixture')\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(mainPath) })
	}
	unit := "decentralabs-labstation-fmu.service"
	for _, testCase := range []struct {
		name       string
		supervisor host.Supervisor
		failAction string
		wantError  string
		wantCalls  []string
	}{
		{name: "missing supervisor", wantError: "service supervisor is unavailable"},
		{name: "unknown service state", supervisor: fakeSupervisor{name: "systemd", states: map[string]string{unit: "unknown"}}, wantError: "service state is unavailable"},
		{name: "failed service query", supervisor: fakeSupervisor{name: "systemd", err: os.ErrPermission}, wantError: "service state is unavailable"},
		{name: "inactive service clears temp state", supervisor: fakeSupervisor{name: "systemd", states: map[string]string{unit: "inactive"}}, wantCalls: []string{"fmu-clean-temp"}},
		{name: "active service restarts before cleanup", supervisor: fakeSupervisor{name: "systemd", states: map[string]string{unit: "active"}}, wantCalls: []string{"service-action", "fmu-clean-temp"}},
		{name: "restart failure stops cleanup", supervisor: fakeSupervisor{name: "systemd", states: map[string]string{unit: "active"}}, failAction: "service-action", wantError: "could not be restarted", wantCalls: []string{"service-action"}},
		{name: "temporary cleanup failure is reported", supervisor: fakeSupervisor{name: "systemd", states: map[string]string{unit: "inactive"}}, failAction: "fmu-clean-temp", wantError: "temporary state could not be removed", wantCalls: []string{"fmu-clean-temp"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			a := &Agent{Config: config.Defaults(), Runtime: &fakeRuntime{supervisor: testCase.supervisor}}
			calls := []string{}
			a.runHelper = func(_ context.Context, raw []byte) error {
				var request map[string]any
				if err := json.Unmarshal(raw, &request); err != nil {
					return err
				}
				operation, _ := request["operation"].(string)
				calls = append(calls, operation)
				if operation == testCase.failAction {
					return os.ErrPermission
				}
				return nil
			}
			err := a.cleanFMUExecutorState(context.Background())
			if testCase.wantError == "" {
				if err != nil {
					t.Fatalf("cleanFMUExecutorState(): %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), testCase.wantError) {
				t.Fatalf("cleanup error = %v, want substring %q", err, testCase.wantError)
			}
			if len(calls) != len(testCase.wantCalls) || (len(calls) > 0 && !reflect.DeepEqual(calls, testCase.wantCalls)) {
				t.Fatalf("privileged cleanup calls = %v, want %v", calls, testCase.wantCalls)
			}
		})
	}
}

type unconfiguredPasswordRuntime struct{ *fakeRuntime }

func (unconfiguredPasswordRuntime) UserPasswordConfigured(string) bool { return false }

func TestSetupEndToEnd(t *testing.T) {
	if os.Getenv("LABSTATION_SETUP_E2E") != "1" {
		t.Skip("runs only inside the disposable setup integration container")
	}
	requireSetupRoot(t)
	previousPin := pinnedFMUExecutorSourceLock
	pinnedFMUExecutorSourceLock = fmuExecutorSourceLock{
		SchemaVersion: 1,
		Repository:    "DecentraLabsCom/FMU-Executor",
		Version:       testFMUVersion,
		Commit:        testFMUCommit,
	}
	pinnedFMUExecutorSourceLock.ContainerImage.Repository = "ghcr.io/decentralabscom/fmu-executor"
	pinnedFMUExecutorSourceLock.ContainerImage.Digest = "sha256:" + strings.Repeat("a", 64)
	pinnedFMUExecutorSourceLock.ContainerImage.Reference = pinnedFMUExecutorSourceLock.ContainerImage.Repository + ":" + testFMUVersion + "@" + pinnedFMUExecutorSourceLock.ContainerImage.Digest
	pinnedFMUExecutorSourceLock.SourceTree.Format = "git-ls-tree-manifest-v1"
	pinnedFMUExecutorSourceLock.SourceTree.SHA256 = testFMUTree
	defer func() {
		pinnedFMUExecutorSourceLock = previousPin
	}()
	if err := os.MkdirAll("/etc/xrdp", 0o755); err != nil {
		t.Fatal(err)
	}
	fmuSource := t.TempDir()
	if err := os.MkdirAll(filepath.Join(fmuSource, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	for relativePath, content := range map[string]string{
		"app/main.py":      "print('fmu')\n",
		"requirements.txt": "example-dependency==1.0\n",
		"VERSION":          testFMUVersion + "\n",
	} {
		if err := os.WriteFile(filepath.Join(fmuSource, relativePath), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runtimeDigest := mustRuntimeDigest(t, fmuSource)
	pinnedFMUExecutorSourceLock.RuntimePayload.Format = "sha256-path-manifest-v1"
	pinnedFMUExecutorSourceLock.RuntimePayload.SHA256 = runtimeDigest
	lock := pinnedFMUExecutorSourceLock
	lock.SourceTree.Format, lock.SourceTree.SHA256 = "git-ls-tree-manifest-v1", testFMUTree
	lock.RuntimePayload.Format, lock.RuntimePayload.SHA256 = "sha256-path-manifest-v1", runtimeDigest
	lockBytes, err := json.Marshal(lock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fmuSource, "SOURCE.lock.json"), lockBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/etc/xrdp/xrdp.ini", []byte("[Globals]\nallow_channels=true\nallow_multimon=true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/etc/xrdp/sesman.ini", []byte("[Globals]\nEnableUserWindowManager=true\nUserWindowManager=startwm.sh\n\n[Security]\nXAuthorityInSystemDir=no\n\n[Xorg]\nparam=Xorg\nparam=-config\nparam=xrdp/xorg.conf\nparam=-noreset\nparam=-nolisten\nparam=tcp\nparam=-logfile\nparam=.xorgxrdp.%s.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath := "/etc/decentralabs/lab-station/e2e.toml"
	noFMUConfigPath := "/etc/decentralabs/lab-station/e2e-no-fmu.toml"
	key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB labstation-test"
	noFMUArgs := []string{
		"--profile=hybrid",
		"--management-public-key=" + key,
		"--ssh-port=2222",
		"--config=" + noFMUConfigPath,
		"--no-install-deps",
	}
	if err := Setup(noFMUArgs); err != nil {
		t.Fatalf("Setup() failed without FMU Executor source in isolated systemd container: %v", err)
	}
	if err := Setup([]string{
		"--profile=hybrid",
		"--management-public-key=" + key,
		"--ssh-port=65000",
		"--config=/etc/decentralabs/lab-station/e2e-invalid-port.toml",
		"--no-install-deps",
	}); err == nil || !strings.Contains(err.Error(), "--ssh-port does not match an effective OpenSSH listener") {
		t.Fatalf("setup did not reject a management port absent from sshd's effective config: %v", err)
	}
	if _, err := os.Stat("/tmp/labstation-test-usermod.log"); !os.IsNotExist(err) {
		t.Fatalf("setup called usermod even though labuser already had the protected home: %v", err)
	}
	if _, err := user.Lookup("labstation-fmu"); err == nil {
		t.Fatal("setup created labstation-fmu without an FMU Executor source")
	}
	if _, err := user.LookupGroup("labstation-fmu"); err == nil {
		t.Fatal("setup created the labstation-fmu group without an FMU Executor source")
	}
	if _, err := os.Stat("/etc/systemd/system/decentralabs-labstation-fmu.service"); !os.IsNotExist(err) {
		t.Fatalf("FMU service exists without an FMU Executor source: %v", err)
	}
	stationUnit, err := os.ReadFile("/etc/systemd/system/decentralabs-labstation.service")
	if err != nil || !strings.Contains(string(stationUnit), "ReadWritePaths=/var/lib/decentralabs/lab-station/data /var/log/decentralabs/lab-station /etc/decentralabs/lab-station/secrets "+tinyDeskWorkHome) {
		t.Fatalf("systemd sandbox does not allow Tiny Desk cleanup: %q, %v", stationUnit, err)
	}
	args := []string{
		"--profile=hybrid",
		"--management-public-key=" + key,
		"--ssh-port=2222",
		"--config=" + configPath,
		"--fmu-executor-source=" + fmuSource,
		"--wake-interface=eth0",
		"--no-install-deps",
	}
	// Simulate an upgrade from a release that managed the disconnect timer.
	savedSesman, err := os.ReadFile(xrdpSesmanPath + ".decentralabs-lab-station.bak")
	if err != nil {
		t.Fatal(err)
	}
	managedSesman, err := os.ReadFile(xrdpSesmanPath)
	if err != nil {
		t.Fatal(err)
	}
	previousSesman := append(managedSesman, []byte("\n[Sessions]\nKillDisconnected=true\nDisconnectedTimeLimit=240\n")...)
	if err := os.WriteFile(xrdpSesmanPath, previousSesman, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xrdpSesmanPath+".decentralabs-lab-station.sha256", []byte(fmt.Sprintf("%x\n", sha256.Sum256(previousSesman))), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Setup(args); err != nil {
		t.Fatalf("Setup() failed in isolated systemd container: %v", err)
	}
	managedSesman, err = os.ReadFile(xrdpSesmanPath)
	if err != nil || strings.Contains(string(managedSesman), "KillDisconnected") {
		t.Fatalf("setup retained the previous Station-imposed timer: %s (%v)", managedSesman, err)
	}
	backupAfter, err := os.ReadFile(xrdpSesmanPath + ".decentralabs-lab-station.bak")
	if err != nil || string(savedSesman) != string(backupAfter) {
		t.Fatalf("setup changed the original sesman.ini backup: %v", err)
	}
	fmuAccount, err := user.Lookup("labstation-fmu")
	if err != nil {
		t.Fatalf("FMU source setup did not create its service account: %v", err)
	}
	fmuGroup, err := user.LookupGroup("labstation-fmu")
	if err != nil {
		t.Fatalf("FMU source setup did not create its service group: %v", err)
	}
	if fmuAccount.Gid != fmuGroup.Gid {
		t.Errorf("FMU service account primary gid = %s, want labstation-fmu gid %s", fmuAccount.Gid, fmuGroup.Gid)
	}

	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	configText := string(configData)
	for _, expected := range []string{"profile = \"hybrid\"", "management_port = 2222", "management_public_key = \"" + key + "\""} {
		if !strings.Contains(configText, expected) {
			t.Errorf("generated station config missing %q", expected)
		}
	}
	if mode, err := os.Stat(filepath.Join(filepath.Dir(configPath), "ssh")); err != nil || mode.Mode().Perm() != 0o700 {
		t.Errorf("SSH config directory mode = %v, %v; want 0700", mode, err)
	}
	if mode, err := os.Stat("/var/lib/decentralabs/lab-station/data"); err != nil || mode.Mode()&os.ModeSetgid == 0 {
		t.Errorf("shared station state directory lacks setgid mode: %v, %v", mode, err)
	}
	if _, err := os.Stat(filepath.Join(tinyDeskSessionHome, ".xsession")); err != nil {
		t.Errorf("Tiny Desk session file was not installed: %v", err)
	}
	if info, err := os.Stat(tinyDeskSessionHome); err != nil || info.Mode().Perm() != 0o755 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Errorf("Tiny Desk session home must be root-owned and non-writable: %v, %v", info, err)
	}
	if info, err := os.Stat(filepath.Join(tinyDeskSessionHome, ".xsession")); err != nil || info.Mode().Perm() != 0o755 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Errorf("Tiny Desk session entry must be root-owned and immutable to labuser: %v, %v", info, err)
	}
	if target, err := os.Readlink(filepath.Join(tinyDeskSessionHome, ".xsession-errors")); err != nil || target != filepath.Join(tinyDeskWorkHome, ".xsession-errors") {
		t.Errorf("Xsession log path is not redirected to the writable workspace: %q, %v", target, err)
	}
	if target, err := os.Readlink(filepath.Join(tinyDeskSessionHome, ".Xauthority")); err != nil || target != filepath.Join(tinyDeskWorkHome, ".Xauthority") {
		t.Errorf("Xauthority path is not redirected to the writable workspace: %q, %v", target, err)
	}
	if account, err := user.Lookup("labuser"); err != nil || account.HomeDir != tinyDeskSessionHome {
		t.Errorf("labuser account home is not the protected Tiny Desk session directory: %#v, %v", account, err)
	}
	for _, path := range []string{"/usr/bin/openbox", "/usr/bin/wmctrl", "/usr/bin/labstationctl"} {
		makeReadinessExecutable(t, path)
	}
	readinessConfig, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("load installed config for readiness checks: %v", err)
	}
	readinessAgent := &Agent{Config: readinessConfig, Runtime: &fakeRuntime{}}
	if !readinessAgent.tinyDeskConfigurationReady() {
		t.Fatal("the installed Tiny Desk layout did not report ready when all managed files were valid")
	}
	testTinyDeskPreflight(t, readinessConfig)
	readinessConfig.Application.CloseCoordinates = []int{120, 160, 640}
	readinessAgent.Config = readinessConfig
	if _, err := os.Stat("/usr/bin/xdotool"); os.IsNotExist(err) {
		if readinessAgent.tinyDeskConfigurationReady() {
			t.Fatal("Tiny Desk reported ready with configured close coordinates and no xdotool")
		}
		makeReadinessExecutable(t, "/usr/bin/xdotool")
	}
	if !readinessAgent.tinyDeskConfigurationReady() {
		t.Fatal("Tiny Desk did not report ready after installing the configured close helper")
	}
	xsessionPath := filepath.Join(tinyDeskSessionHome, ".xsession")
	xsession, err := os.ReadFile(xsessionPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xsessionPath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if readinessAgent.tinyDeskConfigurationReady() {
		t.Fatal("Tiny Desk reported ready after its managed session launch content drifted")
	}
	if err := os.WriteFile(xsessionPath, xsession, 0o755); err != nil {
		t.Fatal(err)
	}
	if !readinessAgent.tinyDeskConfigurationReady() {
		t.Fatal("Tiny Desk did not recover readiness after restoring its managed session")
	}
	profilePath := "/usr/share/decentralabs/lab-station/app-profile.json"
	if err := os.Chmod(profilePath, 0o666); err != nil {
		t.Fatal(err)
	}
	if readinessAgent.tinyDeskConfigurationReady() {
		t.Fatal("Tiny Desk reported ready while the application profile was writable by other users")
	}
	if err := os.Chmod(profilePath, 0o644); err != nil {
		t.Fatal(err)
	}
	iniPath := "/etc/xrdp/xrdp.ini"
	readinessINI, err := os.ReadFile(iniPath)
	if err != nil {
		t.Fatal(err)
	}
	unsafeINI := strings.Replace(string(readinessINI), "allow_channels=false", "allow_channels=true", 1)
	if unsafeINI == string(readinessINI) {
		t.Fatal("setup fixture did not contain the managed XRDP channel policy")
	}
	if err := os.WriteFile(iniPath, []byte(unsafeINI), 0o644); err != nil {
		t.Fatal(err)
	}
	if readinessAgent.tinyDeskConfigurationReady() {
		t.Fatal("Tiny Desk reported ready while XRDP channels were enabled")
	}
	if err := os.WriteFile(iniPath, readinessINI, 0o644); err != nil {
		t.Fatal(err)
	}
	sesmanPath := "/etc/xrdp/sesman.ini"
	readinessSesman, err := os.ReadFile(sesmanPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sesmanPath, []byte("[Globals]\nXAuthorityInSystemDir=no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if readinessAgent.tinyDeskConfigurationReady() {
		t.Fatal("Tiny Desk reported ready while the XRDP session policy was malformed")
	}
	if err := os.WriteFile(sesmanPath, readinessSesman, 0o644); err != nil {
		t.Fatal(err)
	}
	workHomeMode := os.FileMode(0o700)
	if err := os.Chmod(tinyDeskWorkHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if readinessAgent.tinyDeskConfigurationReady() {
		t.Fatal("Tiny Desk reported ready while the application workspace was accessible to other users")
	}
	if err := os.Chmod(tinyDeskWorkHome, workHomeMode); err != nil {
		t.Fatal(err)
	}
	readinessAgent.Runtime = unconfiguredPasswordRuntime{fakeRuntime: &fakeRuntime{}}
	if readinessAgent.tinyDeskConfigurationReady() {
		t.Fatal("Tiny Desk reported ready without a configured labuser password")
	}
	readinessAgent.Runtime = &fakeRuntime{}
	if err := ApplyApplicationProfile(configPath); err != nil {
		t.Fatalf("app apply did not refresh the managed profile and restart its service: %v", err)
	}
	if err := ApplyApplicationProfile(filepath.Join(t.TempDir(), "missing.toml")); err == nil || !strings.Contains(err.Error(), "unable to load station configuration") {
		t.Fatalf("app apply did not report a missing config: %v", err)
	}
	fmuOnlyConfig := filepath.Join(t.TempDir(), "fmu-only.toml")
	if err := os.WriteFile(fmuOnlyConfig, []byte("[station]\nprofile = \"fmu-only\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyApplicationProfile(fmuOnlyConfig); err == nil || !strings.Contains(err.Error(), "Tiny Desk is not available") {
		t.Fatalf("app apply did not reject the FMU-only profile: %v", err)
	}
	openboxConfigPath := "/usr/share/decentralabs/lab-station/tiny-desk-rc.xml"
	openboxConfig, err := os.ReadFile(openboxConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	openboxMarker, err := os.ReadFile(openboxConfigPath + ".sha256")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(openboxConfigPath, []byte("unmanaged desktop policy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ApplyApplicationProfile(configPath); err == nil || !strings.Contains(err.Error(), "changed outside Lab Station") {
		t.Fatalf("app apply silently overwrote unmanaged Openbox policy: %v", err)
	}
	if err := os.WriteFile(openboxConfigPath, openboxConfig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(openboxConfigPath+".sha256", openboxMarker, 0o600); err != nil {
		t.Fatal(err)
	}
	managedProfile, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	profileMarker, err := os.ReadFile(profilePath + ".sha256")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profilePath, []byte("unmanaged application profile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ApplyApplicationProfile(configPath); err == nil || !strings.Contains(err.Error(), "changed outside Lab Station") {
		t.Fatalf("app apply silently overwrote an unmanaged app profile: %v", err)
	}
	if err := os.WriteFile(profilePath, managedProfile, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profilePath+".sha256", profileMarker, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove("/run/systemd/system"); err != nil {
		t.Fatal(err)
	}
	if err := ApplyApplicationProfile(configPath); err == nil || !strings.Contains(err.Error(), "service supervisor unavailable") {
		t.Fatalf("app apply did not fail closed without a service supervisor: %v", err)
	}
	if err := os.MkdirAll("/run/systemd/system", 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LABSTATION_TEST_SYSTEMCTL_EXIT", "17")
	if err := ApplyApplicationProfile(configPath); err == nil {
		t.Fatal("app apply reported success when the managed service restart failed")
	}
	t.Setenv("LABSTATION_TEST_SYSTEMCTL_EXIT", "0")
	cleanupProbe := filepath.Join(tinyDeskWorkHome, "tmp", "reservation-output.txt")
	if err := os.MkdirAll(filepath.Dir(cleanupProbe), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cleanupProbe, []byte("temporary reservation output"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CleanTinyDeskWorkingData(); err != nil {
		t.Fatalf("public Tiny Desk cleanup failed for the installed workspace: %v", err)
	}
	if _, err := os.Stat(cleanupProbe); !os.IsNotExist(err) {
		t.Fatalf("public Tiny Desk cleanup retained reservation output: %v", err)
	}
	if err := exec.Command("usermod", "--home", "/home/labuser", "labuser").Run(); err != nil {
		t.Fatalf("failed to prepare a labuser home change for the diagnostic test: %v", err)
	}
	t.Setenv("LABSTATION_TEST_USERMOD_FAIL", "1")
	if err := installTinyDeskSession(config.Config{Profile: "hybrid"}); err == nil || !strings.Contains(err.Error(), "Synthetic home update failure") {
		t.Errorf("Tiny Desk setup did not expose usermod's diagnostic: %v", err)
	}
	t.Setenv("LABSTATION_TEST_USERMOD_FAIL", "0")
	if err := exec.Command("usermod", "--home", tinyDeskSessionHome, "labuser").Run(); err != nil {
		t.Fatalf("failed to restore the protected labuser home after the diagnostic test: %v", err)
	}
	if ids, err := lookupUserIDs("labuser"); err != nil {
		t.Errorf("labuser uid/gid are unavailable for the writable application workspace: %v", err)
	} else if info, statErr := os.Stat(tinyDeskWorkHome); statErr != nil || uint32(info.Sys().(*syscall.Stat_t).Uid) != ids.uid || info.Mode().Perm() != 0o700 {
		t.Errorf("application workspace is not private to labuser: %v, %v", info, statErr)
	}
	if info, err := os.Stat("/usr/share/decentralabs/lab-station/app-profile.json"); err != nil || info.Mode().Perm() != 0o644 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		t.Errorf("application-only profile must be root-owned and readable: %v, %v", info, err)
	}
	sudoers, err := os.ReadFile("/etc/sudoers.d/decentralabs-lab-station")
	if err != nil || !strings.Contains(string(sudoers), "labstation-ops ALL=(labstationd)") || !strings.Contains(string(sudoers), "labstationd ALL=(root)") || !strings.Contains(string(sudoers), "labuser ALL=(root)") {
		t.Errorf("sudoers policy did not separate management, daemon, and admission helper access: %q, %v", sudoers, err)
	}
	ini, err := os.ReadFile("/etc/xrdp/xrdp.ini")
	if err != nil || !strings.Contains(string(ini), "allow_channels=false") || !strings.Contains(string(ini), "allow_multimon=false") {
		t.Errorf("RDP channel policy was not restricted: %q, %v", ini, err)
	}
	if _, err := os.Stat("/etc/xrdp/xrdp.ini.decentralabs-lab-station.bak"); err != nil {
		t.Errorf("original RDP config was not backed up: %v", err)
	}
	sesman, err := os.ReadFile("/etc/xrdp/sesman.ini")
	if err != nil || !strings.Contains(string(sesman), "param="+tinyDeskXorgShimPath) || !strings.Contains(string(sesman), "PATH="+tinyDeskXauthShimDir+":") {
		t.Errorf("xrdp-sesman did not configure account-scoped startup: %q, %v", sesman, err)
	}
	if _, err := os.Stat("/etc/xrdp/sesman.ini.decentralabs-lab-station.bak"); err != nil {
		t.Errorf("original xrdp-sesman config was not backed up: %v", err)
	}
	if _, err := os.Stat("/etc/systemd/system/decentralabs-labstation.service"); err != nil {
		t.Errorf("systemd service unit was not installed: %v", err)
	}
	if data, err := os.ReadFile("/opt/decentralabs/fmu-executor/app/main.py"); err != nil || string(data) != "print('fmu')\n" {
		t.Errorf("FMU source was not copied into the managed installation: %q, %v", data, err)
	}
	if version, err := os.ReadFile("/opt/decentralabs/fmu-executor/VERSION"); err != nil || strings.TrimSpace(string(version)) != strings.TrimSpace(pinnedFMUExecutorSourceLock.Version) {
		t.Errorf("FMU version was not installed: %q, %v", version, err)
	}
	if lock, err := os.ReadFile("/opt/decentralabs/fmu-executor/SOURCE.lock.json"); err != nil || !strings.Contains(string(lock), testFMUCommit) || !strings.Contains(string(lock), runtimeDigest) {
		t.Errorf("FMU source lock was not installed with its verified identity: %q, %v", lock, err)
	}
	if _, err := os.Stat("/etc/systemd/system/decentralabs-labstation-fmu.service"); err != nil {
		t.Errorf("FMU service unit was not installed for the supplied source: %v", err)
	}
	fmuService, fmuServiceErr := os.ReadFile("/etc/systemd/system/decentralabs-labstation-fmu.service")
	if fmuServiceErr != nil || !strings.Contains(string(fmuService), "Environment=FMU_MAX_SIMULATION_PARAMETERS=256") {
		t.Errorf("systemd FMU service omitted the shared parameter ceiling: %q, %v", fmuService, fmuServiceErr)
	}
	stationUnit, err = os.ReadFile("/etc/systemd/system/decentralabs-labstation.service")
	if err != nil || !strings.Contains(string(stationUnit), " /var/lib/decentralabs/fmu-executor/fmu-data\n") {
		t.Errorf("systemd sandbox does not allow queued FMU temp cleanup: %q, %v", stationUnit, err)
	}
	if err := Setup(noFMUArgs); err != nil {
		t.Fatalf("systemd upgrade without an FMU source failed: %v", err)
	}
	stationUnit, err = os.ReadFile("/etc/systemd/system/decentralabs-labstation.service")
	if err != nil || !strings.Contains(string(stationUnit), " /var/lib/decentralabs/fmu-executor/fmu-data\n") {
		t.Errorf("systemd upgrade removed FMU cleanup access when the FMU source was not resupplied: %q, %v", stationUnit, err)
	}
	runFmuExecutorInstallationFailureCases(t, fmuSource)
	if info, err := os.Stat("/var/lib/decentralabs/fmu-executor/fmu-data"); err != nil || info.Mode().Perm() != 0o750 {
		t.Errorf("FMU state directory is not private to the FMU account: %v, %v", info, err)
	}
	if err := os.WriteFile(filepath.Join(tinyDeskSessionHome, ".xsessionrc"), []byte("touch /tmp/untrusted-session-hook\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installTinyDeskSession(config.Config{Profile: "hybrid"}); err == nil {
		t.Error("Tiny Desk setup accepted an untrusted Xsession startup hook")
	}
	if err := os.Remove(filepath.Join(tinyDeskSessionHome, ".xsessionrc")); err != nil {
		t.Fatal(err)
	}
	errorLog := filepath.Join(tinyDeskSessionHome, ".xsession-errors")
	if err := os.Remove(errorLog); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(errorLog, []byte("unexpected log object"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installTinyDeskSession(config.Config{Profile: "hybrid"}); err == nil {
		t.Error("Tiny Desk setup accepted an unprotected Xsession error log")
	}
	if err := os.Remove(errorLog); err != nil {
		t.Fatal(err)
	}
	if err := installTinyDeskSession(config.Config{Profile: "hybrid"}); err != nil {
		t.Fatalf("Tiny Desk could not restore the managed session log link after rejection: %v", err)
	}
	authorityLink := filepath.Join(tinyDeskSessionHome, ".Xauthority")
	if err := os.Remove(authorityLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/tmp/unmanaged-xauthority", authorityLink); err != nil {
		t.Fatal(err)
	}
	if err := installTinyDeskSession(config.Config{Profile: "hybrid"}); err == nil {
		t.Error("Tiny Desk setup accepted an unmanaged Xauthority target")
	}
	if err := os.Remove(authorityLink); err != nil {
		t.Fatal(err)
	}
	if err := installTinyDeskSession(config.Config{Profile: "hybrid"}); err != nil {
		t.Fatalf("Tiny Desk could not restore the Xauthority link after rejection: %v", err)
	}
	if mode, err := os.ReadFile("/tmp/labstation-test-wol-mode"); err != nil || strings.TrimSpace(string(mode)) != "g" {
		t.Errorf("Wake-on-LAN did not remain enabled: %q, %v", mode, err)
	}
	if _, err := os.Stat("/etc/systemd/system/decentralabs-labstation-wol.service"); err != nil {
		t.Errorf("Wake-on-LAN persistence unit was not installed: %v", err)
	}
	if _, err := os.Stat("/var/lib/labstation-ops/.ssh/authorized_keys"); err != nil {
		t.Errorf("management key was not installed: %v", err)
	}
	sshConfig, err := os.ReadFile("/etc/ssh/sshd_config")
	if err != nil || !strings.Contains(string(sshConfig), "AuthenticationMethods publickey") ||
		!strings.Contains(string(sshConfig), "PasswordAuthentication no") {
		t.Errorf("management SSH policy was not installed: %q, %v", sshConfig, err)
	}
	policyStart := strings.Index(string(sshConfig), "# BEGIN DecentraLabs Lab Station policy")
	policyEnd := strings.Index(string(sshConfig), "# END DecentraLabs Lab Station policy")
	if policyStart < 0 || policyEnd <= policyStart {
		t.Errorf("managed SSH policy block is missing or malformed: %q", sshConfig)
	} else {
		policyBlock := string(sshConfig[policyStart:policyEnd])
		for _, required := range []string{
			"Match User labstation-ops",
			"AuthenticationMethods publickey",
			"PasswordAuthentication no",
			"KbdInteractiveAuthentication no",
			"PermitUserRC no",
			"ForceCommand /usr/lib/decentralabs/lab-station/labstation-dispatcher",
			"AllowTcpForwarding no",
			"AllowAgentForwarding no",
			"X11Forwarding no",
			"PermitTTY no",
			"PermitTunnel no",
		} {
			if !strings.Contains(policyBlock, required) {
				t.Errorf("managed SSH policy omitted %q", required)
			}
		}
		if strings.Contains(policyBlock, "PermitUserEnvironment") {
			t.Error("managed SSH Match block contains PermitUserEnvironment, which Ubuntu 22.04 OpenSSH rejects")
		}
	}
	t.Setenv("LABSTATION_TEST_SSHD_PERMIT_USER_ENVIRONMENT", "yes")
	if err := installSshPolicy(); err == nil || !strings.Contains(err.Error(), "OpenSSH did not apply the restricted Station management policy") {
		t.Errorf("effective SSH policy accepted PermitUserEnvironment yes: %v", err)
	}
	t.Setenv("LABSTATION_TEST_SSHD_PERMIT_USER_ENVIRONMENT", "no")
	if _, err := os.Stat("/etc/ssh/sshd_config.decentralabs-lab-station.bak"); err != nil {
		t.Errorf("original SSH policy was not backed up: %v", err)
	}
	if _, err := os.Stat(tinyDeskSessionHome); err != nil {
		t.Errorf("hybrid profile did not create the protected Tiny Desk home: %v", err)
	}
	serviceLog, err := os.ReadFile("/tmp/labstation-test-systemctl.log")
	if err != nil || !strings.Contains(string(serviceLog), "enable --now xrdp.service") || !strings.Contains(string(serviceLog), "restart xrdp-sesman.service") {
		t.Errorf("xrdp was not enabled for the graphical profile: %q, %v", serviceLog, err)
	}
	if err := Setup(args); err != nil {
		t.Fatalf("Setup() was not idempotent: %v", err)
	}
	sesmanBeforeDrift, err := os.ReadFile("/etc/xrdp/sesman.ini")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("/etc/xrdp/sesman.ini", []byte("[Globals]\nXAuthorityInSystemDir=no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := configureTinyDeskSesman(); err == nil {
		t.Error("xrdp-sesman drift was silently overwritten")
	}
	if err := os.WriteFile("/etc/xrdp/sesman.ini", sesmanBeforeDrift, 0o644); err != nil {
		t.Fatal(err)
	}

	sshdConfig := "/etc/ssh/sshd_config"
	if err := os.WriteFile(sshdConfig, []byte("PermitRootLogin no\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{sshdConfig + ".decentralabs-lab-station.bak", sshdConfig + ".decentralabs-lab-station.sha256"} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("LABSTATION_TEST_SSHD_FAIL", "1")
	err = Setup(args)
	if err == nil || !strings.Contains(err.Error(), "OpenSSH rejected the Lab Station user policy") ||
		!strings.Contains(err.Error(), "SyntheticDirective") {
		t.Fatalf("Setup() did not report invalid SSH policy validation: %v", err)
	}
	if restored, readErr := os.ReadFile(sshdConfig); readErr != nil || string(restored) != "PermitRootLogin no\n" {
		t.Fatalf("failed SSH policy validation did not restore the original config: %q, %v", restored, readErr)
	}
	if _, err := os.Stat(sshdConfig + ".decentralabs-lab-station.sha256"); !os.IsNotExist(err) {
		t.Fatalf("failed SSH policy validation left an ownership marker: %v", err)
	}
	t.Setenv("LABSTATION_TEST_SSHD_FAIL", "0")
	fmuOnlyConfigPath := "/etc/decentralabs/lab-station/e2e-fmu-only.toml"
	systemctlBefore, err := os.ReadFile("/tmp/labstation-test-systemctl.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := Setup([]string{
		"--profile=fmu-only",
		"--management-public-key=" + key,
		"--config=" + fmuOnlyConfigPath,
		"--no-install-deps",
	}); err != nil {
		t.Fatalf("FMU-only setup failed without an FMU Executor source: %v", err)
	}
	systemctlAfter, err := os.ReadFile("/tmp/labstation-test-systemctl.log")
	if err != nil {
		t.Fatal(err)
	}
	newServiceActions := strings.TrimPrefix(string(systemctlAfter), string(systemctlBefore))
	if strings.Contains(newServiceActions, "xrdp") {
		t.Fatalf("FMU-only setup managed graphical services: %s", newServiceActions)
	}
	loadedFmuConfig, err := config.Load(fmuOnlyConfigPath)
	if err != nil || loadedFmuConfig.Profile != "fmu-only" {
		t.Fatalf("FMU-only setup did not persist its profile: %#v, %v", loadedFmuConfig, err)
	}
	profileConfig, err := config.Load(noFMUConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	profileConfig.Application.Command = ""
	profileConfig.Application.Args = nil
	profileConfig.Applications = []config.ApplicationLaunch{
		{ID: "editor", Command: "/opt/lab/apps/editor", Args: []string{"--fullscreen"}, CloseCoordinates: []int{120, 160}},
		{ID: "analysis", Command: "/opt/lab/apps/analysis", Args: []string{"report one"}},
	}
	if err := writeConfig(noFMUConfigPath, profileConfig); err != nil {
		t.Fatalf("write multi-application integration fixture: %v", err)
	}
	if err := Setup(noFMUArgs); err != nil {
		t.Fatalf("setup rejected a valid catalog of Tiny Desk applications: %v", err)
	}
	installedProfile, err := os.ReadFile("/usr/share/decentralabs/lab-station/app-profile.json")
	if err != nil {
		t.Fatal(err)
	}
	var installedApplications struct {
		Applications []config.ApplicationLaunch `json:"applications"`
	}
	if err := json.Unmarshal(installedProfile, &installedApplications); err != nil {
		t.Fatalf("decode installed Tiny Desk application profile: %v", err)
	}
	if len(installedApplications.Applications) != 2 || installedApplications.Applications[0].CloseCoordinates[0] != 120 || installedApplications.Applications[1].ID != "analysis" {
		t.Fatalf("installed application profile lost catalog entries or primary close coordinates: %#v", installedApplications.Applications)
	}
	unexpectedSessionFile := filepath.Join(tinyDeskSessionHome, "unmanaged-session-state")
	if err := os.WriteFile(unexpectedSessionFile, []byte("must not be adopted"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installTinyDeskSession(config.Config{Profile: "hybrid"}); err == nil || !strings.Contains(err.Error(), "unexpected file in protected Tiny Desk home") {
		t.Fatalf("Tiny Desk installer adopted an unmanaged session file: %v", err)
	}
	if err := os.Remove(unexpectedSessionFile); err != nil {
		t.Fatal(err)
	}
	runLeaseAdmissionIntegrationCases(t, config.Defaults().StateDir)
	runTinyDeskSessionPathRefusalCases(t)
	runXrdpConfigurationFailureCases(t)
	runPrivilegedHelperContractCases(t)
	runHelperPolicyFailureCases(t)
	runManagementServiceFailureCases(t)
	runWakePolicySafetyCases(t)

	if err := os.Remove("/run/systemd/system"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("/run/openrc", 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := host.DetectSupervisor().(host.OpenRC); !ok {
		t.Fatalf("test did not select the OpenRC adapter: %T", host.DetectSupervisor())
	}
	openRCCfg := config.Defaults()
	openRCCfg.Profile = "hybrid"
	if err := installSupervisor(openRCCfg, configPath, true); err != nil {
		t.Fatalf("OpenRC service installation failed: %v", err)
	}
	for path, want := range map[string]string{
		"/etc/init.d/decentralabs-labstation":     "command_user=labstationd:labstation",
		"/etc/init.d/decentralabs-labstation-fmu": "command_user=labstation-fmu:labstation-fmu",
		"/etc/init.d/decentralabs-labstation-wol": "/usr/lib/decentralabs/lab-station/labstation-wol",
	} {
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), want) {
			t.Errorf("OpenRC script %s omitted %q: %q, %v", path, want, data, err)
		}
	}
	fmuOpenRC, fmuOpenRCErr := os.ReadFile("/etc/init.d/decentralabs-labstation-fmu")
	if fmuOpenRCErr != nil || !strings.Contains(string(fmuOpenRC), "FMU_MAX_SIMULATION_PARAMETERS=256") {
		t.Errorf("OpenRC FMU service omitted the shared parameter ceiling: %q, %v", fmuOpenRC, fmuOpenRCErr)
	}
	if err := startManagementServices(openRCCfg); err != nil {
		t.Fatalf("OpenRC service activation failed: %v", err)
	}
	openRCLog, err := os.ReadFile("/tmp/labstation-test-openrc.log")
	if err != nil || !strings.Contains(string(openRCLog), "rc-update add sshd default") ||
		!strings.Contains(string(openRCLog), "rc-service decentralabs-labstation start") ||
		!strings.Contains(string(openRCLog), "rc-service xrdp restart") {
		t.Errorf("OpenRC service lifecycle was incomplete: %q, %v", openRCLog, err)
	}
	runOpenRCServiceFailureCases(t, openRCCfg)
}

func runTinyDeskSessionPathRefusalCases(t *testing.T) {
	t.Helper()
	cases := []struct {
		name    string
		path    string
		target  string
		badLink bool
		want    string
	}{
		{
			name:   "session log replaced with a regular file",
			path:   filepath.Join(tinyDeskSessionHome, ".xsession-errors"),
			target: filepath.Join(tinyDeskWorkHome, ".xsession-errors"),
			want:   "Tiny Desk session log path is not the managed workspace symlink",
		},
		{
			name:    "session log redirected outside the managed workspace",
			path:    filepath.Join(tinyDeskSessionHome, ".xsession-errors"),
			target:  filepath.Join(tinyDeskWorkHome, "unmanaged-session-errors"),
			badLink: true,
			want:    "Tiny Desk session log path was changed outside Lab Station",
		},
		{
			name:   "Xauthority replaced with a regular file",
			path:   filepath.Join(tinyDeskSessionHome, ".Xauthority"),
			target: filepath.Join(tinyDeskWorkHome, ".Xauthority"),
			want:   "Tiny Desk Xauthority path is not the managed workspace symlink",
		},
		{
			name:    "Xauthority redirected outside the managed workspace",
			path:    filepath.Join(tinyDeskSessionHome, ".Xauthority"),
			target:  filepath.Join(tinyDeskWorkHome, "unmanaged-Xauthority"),
			badLink: true,
			want:    "Tiny Desk Xauthority path was changed outside Lab Station",
		},
	}
	restoreManagedLinks := func() {
		for _, link := range []struct{ path, target string }{
			{filepath.Join(tinyDeskSessionHome, ".xsession-errors"), filepath.Join(tinyDeskWorkHome, ".xsession-errors")},
			{filepath.Join(tinyDeskSessionHome, ".Xauthority"), filepath.Join(tinyDeskWorkHome, ".Xauthority")},
		} {
			_ = os.Remove(link.path)
			_ = os.Symlink(link.target, link.path)
		}
	}
	t.Cleanup(restoreManagedLinks)

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			restoreManagedLinks()
			if err := os.Remove(test.path); err != nil {
				t.Fatalf("remove managed session link: %v", err)
			}
			if test.badLink {
				if err := os.Symlink(test.target, test.path); err != nil {
					t.Fatalf("replace session path with unexpected symlink: %v", err)
				}
			} else if err := os.WriteFile(test.path, []byte("unexpected"), 0o600); err != nil {
				t.Fatalf("replace session path with regular file: %v", err)
			}
			err := installTinyDeskSession(config.Config{Profile: "hybrid"})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("installTinyDeskSession() error = %v, want text %q", err, test.want)
			}
			restoreManagedLinks()
		})
	}
}

func runManagementServiceFailureCases(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"LABSTATION_TEST_SYSTEMCTL_EXIT",
		"LABSTATION_TEST_SYSTEMCTL_FAIL_MATCH",
		"LABSTATION_TEST_SYSTEMCTL_FAIL_EXACT_1",
		"LABSTATION_TEST_SYSTEMCTL_FAIL_EXACT_2",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("LABSTATION_TEST_SYSTEMCTL_EXIT", "0")
	cases := []struct {
		name string
		fail []string
		want string
	}{
		{name: "SSH cannot start", fail: []string{"enable --now ssh.service", "enable --now sshd.service"}, want: "SSH server could not be enabled"},
		{name: "Wake-on-LAN persistence cannot start", fail: []string{"enable --now decentralabs-labstation-wol.service"}, want: "Wake-on-LAN persistence service could not be enabled"},
		{name: "privileged helper cannot start", fail: []string{"enable --now decentralabs-labstation-helper.service"}, want: "privileged helper service could not be enabled"},
		{name: "station daemon cannot start", fail: []string{"enable --now decentralabs-labstation.service"}, want: "labstationd could not be enabled"},
		{name: "XRDP cannot start", fail: []string{"enable --now xrdp.service", "enable --now xrdp"}, want: "xrdp service could not be enabled"},
		{name: "sesman rejects its updated policy", fail: []string{"restart xrdp-sesman.service"}, want: "xrdp-sesman could not reload the Tiny Desk configuration"},
		{name: "XRDP rejects its updated policy", fail: []string{"restart xrdp.service", "restart xrdp"}, want: "xrdp service did not accept the Tiny Desk security configuration"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			for _, name := range []string{"LABSTATION_TEST_SYSTEMCTL_FAIL_EXACT_1", "LABSTATION_TEST_SYSTEMCTL_FAIL_EXACT_2"} {
				t.Setenv(name, "")
			}
			for index, value := range test.fail {
				t.Setenv(fmt.Sprintf("LABSTATION_TEST_SYSTEMCTL_FAIL_EXACT_%d", index+1), value)
			}
			cfg := config.Defaults()
			cfg.Profile = "hybrid"
			err := startManagementServices(cfg)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("startManagementServices() error = %v, want text %q", err, test.want)
			}
		})
	}
}

func runOpenRCServiceFailureCases(t *testing.T, cfg config.Config) {
	t.Helper()
	t.Setenv("LABSTATION_TEST_OPENRC_FAIL_EXACT_1", "")
	t.Setenv("LABSTATION_TEST_OPENRC_FAIL_EXACT_2", "")
	cases := []struct {
		name    string
		fail    []string
		wantErr string
	}{
		{name: "cannot enable SSH at boot", fail: []string{"add sshd default"}, wantErr: "exit status 1"},
		{name: "cannot start SSH", fail: []string{"sshd start"}, wantErr: "exit status 1"},
		{name: "cannot reload SSH", fail: []string{"sshd restart"}, wantErr: "exit status 1"},
		{name: "cannot enable WoL at boot", fail: []string{"add decentralabs-labstation-wol default"}, wantErr: "exit status 1"},
		{name: "cannot start WoL persistence", fail: []string{"decentralabs-labstation-wol start"}, wantErr: "Wake-on-LAN persistence service could not be started"},
		{name: "cannot enable station daemon", fail: []string{"add decentralabs-labstation default"}, wantErr: "exit status 1"},
		{name: "cannot start station daemon", fail: []string{"decentralabs-labstation start"}, wantErr: "exit status 1"},
		{name: "cannot enable XRDP", fail: []string{"add xrdp default"}, wantErr: "exit status 1"},
		{name: "sesman rejects its policy", fail: []string{"xrdp-sesman restart"}, wantErr: "xrdp-sesman could not reload the Tiny Desk configuration"},
		{name: "XRDP start falls back to restart", fail: []string{"xrdp start"}, wantErr: ""},
		{name: "XRDP restart fails", fail: []string{"xrdp restart"}, wantErr: "exit status 1"},
		{name: "XRDP start and restart both fail", fail: []string{"xrdp start", "xrdp restart"}, wantErr: "exit status 1"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			for index, value := range test.fail {
				t.Setenv(fmt.Sprintf("LABSTATION_TEST_OPENRC_FAIL_EXACT_%d", index+1), value)
			}
			err := startManagementServices(cfg)
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("startManagementServices() error = %v, want successful XRDP fallback", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("startManagementServices() error = %v, want text %q", err, test.wantErr)
			}
		})
	}
}

func runHelperPolicyFailureCases(t *testing.T) {
	t.Helper()
	const sudoersPath = "/etc/sudoers.d/decentralabs-lab-station"
	original, err := os.ReadFile(sudoersPath)
	if err != nil {
		t.Fatalf("save installed helper policy: %v", err)
	}
	info, err := os.Stat(sudoersPath)
	if err != nil {
		t.Fatal(err)
	}
	restore := func() {
		_ = os.WriteFile(sudoersPath, original, info.Mode().Perm())
		_ = os.Chown(sudoersPath, 0, 0)
	}
	t.Cleanup(restore)

	t.Run("visudo is unavailable", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		err := installHelperPolicy()
		if err == nil || err.Error() != "visudo is required to validate helper permissions" {
			t.Fatalf("missing sudoers validator was not rejected: %v", err)
		}
		restore()
	})
	t.Run("visudo rejects the generated policy", func(t *testing.T) {
		bin := t.TempDir()
		visudo := filepath.Join(bin, "visudo")
		if err := os.WriteFile(visudo, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		err := installHelperPolicy()
		if err == nil || err.Error() != "sudoers policy failed visudo validation" {
			t.Fatalf("invalid generated helper policy was not rejected: %v", err)
		}
		restore()
	})
}

func runXrdpConfigurationFailureCases(t *testing.T) {
	t.Helper()
	type managedFile struct {
		data []byte
		mode os.FileMode
	}
	paths := []string{
		"/etc/xrdp/xrdp.ini",
		"/etc/xrdp/xrdp.ini.decentralabs-lab-station.sha256",
		"/etc/xrdp/sesman.ini",
		"/etc/xrdp/sesman.ini.decentralabs-lab-station.sha256",
	}
	saved := make(map[string]managedFile, len(paths))
	for _, path := range paths {
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatalf("inspect XRDP test fixture %s: %v", path, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read XRDP test fixture %s: %v", path, err)
		}
		saved[path] = managedFile{data: data, mode: info.Mode().Perm()}
	}
	restore := func() {
		for _, path := range paths {
			_ = os.Remove(path)
			if file, ok := saved[path]; ok {
				_ = os.WriteFile(path, file.data, file.mode)
			}
		}
	}
	t.Cleanup(restore)
	run := func(name string, setup func() error, check func() error, want string) {
		t.Run(name, func(t *testing.T) {
			restore()
			if err := setup(); err != nil {
				t.Fatal(err)
			}
			err := check()
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("XRDP configuration error = %v, want text %q", err, want)
			}
			restore()
		})
	}
	run("missing xrdp.ini", func() error { return os.Remove("/etc/xrdp/xrdp.ini") }, configureTinyDeskRdp, "xrdp.ini is unavailable")
	run("xrdp.ini without Globals", func() error {
		if err := os.WriteFile("/etc/xrdp/xrdp.ini", []byte("[Channels]\nallow_channels=true\n"), 0o644); err != nil {
			return err
		}
		return os.Remove("/etc/xrdp/xrdp.ini.decentralabs-lab-station.sha256")
	}, configureTinyDeskRdp, "has no [Globals] section")
	run("xrdp.ini changed after setup", func() error {
		return os.WriteFile("/etc/xrdp/xrdp.ini", []byte("[Globals]\nallow_channels=true\n"), 0o644)
	}, configureTinyDeskRdp, "changed after Lab Station configured it")
	run("missing sesman.ini", func() error { return os.Remove("/etc/xrdp/sesman.ini") }, configureTinyDeskSesman, "sesman.ini is unavailable")
	run("sesman.ini changed after setup", func() error {
		return os.WriteFile("/etc/xrdp/sesman.ini", []byte("[Xorg]\nparam=Xorg\n"), 0o644)
	}, configureTinyDeskSesman, "changed after Lab Station configured it")
	run("sesman has no usable Xorg section", func() error {
		if err := os.WriteFile("/etc/xrdp/sesman.ini", []byte("[Globals]\nEnableUserWindowManager=true\nUserWindowManager=startwm.sh\n"), 0o644); err != nil {
			return err
		}
		return os.Remove("/etc/xrdp/sesman.ini.decentralabs-lab-station.sha256")
	}, configureTinyDeskSesman, "requires one usable [Xorg] section")
	run("sesman path has no xauth", func() error {
		data := "[Globals]\nEnableUserWindowManager=true\nUserWindowManager=startwm.sh\n\n[Xorg]\nparam=Xorg\n\n[SessionVariables]\nPATH=/nonexistent\n"
		if err := os.WriteFile("/etc/xrdp/sesman.ini", []byte(data), 0o644); err != nil {
			return err
		}
		return os.Remove("/etc/xrdp/sesman.ini.decentralabs-lab-station.sha256")
	}, configureTinyDeskSesman, "xauth is unavailable on the original XRDP session PATH")
}

func testTinyDeskPreflight(t *testing.T, cfg config.Config) {
	t.Helper()
	states := map[string]string{"xrdp.service": "active", "xrdp-sesman.service": "active"}
	a := &Agent{
		Config:  cfg,
		Runtime: &fakeRuntime{supervisor: fakeSupervisor{name: "systemd", states: states}},
	}

	assertFailure := func(want string) {
		t.Helper()
		if err := a.CheckTinyDesk(); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("CheckTinyDesk() = %v, want %q", err, want)
		}
	}
	originalProfile := a.Config.Profile
	a.Config.Profile = "fmu-only"
	assertFailure("no Tiny Desk session")
	a.Config.Profile = originalProfile

	appPath := "/opt/lab/apps/tiny-desk-preflight-test"
	if err := os.MkdirAll(filepath.Dir(appPath), 0o755); err != nil {
		t.Fatal(err)
	}
	makeReadinessExecutable(t, appPath)
	a.Config.Application.Command = appPath + "-missing"
	assertFailure("application is unavailable")
	a.Config.Application.Command = appPath

	wmPath := filepath.Join(tinyDeskSessionHome, tinyDeskUserWindowManager)
	if err := os.Chmod(wmPath, 0o700); err != nil {
		t.Fatal(err)
	}
	assertFailure("startwm.sh is missing or changed")
	if err := os.Chmod(wmPath, 0o755); err != nil {
		t.Fatal(err)
	}

	sshDir := filepath.Join(tinyDeskWorkHome, ".ssh")
	if err := os.Chmod(sshDir, 0o755); err != nil {
		t.Fatal(err)
	}
	assertFailure("mode 0700")
	if err := os.Chmod(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(sshDir, 0, 0); err != nil {
		t.Fatal(err)
	}
	assertFailure("owned by labuser")
	ids, err := lookupUserIDs("labuser")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(sshDir, int(ids.uid), int(ids.gid)); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(tinyDeskWorkHome, ".xsession-errors")
	if err := os.WriteFile(logPath, []byte("test startup log"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertFailure("regular file with mode 0600")
	if err := os.Chmod(logPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(logPath, int(ids.uid), int(ids.gid)); err != nil {
		t.Fatal(err)
	}

	sesman, err := os.ReadFile(xrdpSesmanPath)
	if err != nil {
		t.Fatal(err)
	}
	earlyTimeout := string(sesman) + "\n[Sessions]\nKillDisconnected=true\nDisconnectedTimeLimit=60\n"
	if err := os.WriteFile(xrdpSesmanPath, []byte(earlyTimeout), 0o644); err != nil {
		t.Fatal(err)
	}
	assertFailure("may end sessions during the 120-second Tiny Desk reconnect window")
	if err := os.WriteFile(xrdpSesmanPath, sesman, 0o644); err != nil {
		t.Fatal(err)
	}

	states["xrdp.service"] = "inactive"
	assertFailure("xrdp service is not active")
	states["xrdp.service"] = "active"
	states["xrdp-sesman.service"] = "inactive"
	assertFailure("xrdp-sesman service is not active")
	states["xrdp-sesman.service"] = "active"
	if err := a.CheckTinyDesk(); err != nil {
		t.Fatalf("installed Tiny Desk failed preflight: %v", err)
	}
}

func runFmuExecutorInstallationFailureCases(t *testing.T, source string) {
	t.Helper()
	t.Setenv("LABSTATION_TEST_PYTHON_VENV_FAIL", "0")
	t.Setenv("LABSTATION_TEST_PIP_FAIL", "0")
	t.Run("virtual environment creation failure", func(t *testing.T) {
		t.Setenv("LABSTATION_TEST_PYTHON_VENV_FAIL", "1")
		err := installFmuExecutor(source)
		if err == nil || !strings.Contains(err.Error(), "FMU Executor virtual environment could not be created") {
			t.Fatalf("FMU setup hid the virtual environment creation error: %v", err)
		}
	})
	t.Run("dependency installation failure", func(t *testing.T) {
		t.Setenv("LABSTATION_TEST_PIP_FAIL", "1")
		err := installFmuExecutor(source)
		if err == nil || !strings.Contains(err.Error(), "FMU Executor dependencies could not be installed") {
			t.Fatalf("FMU setup hid the dependency installation error: %v", err)
		}
	})
}

func runWakePolicySafetyCases(t *testing.T) {
	t.Helper()
	type savedFile struct {
		data []byte
		mode os.FileMode
	}
	paths := []string{
		wakeInterfaceConfigPath,
		wakeInterfaceConfigPath + ".sha256",
		wakeOriginalConfigPath,
		wakeOriginalConfigPath + ".sha256",
		wakeApplyScriptPath,
		wakeApplyScriptPath + ".sha256",
		"/tmp/labstation-test-wol-mode",
		"/tmp/labstation-test-wol-changed",
	}
	saved := make(map[string]savedFile, len(paths))
	for _, path := range paths {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("save Wake-on-LAN test state %s: %v", path, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read Wake-on-LAN test state %s: %v", path, err)
		}
		saved[path] = savedFile{data: data, mode: info.Mode().Perm()}
	}
	defer func() {
		for _, path := range paths {
			_ = os.Remove(path)
			if file, ok := saved[path]; ok {
				_ = os.WriteFile(path, file.data, file.mode)
			}
		}
	}()

	for _, name := range []string{
		"LABSTATION_TEST_ETHTOOL_SHOW_FAIL",
		"LABSTATION_TEST_ETHTOOL_SUPPORTS",
		"LABSTATION_TEST_ETHTOOL_SUPPORTS_AFTER_CHANGE",
		"LABSTATION_TEST_ETHTOOL_NO_MODE",
		"LABSTATION_TEST_ETHTOOL_CHANGE_FAIL",
		"LABSTATION_TEST_ETHTOOL_CHANGE_PERSIST",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("LABSTATION_TEST_ETHTOOL_CHANGE_PERSIST", "1")

	tests := []struct {
		name          string
		interfaceFile string
		originalFile  string
		requested     string
		env           map[string]string
		want          string
	}{
		{name: "no managed interface is a no-op"},
		{name: "invalid requested interface", requested: "eth/0", want: "invalid Wake-on-LAN interface name"},
		{name: "refuses a changed interface", interfaceFile: "eth1\n", requested: "eth0", want: "interface changed since setup"},
		{name: "selected interface lacks magic-packet support", requested: "eth0", env: map[string]string{"LABSTATION_TEST_ETHTOOL_SUPPORTS": "pumb"}, want: "does not support Wake-on-LAN magic packets"},
		{name: "state query failure", requested: "eth0", env: map[string]string{"LABSTATION_TEST_ETHTOOL_SHOW_FAIL": "1"}, want: "could not be inspected"},
		{name: "driver omits current mode", requested: "eth0", env: map[string]string{"LABSTATION_TEST_ETHTOOL_NO_MODE": "1"}, want: "did not report its current mode"},
		{name: "symlinked managed interface file", interfaceFile: "symlink", want: "regular non-symlink file"},
		{name: "malformed interface list", interfaceFile: "eth 0\n", want: "exactly one valid interface name"},
		{name: "configured interface lost magic-packet support", interfaceFile: "eth0\n", env: map[string]string{"LABSTATION_TEST_ETHTOOL_SUPPORTS": "pumb"}, want: "configured interface does not support"},
		{name: "invalid restore record", interfaceFile: "eth0\n", originalFile: "eth1 d\n", want: "restore state is invalid"},
		{name: "driver rejects enabling magic packets", interfaceFile: "eth0\n", originalFile: "eth0 d\n", env: map[string]string{"LABSTATION_TEST_ETHTOOL_CHANGE_FAIL": "1"}, want: "could not be enabled"},
		{name: "driver does not retain enabled mode", interfaceFile: "eth0\n", originalFile: "eth0 d\n", env: map[string]string{"LABSTATION_TEST_ETHTOOL_CHANGE_PERSIST": "0"}, want: "did not remain enabled"},
		{name: "driver loses support after change", interfaceFile: "eth0\n", originalFile: "eth0 d\n", env: map[string]string{"LABSTATION_TEST_ETHTOOL_SUPPORTS_AFTER_CHANGE": "pumb"}, want: "did not remain enabled"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, path := range paths {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					t.Fatalf("reset Wake-on-LAN path %s: %v", path, err)
				}
			}
			if test.interfaceFile == "symlink" {
				target := filepath.Join(t.TempDir(), "interface")
				if err := os.WriteFile(target, []byte("eth0\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, wakeInterfaceConfigPath); err != nil {
					t.Fatal(err)
				}
			} else if test.interfaceFile != "" {
				if err := os.WriteFile(wakeInterfaceConfigPath, []byte(test.interfaceFile), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if test.originalFile != "" {
				if err := os.WriteFile(wakeOriginalConfigPath, []byte(test.originalFile), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile("/tmp/labstation-test-wol-mode", []byte("d\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for name, value := range test.env {
				t.Setenv(name, value)
			}
			err := installWakePolicy(test.requested)
			if test.want == "" {
				if err != nil {
					t.Fatalf("installWakePolicy(%q) error = %v, want nil", test.requested, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("installWakePolicy(%q) error = %v, want text %q", test.requested, err, test.want)
			}
		})
	}
}
