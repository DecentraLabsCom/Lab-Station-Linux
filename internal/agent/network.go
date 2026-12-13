package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/decentralabs/lab-station-linux/internal/config"
	"github.com/decentralabs/lab-station-linux/internal/gatewaynetwork"
	"github.com/decentralabs/lab-station-linux/internal/host"
)

var sshSourcePath = "/etc/decentralabs/lab-station/gateway-ssh-source"
var rdpRulesPath = "/etc/decentralabs/lab-station/gateway-rdp.nft"
var networkLockPath = "/run/decentralabs-labstation-network.lock"
var xrdpConfigPath = "/etc/xrdp/xrdp.ini"
var systemdNetworkUnitPath = "/etc/systemd/system/" + networkUnit + ".service"
var openRCNetworkUnitPath = "/etc/init.d/" + networkUnit

var fetchStationNetworkDocument = gatewaynetwork.Fetch
var verifyStationRoute = checkStationRoute

type stationRouteConnection interface {
	LocalAddr() net.Addr
	Close() error
}

var dialStationRoute = func(peer netip.AddrPort) (stationRouteConnection, error) {
	return net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(peer))
}
var networkCommandRun = func(name string, args ...string) error {
	return exec.Command(name, args...).Run()
}
var networkCommandOutput = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).Output()
}
var networkFirewallCheck = func(rules string) ([]byte, error) {
	command := exec.Command("nft", "-c", "-f", "-")
	command.Stdin = strings.NewReader(rules)
	return command.CombinedOutput()
}
var networkCommandLookPath = exec.LookPath
var networkDetectSupervisor = host.DetectSupervisor

const networkUnit = "decentralabs-labstation-network"

// ConfigureNetwork previews the scopes by default. Applying them is explicit,
// since a route change can prevent the Gateway from managing the Station.
func ConfigureNetwork(cfg config.Config, args []string) error {
	if len(args) == 0 || (args[0] != "check" && args[0] != "apply" && args[0] != "clear") {
		return errors.New("usage: labstationctl network check|apply|clear [--ssh-source IP] [--rdp-source IP]")
	}
	action := args[0]
	if action == "clear" {
		if len(args) != 1 || os.Geteuid() != 0 {
			return errors.New("network clear requires root and no arguments")
		}
		return withNetworkLock(func() error { return clearNetworkScopes(cfg) })
	}
	flags := flag.NewFlagSet("network "+action, flag.ContinueOnError)
	sshSource := flags.String("ssh-source", "", "private source IPv4 observed for Gateway SSH")
	rdpSource := flags.String("rdp-source", "", "private source IPv4 observed for Guacamole RDP")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected network configuration arguments")
	}
	graphical := cfg.Profile != "fmu-only"
	if !graphical && *rdpSource != "" {
		return errors.New("an FMU-only Station does not use XRDP")
	}
	if *sshSource == "" || (graphical && *rdpSource == "") {
		doc, err := fetchStationNetworkDocument(cfg.GatewayConfigURL)
		if err != nil {
			return fmt.Errorf("Gateway discovery failed: %w. Supply --ssh-source and, for XRDP, --rdp-source with the addresses this Station observes", err)
		}
		if *sshSource == "" {
			*sshSource = doc.OpsWorkerSourceIP
			if err := verifyStationRoute(*sshSource, doc.ObservedStationIP); err != nil {
				return fmt.Errorf("SSH source discovery: %w. Supply --ssh-source with the observed IPv4", err)
			}
		}
		if graphical && *rdpSource == "" {
			*rdpSource = doc.GuacdSourceIP
			if err := verifyStationRoute(*rdpSource, doc.ObservedStationIP); err != nil {
				return fmt.Errorf("XRDP source discovery: %w. Supply --rdp-source with the observed IPv4", err)
			}
		}
	}
	if _, err := gatewaynetwork.PrivateIPv4(*sshSource); err != nil {
		return fmt.Errorf("SSH source: %w", err)
	}
	var rules string
	fmt.Printf("SSH TCP %d: allow the labstation-ops key from %s\n", cfg.ManagementPort, *sshSource)
	if graphical {
		if _, err := gatewaynetwork.PrivateIPv4(*rdpSource); err != nil {
			return fmt.Errorf("XRDP source: %w", err)
		}
		port, err := xrdpTCPPort()
		if err != nil {
			return err
		}
		if port == cfg.ManagementPort {
			return errors.New("XRDP and SSH cannot share the same managed port")
		}
		fmt.Printf("XRDP TCP %d: allow loopback and %s\n", port, *rdpSource)
		rules = renderRDPRules(port, *rdpSource)
	}
	if action == "check" {
		fmt.Println("No rules applied. Confirm actual inbound sources from Gateway before running network apply.")
		return nil
	}
	if os.Geteuid() != 0 {
		return errors.New("network apply requires root")
	}
	return withNetworkLock(func() error { return applyNetworkScopes(cfg, *sshSource, rules) })
}

