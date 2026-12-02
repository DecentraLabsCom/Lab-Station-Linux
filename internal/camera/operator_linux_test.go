package camera

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestReadPublishedSourceReturnsOnlyCameraIDsAndProfilesInCatalog(t *testing.T) {
	oldRoot := configRoot
	configRoot = t.TempDir()
	t.Cleanup(func() { configRoot = oldRoot })
	const password = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	content := "  cam-workbench-low:\n    source: rtsp://gateway:" + password + "@192.168.10.32:8554/cam-workbench-low\n" +
		"  cam-workbench-high:\n    source: rtsp://gateway:" + password + "@192.168.10.32:8554/cam-workbench-high\n"
	if err := writeTestSource("workbench", content); err != nil {
		t.Fatal(err)
	}

	catalog, err := ReadPublishedSource([]string{"catalog"}, "physical")
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Cameras []cameraCatalogEntry `json:"cameras"`
	}
	if err := json.Unmarshal([]byte(catalog), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Cameras) != 1 || result.Cameras[0].ID != "workbench" ||
		len(result.Cameras[0].Profiles) != 2 || result.Cameras[0].Profiles[0] != "low" ||
		result.Cameras[0].Profiles[1] != "high" || strings.Contains(catalog, password) {
		t.Fatalf("unexpected or secret-bearing camera catalog: %q", catalog)
	}

	exported, err := ReadPublishedSource([]string{"export", "workbench"}, "physical")
	if err != nil || exported != content {
		t.Fatalf("camera source export = %q, err = %v", exported, err)
	}
}

func TestReadPublishedSourceRejectsInvalidRequestsAndStationProfiles(t *testing.T) {
	for _, test := range []struct {
		args    []string
		profile string
	}{
		{args: []string{"export", "../secret"}, profile: "physical"},
		{args: []string{"export", "missing"}, profile: "physical"},
		{args: []string{"catalog"}, profile: "fmu-only"},
		{args: []string{"status", "workbench"}, profile: "physical"},
	} {
		if _, err := ReadPublishedSource(test.args, test.profile); err == nil {
			t.Errorf("ReadPublishedSource(%v, %q) succeeded", test.args, test.profile)
		}
	}
}

func writeTestSource(id, content string) error {
	dir := filepath.Join(configRoot, id)
	if err := os.Mkdir(dir, 0750); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "gateway-source.yml"), []byte(content), 0640)
}

func TestLoadIPSourceBoundsInputAndKeepsCredentialsOutOfErrors(t *testing.T) {
	root := t.TempDir()
	validPath := filepath.Join(root, "source.txt")
	if err := os.WriteFile(validPath, []byte("rtsp://camera:fixture%40secret@192.168.90.4:554/low\n"), 0600); err != nil {
		t.Fatal(err)
	}
	source, err := loadIPSource(validPath)
	if err != nil || source.host != "192.168.90.4" || !strings.Contains(source.raw, "fixture%40secret") {
		t.Fatalf("loaded source = %#v, error = %v", source, err)
	}

	oversized := filepath.Join(root, "oversized.txt")
	if err := os.WriteFile(oversized, []byte(strings.Repeat("x", 8193)), 0600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"missing":   filepath.Join(root, "missing.txt"),
		"directory": root,
		"oversized": oversized,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadIPSource(path); err == nil || strings.Contains(err.Error(), "fixture@secret") {
				t.Fatalf("invalid source path returned source data or no error: %v", err)
			}
		})
	}
}

