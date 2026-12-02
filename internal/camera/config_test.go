package camera

import (
	"encoding/json"
	"strings"
	"testing"
)

func testSettings() Settings {
	return Settings{
		ID: "workbench", Device: "/dev/v4l/by-id/usb-camera-video-index0",
		StationIP: "192.168.10.32", GatewayIP: "192.168.10.10",
		Port: 8554, Width: 640, Height: 360, FPS: 10, Kbps: 350,
	}
}

func TestSettingsRejectUnusableInputs(t *testing.T) {
	tests := map[string]func(*Settings){
		"path traversal":  func(s *Settings) { s.ID = "../camera" },
		"shell argument":  func(s *Settings) { s.Device = "/dev/video0;echo" },
		"public address":  func(s *Settings) { s.GatewayIP = "203.0.113.5" },
		"shared address":  func(s *Settings) { s.StationIP = s.GatewayIP },
		"odd width":       func(s *Settings) { s.Width = 641 },
		"privileged port": func(s *Settings) { s.Port = 554 },
	}
	for name, modify := range tests {
		t.Run(name, func(t *testing.T) {
			settings := testSettings()
			modify(&settings)
			if err := settings.validate(); err == nil {
				t.Fatal("invalid configuration was accepted")
			}
		})
	}
}

func TestRenderScopesOnDemandSourceAndExportsReaderOnly(t *testing.T) {
	settings := testSettings()
	if err := settings.validate(); err != nil {
		t.Fatal(err)
	}
	data, snippet, err := settings.render("fixture-publisher", "fixture-reader")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Users []mediaUser               `json:"authInternalUsers"`
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	const path = "cam-workbench-low"
	if len(config.Users) != 2 || config.Users[0].IPs[0] != "127.0.0.1" ||
		config.Users[0].Permissions[0] != (permission{"publish", path}) ||
		config.Users[1].IPs[0] != settings.GatewayIP ||
		config.Users[1].Permissions[0] != (permission{"read", path}) {
		t.Fatal("unexpected capture or reader permissions")
	}
	capture := config.Paths[path]
	command, _ := capture["runOnDemand"].(string)
	if len(config.Paths) != 1 || capture["overridePublisher"] != false ||
		capture["runOnDemandCloseAfter"] != "2s" || !strings.Contains(command, " -f v4l2 -i "+settings.Device) ||
		!strings.Contains(command, " -an ") || !strings.Contains(command, " -pix_fmt yuv420p ") ||
		strings.Contains(command, "fixture-reader") {
		t.Fatal("unexpected on-demand capture configuration")
	}
	want := "  cam-workbench-low:\n    source: rtsp://gateway:fixture-reader@192.168.10.32:8554/cam-workbench-low\n"
	if string(snippet) != want {
		t.Fatal("unexpected Gateway source export")
	}
}

func TestSystemdUnitUsesScopedDeviceNetworkAndCredentials(t *testing.T) {
	dir := "/etc/decentralabs/lab-station/cameras/workbench"
	unit := testSettings().renderUnit(dir, "")
	for _, line := range []string{
		"LoadCredential=mediamtx.yml:" + dir + "/mediamtx.yml",
		"BindReadOnlyPaths=" + dir + "/mediamtx:/run/labstation-mediamtx",
		"DynamicUser=yes",
		"DevicePolicy=closed",
		"DeviceAllow=char-video4linux rw",
		"IPAddressDeny=any",
		"IPAddressAllow=localhost 192.168.10.10/32",
	} {
		if !strings.Contains(unit, "\n"+line+"\n") {
			t.Errorf("missing unit setting %q", line)
		}
	}
}

func TestIPSourceRequiresPrivateEndpointAndKeepsCredentialsOutOfErrors(t *testing.T) {
	for _, invalid := range []string{
		"http://192.168.99.25/low", "rtsp://192.168.99.025/low",
		"rtsp://127.0.0.1/low", "rtsp://203.0.113.8/low", "rtsp://camera.local/low",
		"rtsp://192.168.99.25:0/low", "rtsp://192.168.99.25:99999/low",
		"rtsp://192.168.99.25:/low", "rtsp://192.168.99.25/low\nextra",
		"rtsp://192.168.99.25/low?$MTX_QUERY", "rtsp://user:fixture-secret@/low",
	} {
		if _, err := parseIPSource(invalid); err == nil || strings.Contains(err.Error(), "fixture-secret") {
			t.Fatalf("invalid RTSP input accepted or reflected in error")
		}
	}
	source, err := parseIPSource("\uFEFFrtsp://camera:fixture%40secret@192.168.99.25:554/low?stream=1\r\n")
	if err != nil || source.host != "192.168.99.25" || !strings.Contains(source.raw, "fixture%40secret") {
		t.Fatal("expected to preserve the escaped camera URL")
	}
}