func withNetworkLock(action func() error) error {
	fd, err := syscall.Open(networkLockPath,
		syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another Lab Station network change is already running")
	}
	return action()
}

func checkStationRoute(source, observed string) error {
	peer, err := gatewaynetwork.PrivateIPv4(source)
	if err != nil {
		return err
	}
	local, err := gatewaynetwork.PrivateIPv4(observed)
	if err != nil || local == peer {
		return errors.New("Gateway did not observe a distinct private Station IPv4")
	}
	// Connecting a UDP socket selects a route without sending a datagram.
	conn, err := dialStationRoute(netip.AddrPortFrom(peer, 9))
	if err != nil {
		return errors.New("no local route to the published source")
	}
	defer conn.Close()
	selected := conn.LocalAddr().(*net.UDPAddr).AddrPort().Addr().Unmap()
	if selected != local {
		return fmt.Errorf("local route uses %s but Gateway observed %s", selected, local)
	}
	return nil
}

func xrdpTCPPort() (int, error) {
	raw, err := os.ReadFile(xrdpConfigPath)
	if err != nil {
		return 0, errors.New("could not read the XRDP listener configuration")
	}
	inGlobals := false
	port := 3389
	seen := false
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			inGlobals = strings.EqualFold(line, "[Globals]")
		}
		key, value, found := strings.Cut(line, "=")
		if !inGlobals || !found || !strings.EqualFold(strings.TrimSpace(key), "port") {
			continue
		}
		number, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || number < 1 || number > 65535 || seen {
			return 0, errors.New("XRDP uses a non-standard listener declaration; manage its firewall scope on the host")
		}
		port, seen = number, true
	}
	return port, nil
}

func renderRDPRules(port int, source string) string {
	return fmt.Sprintf(`add table inet decentralabs_labstation_rdp
delete table inet decentralabs_labstation_rdp
table inet decentralabs_labstation_rdp {
	chain input {
		type filter hook input priority filter; policy accept;
		tcp dport %d iifname "lo" return
		tcp dport %d ip saddr %s return
		tcp dport %d drop
	}
}
`, port, port, source, port)
}

func applyNetworkScopes(cfg config.Config, sshSource, rules string) error {
	if cfg.ManagementPublicKey == "" || !publicKeyPattern.MatchString(cfg.ManagementPublicKey) {
		return errors.New("run Station setup with its management public key first")
	}
	previous, err := readSSHSource()
	if err != nil {
		return err
	}
	if rules != "" {
		if err := checkRDPFirewall(rules); err != nil {
			return err
		}
	}
	if err := setSSHSource(cfg.ManagementPublicKey, sshSource); err != nil {
		return err
	}
	if rules != "" {
		if err := installRDPFirewall(rules); err != nil {
			return errors.Join(err, setSSHSource(cfg.ManagementPublicKey, previous))
		}
	}
	fmt.Println("Applied Lab Station traffic scopes. Verify a new connection through Gateway before closing this console.")
	return nil
}

func readSSHSource() (string, error) {
	raw, err := os.ReadFile(sshSourcePath)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	ip, err := gatewaynetwork.PrivateIPv4(strings.TrimSpace(string(raw)))
	if err != nil {
		return "", errors.New("managed SSH source file is invalid")
	}
	return ip.String(), nil
}

func setSSHSource(key, source string) error {
	previous, err := readSSHSource()
	if err != nil {
		return err
	}
	if err := writeSSHSource(source); err != nil {
		return err
	}
	if err := installAuthorizedKey(key); err != nil {
		return errors.Join(err, writeSSHSource(previous))
	}
	return nil
}