func TestConfigureIPPublishesSanitizedGatewaySourceAndCanBeRemoved(t *testing.T) {
	stationIP, port, sourceFile, mediaMTX := prepareCameraOperator(t)
	var listener net.Listener
	var systemCalls []string
	runSystemctl = func(args ...string) error {
		systemCalls = append(systemCalls, strings.Join(args, " "))
		if len(args) > 0 && args[0] == "enable" {
			var err error
			listener, err = net.Listen("tcp4", net.JoinHostPort(stationIP, strconv.Itoa(port)))
			return err
		}
		return nil
	}
	t.Cleanup(func() {
		if listener != nil {
			_ = listener.Close()
		}
	})

	err := Run([]string{
		"configure-ip", "bench-camera",
		"--station-ip", stationIP,
		"--gateway-ip", "192.168.90.10",
		"--port", strconv.Itoa(port),
		"--source-file", sourceFile,
		"--mediamtx", mediaMTX,
	}, "physical")
	if err != nil {
		t.Fatalf("configure IP camera: %v", err)
	}

	cameraDir := filepath.Join(configRoot, "bench-camera")
	serviceConfig, err := os.ReadFile(filepath.Join(cameraDir, "mediamtx.yml"))
	if err != nil {
		t.Fatal(err)
	}
	gatewaySource, err := os.ReadFile(filepath.Join(cameraDir, "gateway-source.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(serviceConfig), "camera-password") || strings.Contains(string(gatewaySource), "camera-password") {
		t.Fatal("upstream camera credentials must stay in the protected MediaMTX config")
	}
	if !strings.Contains(string(gatewaySource), "cam-bench-camera-low") || strings.Contains(string(gatewaySource), "192.168.90.4") {
		t.Fatalf("Gateway source must expose only the relayed endpoint: %s", gatewaySource)
	}
	if mode := fileMode(t, filepath.Join(cameraDir, "mediamtx.yml")); mode != 0600 {
		t.Fatalf("MediaMTX config mode = %04o, want 0600", mode)
	}
	if mode := fileMode(t, filepath.Join(cameraDir, "gateway-source.yml")); mode != 0640 {
		t.Fatalf("Gateway source mode = %04o, want 0640", mode)
	}
	unitPath := filepath.Join(unitRoot, unitPrefix+"bench-camera.service")
	if _, err := os.Stat(unitPath); err != nil {
		t.Fatalf("camera unit was not installed: %v", err)
	}
	if !strings.Contains(strings.Join(systemCalls, "\n"), "is-active --quiet "+unitPrefix+"bench-camera.service") {
		t.Fatalf("service readiness was not checked: %v", systemCalls)
	}

	if err := Run([]string{"remove", "bench-camera"}, "physical"); err != nil {
		t.Fatalf("remove configured camera: %v", err)
	}
	for _, path := range []string{cameraDir, unitPath} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("camera removal left %s behind (error %v)", path, err)
		}
	}
}

func TestConfigureIPRollsBackFilesWhenServiceCannotStart(t *testing.T) {
	stationIP, port, sourceFile, mediaMTX := prepareCameraOperator(t)
	var systemCalls []string
	runSystemctl = func(args ...string) error {
		systemCalls = append(systemCalls, strings.Join(args, " "))
		if len(args) >= 2 && args[0] == "enable" && args[1] == "--now" {
			return errors.New("synthetic service failure")
		}
		return nil
	}
	err := Run([]string{
		"configure-ip", "failed-camera",
		"--station-ip", stationIP,
		"--gateway-ip", "192.168.90.10",
		"--port", strconv.Itoa(port),
		"--source-file", sourceFile,
		"--mediamtx", mediaMTX,
	}, "physical")
	if err == nil || strings.Contains(err.Error(), "camera-password") {
		t.Fatalf("service startup failure was hidden or disclosed a source credential: %v", err)
	}
	for _, path := range []string{
		filepath.Join(configRoot, "failed-camera"),
		filepath.Join(unitRoot, unitPrefix+"failed-camera.service"),
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("failed configuration left %s behind (error %v)", path, err)
		}
	}
	if !strings.Contains(strings.Join(systemCalls, "\n"), "daemon-reload") {
		t.Fatalf("rollback did not reload systemd: %v", systemCalls)
	}
}

func TestCameraRunRejectsInvalidCLIShapesBeforeTouchingHost(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "missing action"},
		{name: "unsafe camera ID", args: []string{"status", "../host"}},
		{name: "unexpected status flag", args: []string{"status", "cam", "--force"}},
		{name: "unknown action", args: []string{"restart", "cam"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := Run(test.args, "physical"); err == nil {
				t.Fatalf("Run(%v) unexpectedly succeeded", test.args)
			}
		})
	}
}