func TestIPProfilesRejectWrongHostDuplicateAndFingerprintMismatch(t *testing.T) {
	settings := testSettings()
	low := ipSource{raw: "rtsp://192.168.99.25/low", host: "192.168.99.25", scheme: "rtsp"}
	other := ipSource{raw: "rtsp://192.168.99.26/high", host: "192.168.99.26", scheme: "rtsp"}
	station := ipSource{raw: "rtsp://192.168.10.32/low", host: settings.StationIP, scheme: "rtsp"}
	if settings.validateIPSources(low, low, "") == nil ||
		settings.validateIPSources(low, other, "") == nil ||
		settings.validateIPSources(station, ipSource{}, "") == nil ||
		settings.validateIPSources(low, ipSource{}, strings.Repeat("a", 64)) == nil {
		t.Fatal("invalid IP camera profiles were accepted")
	}
}

func TestRelayIPProfilesExposeOnlyStationAndGatewayCredential(t *testing.T) {
	settings := testSettings()
	low, _ := parseIPSource("rtsps://cam:fixture-secret@192.168.99.25:322/low")
	high, _ := parseIPSource("rtsps://cam:fixture-secret@192.168.99.25:322/high")
	fingerprint := strings.Repeat("A", 64)
	if err := settings.validateIPSources(low, high, fingerprint); err != nil {
		t.Fatal(err)
	}
	for _, optional := range []ipSource{{}, high} {
		data, export, err := settings.renderIP(low, optional, fingerprint, "gateway-fixture")
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			Address string                    `json:"rtspAddress"`
			Users   []mediaUser               `json:"authInternalUsers"`
			Paths   map[string]map[string]any `json:"paths"`
		}
		if err := json.Unmarshal(data, &config); err != nil {
			t.Fatal(err)
		}
		if config.Address != "192.168.10.32:8554" || len(config.Users) != 1 || config.Users[0].IPs[0] != settings.GatewayIP {
			t.Fatal("IP camera exposed on the wrong address or with unexpected permissions")
		}
		expected := map[string]string{"cam-workbench-low": low.raw}
		if optional.raw != "" {
			expected["cam-workbench-high"] = optional.raw
		}
		if len(config.Paths) != len(expected) || len(config.Users[0].Permissions) != len(expected) {
			t.Fatal("unexpected number of camera paths or permissions")
		}
		for _, permission := range config.Users[0].Permissions {
			if permission.Action != "read" || expected[permission.Path] == "" {
				t.Fatal("unexpected permission")
			}
		}
		for name, upstream := range expected {
			path := config.Paths[name]
			if path["source"] != upstream || path["sourceOnDemand"] != true ||
				path["rtspTransport"] != "tcp" || path["sourceFingerprint"] != strings.ToLower(fingerprint) ||
				path["runOnDemand"] != nil {
				t.Fatal("IP relay should pull the camera on demand without launching a capture process")
			}
		}
		snippet := string(export)
		if strings.Contains(snippet, low.host) || strings.Contains(snippet, "fixture-secret") ||
			strings.Count(snippet, "rtsp://gateway:gateway-fixture@192.168.10.32:8554/") != len(expected) {
			t.Fatal("unexpected source or credentials in the Gateway export")
		}
	}

	unit := settings.renderUnit("/etc/decentralabs/lab-station/cameras/workbench", low.host)
	if !strings.Contains(unit, "IPAddressAllow=localhost 192.168.10.10/32 192.168.10.32/32 192.168.99.25/32") ||
		strings.Contains(unit, "SupplementaryGroups=video") || strings.Contains(unit, "DeviceAllow=") ||
		strings.Contains(unit, "fixture-secret") {
		t.Fatal("IP relay should require camera network access and no capture device")
	}
}
