package agent

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/decentralabs/lab-station-linux/internal/config"
	"github.com/decentralabs/lab-station-linux/internal/gatewaynetwork"
	"github.com/decentralabs/lab-station-linux/internal/host"
)

type networkTestSupervisor string

func (s networkTestSupervisor) Name() string                      { return string(s) }
func (networkTestSupervisor) Available() bool                     { return true }
func (networkTestSupervisor) ServiceState(string) (string, error) { return "active", nil }
func (networkTestSupervisor) ServiceAction(string, string) error  { return nil }

type networkTestRouteConnection struct {
	local net.Addr
}

func (c networkTestRouteConnection) LocalAddr() net.Addr { return c.local }
func (networkTestRouteConnection) Close() error          { return nil }

func preserveNetworkTestState(t *testing.T) {
	t.Helper()
	oldSourcePath, oldRulesPath := sshSourcePath, rdpRulesPath
	oldLockPath, oldXRDPPath := networkLockPath, xrdpConfigPath
	oldSystemdPath, oldOpenRCPath := systemdNetworkUnitPath, openRCNetworkUnitPath
	oldHome := labstationOpsHomePath
	oldRun, oldOutput := networkCommandRun, networkCommandOutput
	oldFirewallCheck, oldLookPath := networkFirewallCheck, networkCommandLookPath
	oldSupervisor := networkDetectSupervisor
	t.Cleanup(func() {
		sshSourcePath, rdpRulesPath = oldSourcePath, oldRulesPath
		networkLockPath, xrdpConfigPath = oldLockPath, oldXRDPPath
		systemdNetworkUnitPath, openRCNetworkUnitPath = oldSystemdPath, oldOpenRCPath
		labstationOpsHomePath = oldHome
		networkCommandRun, networkCommandOutput = oldRun, oldOutput
		networkFirewallCheck, networkCommandLookPath = oldFirewallCheck, oldLookPath
		networkDetectSupervisor = oldSupervisor
	})
}

func setNetworkTestPaths(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	sshSourcePath = filepath.Join(root, "gateway-ssh-source")
	rdpRulesPath = filepath.Join(root, "gateway-rdp.nft")
	networkLockPath = filepath.Join(root, "network.lock")
	xrdpConfigPath = filepath.Join(root, "xrdp.ini")
	systemdNetworkUnitPath = filepath.Join(root, "systemd", networkUnit+".service")
	openRCNetworkUnitPath = filepath.Join(root, "openrc", networkUnit)
	labstationOpsHomePath = filepath.Join(root, "ops-home")
	return root
}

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

func TestConfigureNetworkRejectsInvalidActionsAndArguments(t *testing.T) {
	cfg := config.Defaults()
	for _, args := range [][]string{
		nil,
		{"unknown"},
		{"check", "--unknown-flag"},
		{"check", "unexpected"},
	} {
		if err := ConfigureNetwork(cfg, args); err == nil {
			t.Errorf("ConfigureNetwork(%v) unexpectedly succeeded", args)
		}
	}

	cfg.Profile = "fmu-only"
	if err := ConfigureNetwork(cfg, []string{"check", "--ssh-source", "10.192.38.242", "--rdp-source", "10.192.38.241"}); err == nil || !strings.Contains(err.Error(), "does not use XRDP") {
		t.Fatalf("FMU-only RDP source error = %v", err)
	}
}