func TestMissingCameraInventoryIsAnEmptyCatalogAndDevicesRemainReadOnly(t *testing.T) {
	oldRoot := configRoot
	configRoot = filepath.Join(t.TempDir(), "not-created")
	t.Cleanup(func() { configRoot = oldRoot })
	got, err := ReadPublishedSource([]string{"catalog"}, "physical")
	if err != nil || got != `{"cameras":[]}` {
		t.Fatalf("empty camera catalog = %q, error = %v", got, err)
	}
	if err := Run([]string{"devices"}, "physical"); err != nil {
		t.Fatalf("read-only camera device inventory: %v", err)
	}
}

func TestConfigureUSBFailsClosedWhenRequestedDeviceIsUnavailable(t *testing.T) {
	stationIP, port, _, _ := prepareCameraOperator(t)
	err := Run([]string{
		"configure", "usb-camera",
		"--station-ip", stationIP,
		"--gateway-ip", "192.168.90.10",
		"--port", strconv.Itoa(port),
		"--device", "/dev/video9876",
	}, "physical")
	if err == nil || !strings.Contains(err.Error(), "video device is unavailable") {
		t.Fatalf("unavailable USB camera error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(configRoot, "usb-camera")); !os.IsNotExist(err) {
		t.Fatalf("failed USB camera validation created configuration: %v", err)
	}
}

func TestCameraDirectoryPermissionsRequireTheManagedGroup(t *testing.T) {
	oldGroup := cameraServiceGroupID
	t.Cleanup(func() { cameraServiceGroupID = oldGroup })
	cameraServiceGroupID = func() int { return -1 }
	if err := setCameraReadPermissions(t.TempDir(), 0750); err == nil || !strings.Contains(err.Error(), "service group") {
		t.Fatalf("missing service group error = %v", err)
	}
}

func prepareCameraOperator(t *testing.T) (stationIP string, port int, sourceFile string, mediaMTX string) {
	t.Helper()
	oldConfigRoot, oldUnitRoot := configRoot, unitRoot
	oldSystemdRuntimeDir, oldRequireRoot := systemdRuntimeDir, requireCameraAdministrator
	oldGroupID, oldChown, oldSystemctl := cameraServiceGroupID, chownCameraPath, runSystemctl
	root := t.TempDir()
	configRoot = filepath.Join(root, "cameras")
	unitRoot = filepath.Join(root, "units")
	systemdRuntimeDir = filepath.Join(root, "systemd")
	for _, dir := range []string{configRoot, unitRoot, systemdRuntimeDir} {
		if err := os.MkdirAll(dir, 0750); err != nil {
			t.Fatal(err)
		}
	}
	requireCameraAdministrator = func() bool { return true }
	cameraServiceGroupID = func() int { return os.Getgid() }
	chownCameraPath = func(path string, gid int) error { return os.Chown(path, os.Getuid(), gid) }
	runSystemctl = func(...string) error { return nil }
	t.Cleanup(func() {
		configRoot, unitRoot = oldConfigRoot, oldUnitRoot
		systemdRuntimeDir, requireCameraAdministrator = oldSystemdRuntimeDir, oldRequireRoot
		cameraServiceGroupID, chownCameraPath, runSystemctl = oldGroupID, oldChown, oldSystemctl
	})

	stationIP = privateIPv4ForCameraTest(t)
	probe, err := net.Listen("tcp4", net.JoinHostPort(stationIP, "0"))
	if err != nil {
		t.Fatal(err)
	}
	port = probe.Addr().(*net.TCPAddr).Port
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	sourceFile = filepath.Join(root, "camera-source.txt")
	if err := os.WriteFile(sourceFile, []byte("rtsp://camera:camera-password@192.168.90.4:554/main"), 0600); err != nil {
		t.Fatal(err)
	}
	mediaMTX = filepath.Join(root, "mediamtx")
	if err := os.WriteFile(mediaMTX, []byte("fixture media relay binary"), 0755); err != nil {
		t.Fatal(err)
	}
	return stationIP, port, sourceFile, mediaMTX
}

func privateIPv4ForCameraTest(t *testing.T) string {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, iface := range interfaces {
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			prefix, err := netip.ParsePrefix(address.String())
			if err == nil && prefix.Addr().Is4() && prefix.Addr().IsPrivate() {
				return prefix.Addr().String()
			}
		}
	}
	t.Skip("no private IPv4 interface is available for the camera relay integration test")
	return ""
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestCopyExecutablePreservesExistingTrustedBinary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mediamtx")
	if err := os.WriteFile(path, []byte("trusted binary"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := copyExecutable(path, strings.NewReader("replacement")); err == nil {
		t.Fatal("copy unexpectedly overwrote an existing executable")
	}
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != "trusted binary" {
		t.Fatalf("existing executable changed: %q, %v", contents, err)
	}
}

func TestRemoveFilesReportsUnexpectedDirectoryContents(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "unmanaged.txt"), []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := removeFiles(dir); err == nil {
		t.Fatal("camera removal silently removed an unmanaged file")
	}
	if _, err := os.Stat(filepath.Join(dir, "unmanaged.txt")); err != nil {
		t.Fatalf("unexpected file was removed: %v", err)
	}
}

func TestCameraCatalogFiltersMalformedSourcesAndEnforcesItsLimit(t *testing.T) {
	oldRoot := configRoot
	configRoot = t.TempDir()
	t.Cleanup(func() { configRoot = oldRoot })
	valid := "  cam-workbench-low:\n    source: rtsp://gateway:fixture-reader@192.168.10.32:8554/cam-workbench-low\n"
	if err := writeTestSource("workbench", valid); err != nil {
		t.Fatal(err)
	}
	if err := writeTestSource("high-only", "  cam-high-only-high:\n    source: rtsp://gateway:fixture-reader@192.168.10.32:8554/cam-high-only-high\n"); err != nil {
		t.Fatal(err)
	}
	if err := writeTestSource("duplicate", strings.ReplaceAll(valid, "workbench", "duplicate")+strings.ReplaceAll(valid, "workbench", "duplicate")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(configRoot, "bad id"), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "plain-file"), []byte("ignored"), 0600); err != nil {
		t.Fatal(err)
	}
	entries, err := cameraCatalog()
	if err != nil || len(entries) != 1 || entries[0].ID != "workbench" {
		t.Fatalf("catalog entries = %#v, error = %v", entries, err)
	}

	configRoot = t.TempDir()
	for i := 0; i < 65; i++ {
		id := fmt.Sprintf("camera-%02d", i)
		content := strings.ReplaceAll(valid, "workbench", id)
		if err := writeTestSource(id, content); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cameraCatalog(); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversized camera catalog error = %v", err)
	}
}

