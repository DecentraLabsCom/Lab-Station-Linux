package camera

import (
	"bufio"

	"errors"
	"fmt"
	"io"
	"net"

	"net/netip"
	"os"
	"strings"

	"github.com/decentralabs/lab-station-linux/internal/gatewaynetwork"
)

var fetchCameraNetworkDocument = gatewaynetwork.Fetch

var cameraInputAvailable = func() bool {
	info, err := os.Stdin.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func promptCameraInput(input *bufio.Reader, prompt string) (string, error) {
	fmt.Fprint(os.Stderr, prompt)
	line, err := input.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func configureCameraAddresses(settings *Settings, gatewayAddress string) error {
	interactive := cameraInputAvailable()
	input := bufio.NewReader(os.Stdin)
	if settings.GatewayIP == "" {
		if strings.TrimSpace(gatewayAddress) == "" && interactive {
			answer, err := promptCameraInput(input, "Lab Gateway HTTPS address (leave blank to enter its observed source IP manually): ")
			if err != nil {
				return fmt.Errorf("read Lab Gateway address: %w", err)
			}
			gatewayAddress = answer
		}
		if strings.TrimSpace(gatewayAddress) != "" {
			gatewayIP, observedStationIP, err := fetchCameraGatewayAddresses(gatewayAddress)
			if err != nil {
				if !interactive {
					return fmt.Errorf("Gateway source discovery failed; supply --gateway-ip with the address this Station sees: %w", err)
				}
				fmt.Fprintf(os.Stderr, "Automatic Gateway discovery failed (%v).\n", err)
			} else {
				settings.GatewayIP = gatewayIP
				fmt.Printf("Using Lab Gateway camera source %s from its network document.\n", gatewayIP)
				if settings.StationIP == "" && observedStationIP != gatewayIP && isLocalStationIP(observedStationIP) {
					settings.StationIP = observedStationIP
					fmt.Printf("Using local Station address %s for the RTSP endpoint.\n", observedStationIP)
				}
			}
		}
		if settings.GatewayIP == "" && interactive {
			answer, err := promptCameraInput(input, "Gateway source IPv4 address observed by this Station: ")
			if err != nil {
				return fmt.Errorf("read observed Gateway source address: %w", err)
			}
			settings.GatewayIP = answer
		}
		if settings.GatewayIP == "" {
			return errors.New("supply --gateway-address for automatic source discovery or --gateway-ip with the source this Station observes")
		}
	}
	if settings.StationIP == "" && interactive {
		answer, err := promptCameraInput(input, "Private Station IPv4 address reachable by the Gateway camera relay: ")
		if err != nil {
			return fmt.Errorf("read Station address: %w", err)
		}
		settings.StationIP = answer
	}
	if settings.StationIP == "" {
		return errors.New("supply --station-ip with the private Station address reachable by the Gateway camera relay")
	}
	return nil
}

func isLocalStationIP(value string) bool {
	ip, err := netip.ParseAddr(value)
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return false
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err == nil && prefix.Addr() == ip {
			return true
		}
	}
	return false
}

func fetchCameraGatewayAddresses(address string) (string, string, error) {
	doc, err := fetchCameraNetworkDocument(address)
	if err != nil {
		return "", "", err
	}
	return cameraGatewayAddresses(doc)
}

func cameraGatewayAddresses(doc gatewaynetwork.Document) (string, string, error) {
	sourceIP, err := gatewaynetwork.PrivateIPv4(doc.CameraGatewaySourceIP)
	if err != nil {
		return "", "", errors.New("Gateway has no valid macvlan camera source address")
	}
	return sourceIP.String(), doc.ObservedStationIP, nil
}