func writeSSHSource(source string) error {
	if source != "" {
		return atomicWrite(sshSourcePath, []byte(source+"\n"), 0600)
	}
	if err := os.Remove(sshSourcePath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func checkRDPFirewall(rules string) error {
	if output, err := networkFirewallCheck(rules); err != nil {
		return fmt.Errorf("nftables rule validation failed (%w): %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func installRDPFirewall(rules string) error {
	nft, err := networkCommandLookPath("nft")
	if err != nil || strings.ContainsAny(nft, " \t\r\n") || !strings.HasPrefix(nft, "/") {
		return errors.New("nftables must be installed as a system executable")
	}
	supervisor := networkDetectSupervisor()
	if supervisor == nil {
		return errors.New("XRDP firewall persistence requires systemd or OpenRC")
	}
	previous, err := os.ReadFile(rdpRulesPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var enable, restart, disable []string
	var manager string
	switch supervisor.Name() {
	case "systemd":
		unit := "[Unit]\nDescription=Lab Station XRDP source scope\nAfter=nftables.service\nPartOf=nftables.service\nBefore=xrdp.service\n\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=" + nft + " -f " + rdpRulesPath + "\n\n[Install]\nWantedBy=multi-user.target\n"
		if err := writeManagedConfig(systemdNetworkUnitPath, unit, 0644); err != nil {
			return err
		}
		if err := networkCommandRun("systemctl", "daemon-reload"); err != nil {
			return err
		}
		manager = "systemctl"
		enable, restart, disable = []string{"enable", networkUnit}, []string{"restart", networkUnit}, []string{"disable", networkUnit}
	case "openrc":
		script := "#!/sbin/openrc-run\ndescription=\"Lab Station XRDP source scope\"\ndepend() { use nftables; before xrdp; }\nstart() { " + nft + " -f " + rdpRulesPath + "; }\nstop() { return 0; }\n"
		if err := writeManagedConfig(openRCNetworkUnitPath, script, 0755); err != nil {
			return err
		}
		if err := networkCommandRun("rc-update", "add", networkUnit, "default"); err != nil {
			return err
		}
		if err := writeManagedConfig(rdpRulesPath, rules, 0600); err != nil {
			if len(previous) == 0 {
				_ = networkCommandRun("rc-update", "del", networkUnit, "default")
			}
			return err
		}
		if err := networkCommandRun("rc-service", networkUnit, "restart"); err != nil {
			if len(previous) == 0 {
				_ = networkCommandRun("rc-update", "del", networkUnit, "default")
			}
			return errors.Join(err, restoreRDPRules(previous))
		}
		return nil
	default:
		return errors.New("XRDP firewall persistence requires systemd or OpenRC")
	}
	if err := writeManagedConfig(rdpRulesPath, rules, 0600); err != nil {
		return err
	}
	for _, args := range [][]string{enable, restart} {
		if err := networkCommandRun(manager, args...); err != nil {
			if len(previous) == 0 {
				_ = networkCommandRun(manager, disable...)
			}
			return errors.Join(fmt.Errorf("could not load the Lab Station XRDP scope: %w", err), restoreRDPRules(previous))
		}
	}
	return nil
}

func restoreRDPRules(previous []byte) error {
	if len(previous) != 0 {
		return writeManagedConfig(rdpRulesPath, string(previous), 0600)
	}
	return errors.Join(os.Remove(rdpRulesPath), os.Remove(rdpRulesPath+".sha256"))
}

func clearNetworkScopes(cfg config.Config) error {
	rules, err := os.ReadFile(rdpRulesPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		digest := sha256.Sum256(rules)
		marker, err := os.ReadFile(rdpRulesPath + ".sha256")
		if err != nil || strings.TrimSpace(string(marker)) != hex.EncodeToString(digest[:]) {
			return errors.New("the XRDP rules file was modified outside Lab Station; review it before clearing the scope")
		}
	}
	if _, err := os.Lstat(sshSourcePath); err == nil {
		if err := setSSHSource(cfg.ManagementPublicKey, ""); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if rules == nil {
		return nil
	}
	supervisor := networkDetectSupervisor()
	if supervisor == nil {
		return errors.New("could not identify the firewall service supervisor")
	}
	if supervisor.Name() == "systemd" {
		if err := networkCommandRun("systemctl", "disable", "--now", networkUnit); err != nil {
			return err
		}
	} else {
		if err := networkCommandRun("rc-service", networkUnit, "stop"); err != nil {
			return err
		}
		if err := networkCommandRun("rc-update", "del", networkUnit, "default"); err != nil {
			return err
		}
	}
	if err := networkCommandRun("nft", "delete", "table", "inet", "decentralabs_labstation_rdp"); err != nil {
		// Deleting a table that is already absent is idempotent.
		if out, listErr := networkCommandOutput("nft", "list", "tables"); listErr != nil ||
			strings.Contains(string(out), "table inet decentralabs_labstation_rdp\n") {
			return err
		}
	}
	return restoreRDPRules(nil)
}