func TestCameraCatalogAndExportRejectSymlinkedOrOversizedFiles(t *testing.T) {
	root := t.TempDir()
	oldRoot := configRoot
	configRoot = filepath.Join(root, "cameras")
	t.Cleanup(func() { configRoot = oldRoot })
	if err := os.Mkdir(configRoot, 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(configRoot, "linked"), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "outside.yml"), filepath.Join(configRoot, "linked", "gateway-source.yml")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPublishedSource([]string{"export", "linked"}, "physical"); err == nil {
		t.Fatal("camera export followed a symlinked source file")
	}

	if err := os.Mkdir(filepath.Join(configRoot, "large"), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "large", "gateway-source.yml"), []byte(strings.Repeat("x", 16385)), 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPublishedSource([]string{"export", "large"}, "physical"); err == nil {
		t.Fatal("camera export accepted an oversized source file")
	}

	linkedRoot := filepath.Join(root, "linked-root")
	if err := os.Symlink(configRoot, linkedRoot); err != nil {
		t.Fatal(err)
	}
	configRoot = linkedRoot
	if _, err := ReadPublishedSource([]string{"catalog"}, "physical"); err == nil {
		t.Fatal("camera catalog followed a symlinked configuration root")
	}
}

func TestRunStatusStartAndStopDelegateOnlyConfiguredCameraUnit(t *testing.T) {
	_, _, _, _ = prepareCameraOperator(t)
	cameraDir := filepath.Join(configRoot, "scope-camera")
	if err := os.Mkdir(cameraDir, 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cameraDir, "mediamtx.yml"), []byte("configured"), 0600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	runSystemctl = func(args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		return nil
	}
	for _, action := range []string{"status", "start", "stop"} {
		if err := Run([]string{action, "scope-camera"}, "physical"); err != nil {
			t.Errorf("camera %s failed: %v", action, err)
		}
	}
	want := []string{
		"status --no-pager --lines=0 " + unitPrefix + "scope-camera.service",
		"enable --now " + unitPrefix + "scope-camera.service",
		"disable --now " + unitPrefix + "scope-camera.service",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("systemd calls = %v, want %v", calls, want)
	}
	if err := Run([]string{"start", "missing-camera"}, "physical"); err == nil {
		t.Fatal("unconfigured camera was started")
	}
}