func TestConfigureNetworkReportsDiscoveryAndPortConflicts(t *testing.T) {
	oldFetch, oldRoute, oldXRDPPath := fetchStationNetworkDocument, verifyStationRoute, xrdpConfigPath
	t.Cleanup(func() {
		fetchStationNetworkDocument, verifyStationRoute, xrdpConfigPath = oldFetch, oldRoute, oldXRDPPath
	})
	fetchStationNetworkDocument = func(string) (gatewaynetwork.Document, error) {
		return gatewaynetwork.Document{}, errors.New("Gateway unavailable")
	}
	cfg := config.Defaults()
	cfg.Profile = "hybrid"
	cfg.GatewayConfigURL = "https://gateway.example"
	if err := ConfigureNetwork(cfg, []string{"check"}); err == nil || !strings.Contains(err.Error(), "Gateway unavailable") {
		t.Fatalf("Gateway discovery error = %v", err)
	}

	fetchStationNetworkDocument = func(string) (gatewaynetwork.Document, error) {
		return gatewaynetwork.Document{
			OpsWorkerSourceIP: "10.192.38.242", GuacdSourceIP: "10.192.38.241",
			ObservedStationIP: "10.192.38.20",
		}, nil
	}
	verifyStationRoute = func(string, string) error { return nil }
	xrdpConfigPath = filepath.Join(t.TempDir(), "xrdp.ini")
	if err := os.WriteFile(xrdpConfigPath, []byte("[Globals]\nport=2222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.ManagementPort = 2222
	if err := ConfigureNetwork(cfg, []string{"check"}); err == nil || !strings.Contains(err.Error(), "cannot share the same managed port") {
		t.Fatalf("SSH/XRDP port collision error = %v", err)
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

func TestCheckStationRouteRequiresTheSelectedLocalAddressToMatchGatewayObservation(t *testing.T) {
	oldDial := dialStationRoute
	t.Cleanup(func() { dialStationRoute = oldDial })
	dialStationRoute = func(peer netip.AddrPort) (stationRouteConnection, error) {
		if peer != netip.MustParseAddrPort("10.192.38.241:9") {
			t.Fatalf("route peer = %s", peer)
		}
		return networkTestRouteConnection{local: &net.UDPAddr{IP: net.ParseIP("10.192.38.20"), Port: 40000}}, nil
	}
	if err := checkStationRoute("10.192.38.241", "10.192.38.20"); err != nil {
		t.Fatalf("matching route was rejected: %v", err)
	}

	dialStationRoute = func(netip.AddrPort) (stationRouteConnection, error) {
		return networkTestRouteConnection{local: &net.UDPAddr{IP: net.ParseIP("10.192.38.21"), Port: 40000}}, nil
	}
	if err := checkStationRoute("10.192.38.241", "10.192.38.20"); err == nil || !strings.Contains(err.Error(), "local route uses") {
		t.Fatalf("mismatched local route error = %v", err)
	}

	dialStationRoute = func(netip.AddrPort) (stationRouteConnection, error) {
		return nil, errors.New("route unavailable")
	}
	if err := checkStationRoute("10.192.38.241", "10.192.38.20"); err == nil || !strings.Contains(err.Error(), "no local route") {
		t.Fatalf("unavailable route error = %v", err)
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

func TestWithNetworkLockRunsOneActionAndRejectsConcurrentChanges(t *testing.T) {
	preserveNetworkTestState(t)
	networkLockPath = filepath.Join(t.TempDir(), "network.lock")
	called := false
	err := withNetworkLock(func() error {
		called = true
		if nested := withNetworkLock(func() error { return nil }); nested == nil || !strings.Contains(nested.Error(), "already running") {
			return fmt.Errorf("nested lock result = %v", nested)
		}
		return nil
	})
	if err != nil || !called {
		t.Fatalf("withNetworkLock() = %v, action called = %t", err, called)
	}
}

func TestApplyNetworkScopesPersistsSSHAndXRDPScopesForBothSupervisors(t *testing.T) {
	for _, manager := range []string{"systemd", "openrc"} {
		t.Run(manager, func(t *testing.T) {
			preserveNetworkTestState(t)
			setNetworkTestPaths(t)
			var commands []string
			networkCommandRun = func(name string, args ...string) error {
				commands = append(commands, strings.Join(append([]string{name}, args...), " "))
				return nil
			}
			networkFirewallCheck = func(rules string) ([]byte, error) {
				if rules != "nft rules" {
					t.Fatalf("firewall validation rules = %q", rules)
				}
				return nil, nil
			}
			networkCommandLookPath = func(string) (string, error) { return "/usr/sbin/nft", nil }
			networkDetectSupervisor = func() host.Supervisor { return networkTestSupervisor(manager) }

			cfg := config.Defaults()
			cfg.ManagementPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey test"
			if err := applyNetworkScopes(cfg, "10.192.38.242", "nft rules"); err != nil {
				t.Fatal(err)
			}
			source, err := os.ReadFile(sshSourcePath)
			if err != nil || string(source) != "10.192.38.242\n" {
				t.Fatalf("managed SSH source = %q, %v", source, err)
			}
			rules, err := os.ReadFile(rdpRulesPath)
			if err != nil || string(rules) != "nft rules" {
				t.Fatalf("managed XRDP rules = %q, %v", rules, err)
			}
			key, err := os.ReadFile(filepath.Join(labstationOpsHomePath, ".ssh", "authorized_keys"))
			if err != nil || !strings.Contains(string(key), `,from="10.192.38.242" `) {
				t.Fatalf("Gateway key source scope = %q, %v", key, err)
			}
			if manager == "systemd" && !strings.Contains(strings.Join(commands, "\n"), "systemctl daemon-reload") {
				t.Fatalf("systemd commands = %v", commands)
			}
			if manager == "openrc" && !strings.Contains(strings.Join(commands, "\n"), "rc-service "+networkUnit+" restart") {
				t.Fatalf("OpenRC commands = %v", commands)
			}
		})
	}
}

func TestApplyNetworkScopesRollsBackSSHWhenXRDPSetupFails(t *testing.T) {
	preserveNetworkTestState(t)
	setNetworkTestPaths(t)
	networkFirewallCheck = func(string) ([]byte, error) { return nil, nil }
	networkCommandLookPath = func(string) (string, error) { return "", errors.New("not installed") }

	cfg := config.Defaults()
	cfg.ManagementPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey test"
	err := applyNetworkScopes(cfg, "10.192.38.242", "nft rules")
	if err == nil || !strings.Contains(err.Error(), "nftables must be installed") {
		t.Fatalf("applyNetworkScopes() error = %v", err)
	}
	if _, err := os.Stat(sshSourcePath); !os.IsNotExist(err) {
		t.Fatalf("SSH source was not rolled back: %v", err)
	}
}

func TestApplyNetworkScopesStopsWhenNftablesValidationFails(t *testing.T) {
	preserveNetworkTestState(t)
	setNetworkTestPaths(t)
	networkFirewallCheck = func(string) ([]byte, error) { return []byte("bad rule"), errors.New("invalid") }
	cfg := config.Defaults()
	cfg.ManagementPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey test"
	if err := applyNetworkScopes(cfg, "10.192.38.242", "bad nft rules"); err == nil || !strings.Contains(err.Error(), "bad rule") {
		t.Fatalf("applyNetworkScopes() validation error = %v", err)
	}
	if _, err := os.Stat(sshSourcePath); !os.IsNotExist(err) {
		t.Fatalf("SSH scope changed before nftables validation: %v", err)
	}
}

func TestCheckRDPFirewallIncludesValidationOutput(t *testing.T) {
	preserveNetworkTestState(t)
	networkFirewallCheck = func(rules string) ([]byte, error) {
		if rules != "invalid rules" {
			t.Fatalf("firewall validation rules = %q", rules)
		}
		return []byte("syntax error near rule"), errors.New("exit status 1")
	}
	err := checkRDPFirewall("invalid rules")
	if err == nil || !strings.Contains(err.Error(), "syntax error near rule") {
		t.Fatalf("checkRDPFirewall() error = %v", err)
	}
}

func TestInstallRDPFirewallRejectsMissingNFTAndUnsupportedSupervisor(t *testing.T) {
	t.Run("missing nft", func(t *testing.T) {
		preserveNetworkTestState(t)
		networkCommandLookPath = func(string) (string, error) { return "", errors.New("missing") }
		if err := installRDPFirewall("rules"); err == nil || !strings.Contains(err.Error(), "nftables must be installed") {
			t.Fatalf("installRDPFirewall() error = %v", err)
		}
	})
	t.Run("unsupported supervisor", func(t *testing.T) {
		preserveNetworkTestState(t)
		networkCommandLookPath = func(string) (string, error) { return "/usr/sbin/nft", nil }
		networkDetectSupervisor = func() host.Supervisor { return nil }
		if err := installRDPFirewall("rules"); err == nil || !strings.Contains(err.Error(), "requires systemd or OpenRC") {
			t.Fatalf("installRDPFirewall() error = %v", err)
		}
	})
}

func TestInstallRDPFirewallRollsBackOnServiceManagerFailures(t *testing.T) {
	t.Run("systemd enable failure restores rules", func(t *testing.T) {
		preserveNetworkTestState(t)
		setNetworkTestPaths(t)
		networkCommandLookPath = func(string) (string, error) { return "/usr/sbin/nft", nil }
		networkDetectSupervisor = func() host.Supervisor { return networkTestSupervisor("systemd") }
		networkCommandRun = func(name string, args ...string) error {
			if name == "systemctl" && len(args) > 0 && args[0] == "enable" {
				return errors.New("enable failed")
			}
			return nil
		}
		err := installRDPFirewall("new rules")
		if err == nil || !strings.Contains(err.Error(), "enable failed") {
			t.Fatalf("installRDPFirewall() error = %v", err)
		}
		if _, err := os.Stat(rdpRulesPath); !os.IsNotExist(err) {
			t.Fatalf("failed install left XRDP rules in place: %v", err)
		}
	})

	t.Run("OpenRC registration failure is returned", func(t *testing.T) {
		preserveNetworkTestState(t)
		setNetworkTestPaths(t)
		networkCommandLookPath = func(string) (string, error) { return "/usr/sbin/nft", nil }
		networkDetectSupervisor = func() host.Supervisor { return networkTestSupervisor("openrc") }
		networkCommandRun = func(name string, args ...string) error {
			if name == "rc-update" && len(args) > 0 && args[0] == "add" {
				return errors.New("registration failed")
			}
			return nil
		}
		err := installRDPFirewall("new rules")
		if err == nil || !strings.Contains(err.Error(), "registration failed") {
			t.Fatalf("installRDPFirewall() error = %v", err)
		}
	})
}

func TestClearNetworkScopesProtectsModifiedRulesAndRemovesOwnedScopes(t *testing.T) {
	t.Run("modified rules are preserved", func(t *testing.T) {
		preserveNetworkTestState(t)
		setNetworkTestPaths(t)
		if err := os.WriteFile(rdpRulesPath, []byte("changed"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(rdpRulesPath+".sha256", []byte("not-the-current-digest"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := clearNetworkScopes(config.Defaults()); err == nil || !strings.Contains(err.Error(), "modified outside Lab Station") {
			t.Fatalf("clearNetworkScopes() error = %v", err)
		}
	})

	for _, manager := range []string{"systemd", "openrc"} {
		t.Run(manager, func(t *testing.T) {
			preserveNetworkTestState(t)
			setNetworkTestPaths(t)
			rules := []byte("managed nft rules\n")
			if err := os.WriteFile(rdpRulesPath, rules, 0o600); err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(rules)
			if err := os.WriteFile(rdpRulesPath+".sha256", []byte(fmt.Sprintf("%x\n", digest)), 0o600); err != nil {
				t.Fatal(err)
			}
			key := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey test"
			if err := setSSHSource(key, "10.192.38.242"); err != nil {
				t.Fatal(err)
			}
			cfg := config.Defaults()
			cfg.ManagementPublicKey = key
			var commands []string
			networkDetectSupervisor = func() host.Supervisor { return networkTestSupervisor(manager) }
			networkCommandRun = func(name string, args ...string) error {
				commands = append(commands, strings.Join(append([]string{name}, args...), " "))
				return nil
			}
			if err := clearNetworkScopes(cfg); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(rdpRulesPath); !os.IsNotExist(err) {
				t.Fatalf("managed XRDP rules remain after clear: %v", err)
			}
			if _, err := os.Stat(sshSourcePath); !os.IsNotExist(err) {
				t.Fatalf("managed SSH source remains after clear: %v", err)
			}
			if len(commands) < 2 {
				t.Fatalf("scope cleanup commands = %v", commands)
			}
		})
	}
}

func TestClearNetworkScopesRejectsMissingSupervisorAndActiveRules(t *testing.T) {
	writeRules := func(t *testing.T) {
		t.Helper()
		rules := []byte("managed nft rules\n")
		if err := os.WriteFile(rdpRulesPath, rules, 0o600); err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(rules)
		if err := os.WriteFile(rdpRulesPath+".sha256", []byte(fmt.Sprintf("%x\n", digest)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("missing supervisor", func(t *testing.T) {
		preserveNetworkTestState(t)
		setNetworkTestPaths(t)
		writeRules(t)
		networkDetectSupervisor = func() host.Supervisor { return nil }
		if err := clearNetworkScopes(config.Defaults()); err == nil || !strings.Contains(err.Error(), "could not identify") {
			t.Fatalf("clearNetworkScopes() supervisor error = %v", err)
		}
	})

	t.Run("nftables table still exists", func(t *testing.T) {
		preserveNetworkTestState(t)
		setNetworkTestPaths(t)
		writeRules(t)
		networkDetectSupervisor = func() host.Supervisor { return networkTestSupervisor("systemd") }
		networkCommandRun = func(name string, args ...string) error {
			if name == "nft" && len(args) > 0 && args[0] == "delete" {
				return errors.New("delete failed")
			}
			return nil
		}
		networkCommandOutput = func(string, ...string) ([]byte, error) {
			return []byte("table inet decentralabs_labstation_rdp\n"), nil
		}
		if err := clearNetworkScopes(config.Defaults()); err == nil || !strings.Contains(err.Error(), "delete failed") {
			t.Fatalf("clearNetworkScopes() nftables error = %v", err)
		}
	})
}
