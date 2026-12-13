package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/decentralabs/lab-station-linux/internal/config"
	"github.com/decentralabs/lab-station-linux/internal/gatewaynetwork"
)

func TestConfigureNetworkCheckDiscoversAndValidatesGatewaySources(t *testing.T) {
	oldFetch, oldRoute, oldXRDPPath := fetchStationNetworkDocument, verifyStationRoute, xrdpConfigPath
	t.Cleanup(func() {
		fetchStationNetworkDocument, verifyStationRoute, xrdpConfigPath = oldFetch, oldRoute, oldXRDPPath
	})

	calls := []string{}
	fetchStationNetworkDocument = func(address string) (gatewaynetwork.Document, error) {
		if address != "https://gateway.example" {
			t.Fatalf("Gateway URL = %q", address)
		}
		return gatewaynetwork.Document{
			OpsWorkerSourceIP: "10.192.38.242", GuacdSourceIP: "10.192.38.241",
			ObservedStationIP: "10.192.38.20",
		}, nil
	}
	verifyStationRoute = func(source, observed string) error {
		calls = append(calls, source+"/"+observed)
		return nil
	}
	xrdpConfigPath = filepath.Join(t.TempDir(), "xrdp.ini")
	if err := os.WriteFile(xrdpConfigPath, []byte("[Globals]\nport=3391\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Profile = "hybrid"
	cfg.ManagementPort = 2222
	cfg.GatewayConfigURL = "https://gateway.example"

	if err := ConfigureNetwork(cfg, []string{"check"}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "10.192.38.242/10.192.38.20,10.192.38.241/10.192.38.20" {
		t.Fatalf("route checks = %v", calls)
	}
}

func TestConfigureNetworkManualSourcesSkipGatewayLookupAndValidateAddresses(t *testing.T) {
	oldFetch, oldRoute, oldXRDPPath := fetchStationNetworkDocument, verifyStationRoute, xrdpConfigPath
	t.Cleanup(func() {
		fetchStationNetworkDocument, verifyStationRoute, xrdpConfigPath = oldFetch, oldRoute, oldXRDPPath
	})
	fetchStationNetworkDocument = func(string) (gatewaynetwork.Document, error) {
		t.Fatal("explicit source addresses must not trigger Gateway lookup")
		return gatewaynetwork.Document{}, nil
	}
	verifyStationRoute = func(string, string) error {
		t.Fatal("manual sources do not require discovered route check")
		return nil
	}
	xrdpConfigPath = filepath.Join(t.TempDir(), "xrdp.ini")
	if err := os.WriteFile(xrdpConfigPath, []byte("[Globals]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Profile = "dedicated"
	cfg.ManagementPort = 2222
	if err := ConfigureNetwork(cfg, []string{"check", "--ssh-source", "10.192.38.242", "--rdp-source", "10.192.38.241"}); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureNetwork(cfg, []string{"check", "--ssh-source", "8.8.8.8", "--rdp-source", "10.192.38.241"}); err == nil {
		t.Fatal("public SSH source was accepted")
	}
}

func TestConfigureNetworkFmuOnlyNeedsOnlySSHSource(t *testing.T) {
	oldFetch, oldRoute := fetchStationNetworkDocument, verifyStationRoute
	t.Cleanup(func() { fetchStationNetworkDocument, verifyStationRoute = oldFetch, oldRoute })
	fetchStationNetworkDocument = func(string) (gatewaynetwork.Document, error) {
		return gatewaynetwork.Document{OpsWorkerSourceIP: "10.192.38.242", ObservedStationIP: "10.192.38.20"}, nil
	}
	checked := ""
	verifyStationRoute = func(source, observed string) error { checked = source + "/" + observed; return nil }
	cfg := config.Defaults()
	cfg.Profile = "fmu-only"
	cfg.GatewayConfigURL = "https://gateway.example"
	if err := ConfigureNetwork(cfg, []string{"check"}); err != nil {
		t.Fatal(err)
	}
	if checked != "10.192.38.242/10.192.38.20" {
		t.Fatalf("FMU-only route check = %q", checked)
	}
}

func TestXrdpTCPPortReadsOnlyOneGlobalPortAndRejectsAmbiguousValues(t *testing.T) {
	oldPath := xrdpConfigPath
	t.Cleanup(func() { xrdpConfigPath = oldPath })
	path := filepath.Join(t.TempDir(), "xrdp.ini")
	xrdpConfigPath = path
	for _, test := range []struct {
		name string
		text string
		want int
		bad  bool
	}{
		{name: "default and non-global port", text: "[Globals]\n; port=4444\n[Logging]\nport=4445\n", want: 3389},
		{name: "configured port", text: "[Globals]\nport=3390\n[Logging]\nport=3391\n", want: 3390},
		{name: "duplicate", text: "[Globals]\nport=3390\nport=3391\n", bad: true},
		{name: "invalid", text: "[Globals]\nport=not-a-port\n", bad: true},
		{name: "out of range", text: "[Globals]\nport=65536\n", bad: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(test.text), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := xrdpTCPPort()
			if test.bad && err == nil {
				t.Fatalf("xrdpTCPPort() = %d, want error", got)
			}
			if !test.bad && (err != nil || got != test.want) {
				t.Fatalf("xrdpTCPPort() = %d, %v; want %d", got, err, test.want)
			}
		})
	}
}

func TestSetSSHSourceScopesOnlyTheManagedKeyAndCanClearIt(t *testing.T) {
	oldSourcePath, oldHome := sshSourcePath, labstationOpsHomePath
	t.Cleanup(func() { sshSourcePath, labstationOpsHomePath = oldSourcePath, oldHome })
	root := t.TempDir()
	sshSourcePath = filepath.Join(root, "gateway-ssh-source")
	labstationOpsHomePath = filepath.Join(root, "ops-home")
	key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey test"

	if err := setSSHSource(key, "10.192.38.242"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(labstationOpsHomePath, ".ssh", "authorized_keys")
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(first), `,from="10.192.38.242" `) || !strings.Contains(string(first), key) {
		t.Fatalf("managed key source restriction = %q", first)
	}

	if err := setSSHSource(key, ""); err != nil {
		t.Fatal(err)
	}
	cleared, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cleared), "from=") || strings.Contains(string(cleared), "10.192.38.242") {
		t.Fatalf("cleared SSH key retained a source restriction: %q", cleared)
	}
	if _, err := os.Stat(sshSourcePath); !os.IsNotExist(err) {
		t.Fatalf("SSH source file remains after clear: %v", err)
	}
}

func TestSetSSHSourceRollsBackWhenAuthorizedKeyCannotBeWritten(t *testing.T) {
	oldSourcePath, oldHome := sshSourcePath, labstationOpsHomePath
	t.Cleanup(func() { sshSourcePath, labstationOpsHomePath = oldSourcePath, oldHome })
	root := t.TempDir()
	sshSourcePath = filepath.Join(root, "gateway-ssh-source")
	labstationOpsHomePath = filepath.Join(root, "ops-home-file")
	if err := os.WriteFile(labstationOpsHomePath, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := setSSHSource("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey test", "10.192.38.242"); err == nil {
		t.Fatal("SSH source update succeeded despite an invalid ops home")
	}
	if _, err := os.Stat(sshSourcePath); !os.IsNotExist(err) {
		t.Fatalf("SSH source update was not rolled back: %v", err)
	}
}

func TestRenderRDPRulesUsesAnIsolatedScopedPortTable(t *testing.T) {
	rules := renderRDPRules(3391, "10.192.38.241")
	for _, expected := range []string{
		"add table inet decentralabs_labstation_rdp",
		"delete table inet decentralabs_labstation_rdp",
		"tcp dport 3391 iifname \"lo\" return",
		"tcp dport 3391 ip saddr 10.192.38.241 return",
		"tcp dport 3391 drop",
	} {
		if !strings.Contains(rules, expected) {
			t.Errorf("RDP scope is missing %q in:\n%s", expected, rules)
		}
	}
	if strings.Contains(rules, "hook input priority filter; policy drop") {
		t.Fatal("RDP scope must not change the host-wide input policy")
	}
}

func TestCheckStationRouteRejectsInvalidOrSelfPeerBeforeNetworkDial(t *testing.T) {
	for _, test := range []struct {
		source   string
		observed string
	}{
		{source: "8.8.8.8", observed: "10.192.38.20"},
		{source: "10.192.38.241", observed: "10.192.38.241"},
		{source: "10.192.38.241", observed: "invalid"},
	} {
		if err := checkStationRoute(test.source, test.observed); err == nil {
			t.Errorf("checkStationRoute(%q, %q) succeeded", test.source, test.observed)
		}
	}
}

func TestRouteCheckFailureIsReturnedToOperator(t *testing.T) {
	oldFetch, oldRoute, oldXRDPPath := fetchStationNetworkDocument, verifyStationRoute, xrdpConfigPath
	t.Cleanup(func() {
		fetchStationNetworkDocument, verifyStationRoute, xrdpConfigPath = oldFetch, oldRoute, oldXRDPPath
	})
	fetchStationNetworkDocument = func(string) (gatewaynetwork.Document, error) {
		return gatewaynetwork.Document{OpsWorkerSourceIP: "10.192.38.242", GuacdSourceIP: "10.192.38.241", ObservedStationIP: "10.192.38.20"}, nil
	}
	verifyStationRoute = func(source, _ string) error {
		if source == "10.192.38.242" {
			return errors.New("route differs")
		}
		return nil
	}
	xrdpConfigPath = filepath.Join(t.TempDir(), "xrdp.ini")
	if err := os.WriteFile(xrdpConfigPath, []byte("[Globals]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Defaults()
	cfg.Profile = "hybrid"
	cfg.GatewayConfigURL = "https://gateway.example"
	err := ConfigureNetwork(cfg, []string{"check"})
	if err == nil || !strings.Contains(err.Error(), "route differs") {
		t.Fatalf("route failure = %v", err)
	}
}