func TestRunRefusesCameraManagementWithoutAdministratorAndOnFmuOnlyProfile(t *testing.T) {
	oldRequireRoot := requireCameraAdministrator
	t.Cleanup(func() { requireCameraAdministrator = oldRequireRoot })
	requireCameraAdministrator = func() bool { return false }
	if err := Run([]string{"status", "bench"}, "physical"); err == nil || !strings.Contains(err.Error(), "administrator") {
		t.Fatalf("non-admin camera command error = %v", err)
	}
	requireCameraAdministrator = func() bool { return true }
	if err := Run([]string{"configure-ip", "bench"}, "fmu-only"); err == nil || !strings.Contains(err.Error(), "physical") {
		t.Fatalf("FMU-only camera configuration error = %v", err)
	}
}

func TestCameraGroupIDRejectsLookupAndMalformedGroupData(t *testing.T) {
	oldLookup := lookupLabstationGroup
	t.Cleanup(func() { lookupLabstationGroup = oldLookup })
	lookupLabstationGroup = func(name string) (*user.Group, error) {
		if name != "labstation" {
			t.Fatalf("looked up unexpected group %q", name)
		}
		return nil, errors.New("group absent")
	}
	if got := cameraGroupID(); got != -1 {
		t.Fatalf("missing group ID = %d, want -1", got)
	}
	lookupLabstationGroup = func(string) (*user.Group, error) { return &user.Group{Gid: "not-a-number"}, nil }
	if got := cameraGroupID(); got != -1 {
		t.Fatalf("malformed group ID = %d, want -1", got)
	}
	lookupLabstationGroup = func(string) (*user.Group, error) { return &user.Group{Gid: "2371"}, nil }
	if got := cameraGroupID(); got != 2371 {
		t.Fatalf("valid group ID = %d, want 2371", got)
	}
}

func TestSystemctlCommandUsesConfiguredExecutableAndReportsFailure(t *testing.T) {
	oldSystemctl, oldBinary := runSystemctl, systemctlBinary
	t.Cleanup(func() { runSystemctl, systemctlBinary = oldSystemctl, oldBinary })
	capture := filepath.Join(t.TempDir(), "args.txt")
	systemctlBinary = filepath.Join(t.TempDir(), "systemctl")
	if err := os.WriteFile(systemctlBinary, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > "+capture+"\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	runSystemctl = runSystemctlCommand
	if err := systemctl("status", "--no-pager", "camera.service"); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(capture)
	if err != nil || string(args) != "status\n--no-pager\ncamera.service\n" {
		t.Fatalf("systemctl args = %q, error = %v", args, err)
	}
	if err := os.WriteFile(systemctlBinary, []byte("#!/bin/sh\necho denied >&2\nexit 7\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := systemctl("disable", "camera.service"); err == nil || !strings.Contains(err.Error(), "systemctl disable camera.service") {
		t.Fatalf("systemctl failure = %v", err)
	}
}

func TestWaitForListenerTimesOutPromptlyAndChecksServiceState(t *testing.T) {
	oldTimeout, oldPoll, oldSystemctl := cameraStartupTimeout, cameraStartupPollInterval, runSystemctl
	t.Cleanup(func() {
		cameraStartupTimeout, cameraStartupPollInterval, runSystemctl = oldTimeout, oldPoll, oldSystemctl
	})
	cameraStartupTimeout = 0
	if err := waitForListener("camera.service", "192.0.2.1", "8554"); err == nil || !strings.Contains(err.Error(), "did not start") {
		t.Fatalf("listener timeout error = %v", err)
	}

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cameraStartupTimeout = time.Second
	runSystemctl = func(args ...string) error {
		if strings.Join(args, " ") != "is-active --quiet camera.service" {
			t.Fatalf("unexpected readiness command: %v", args)
		}
		return errors.New("service inactive")
	}
	if err := waitForListener("camera.service", "127.0.0.1", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)); err == nil || !strings.Contains(err.Error(), "service inactive") {
		t.Fatalf("inactive service error = %v", err)
	}
}
