package camera

import (
	"errors"
	"strings"
	"testing"

	"github.com/decentralabs/lab-station-linux/internal/gatewaynetwork"
)

func TestCameraGatewayAddressesAcceptPrivateRelayAndPreserveObservedStation(t *testing.T) {
	gateway, station, err := cameraGatewayAddresses(gatewaynetwork.Document{
		CameraGatewaySourceIP: "10.192.38.243",
		ObservedStationIP:     "10.192.38.20",
	})
	if err != nil || gateway != "10.192.38.243" || station != "10.192.38.20" {
		t.Fatalf("camera source addresses = %q, %q, %v", gateway, station, err)
	}
}

func TestCameraGatewayAddressesRejectNonPrivateOrMalformedRelay(t *testing.T) {
	for _, value := range []string{"8.8.8.8", "::1", "not-an-address", ""} {
		_, _, err := cameraGatewayAddresses(gatewaynetwork.Document{CameraGatewaySourceIP: value})
		if err == nil || !strings.Contains(err.Error(), "valid macvlan camera source") {
			t.Errorf("cameraGatewayAddresses(%q) error = %v", value, err)
		}
	}
}

func TestConfigureCameraAddressesUsesTheConfiguredGatewayDocument(t *testing.T) {
	previousFetch, previousInput := fetchCameraNetworkDocument, cameraInputAvailable
	t.Cleanup(func() {
		fetchCameraNetworkDocument = previousFetch
		cameraInputAvailable = previousInput
	})
	cameraInputAvailable = func() bool { return false }
	requestedAddress := ""
	fetchCameraNetworkDocument = func(address string) (gatewaynetwork.Document, error) {
		requestedAddress = address
		return gatewaynetwork.Document{
			CameraGatewaySourceIP: "10.192.38.243",
			ObservedStationIP:     "10.192.38.20",
		}, nil
	}
	settings := Settings{StationIP: "10.192.38.20"}
	if err := configureCameraAddresses(&settings, "https://gateway.example:8443"); err != nil {
		t.Fatal(err)
	}
	if requestedAddress != "https://gateway.example:8443" {
		t.Fatalf("Gateway address = %q", requestedAddress)
	}
	if settings.GatewayIP != "10.192.38.243" {
		t.Fatalf("camera Gateway source = %q", settings.GatewayIP)
	}
}

func TestConfigureCameraAddressesFailsClosedWhenGatewayDiscoveryIsInvalid(t *testing.T) {
	previousFetch, previousInput := fetchCameraNetworkDocument, cameraInputAvailable
	t.Cleanup(func() {
		fetchCameraNetworkDocument = previousFetch
		cameraInputAvailable = previousInput
	})
	cameraInputAvailable = func() bool { return false }
	fetchCameraNetworkDocument = func(string) (gatewaynetwork.Document, error) {
		return gatewaynetwork.Document{CameraGatewaySourceIP: "8.8.8.8"}, nil
	}
	err := configureCameraAddresses(&Settings{}, "https://gateway.example")
	if err == nil || !strings.Contains(err.Error(), "supply --gateway-ip") {
		t.Fatalf("invalid discovery error = %v", err)
	}
}

func TestConfigureCameraAddressesUsesGatewayObservedLocalStationAddress(t *testing.T) {
	previousFetch, previousInput := fetchCameraNetworkDocument, cameraInputAvailable
	t.Cleanup(func() {
		fetchCameraNetworkDocument = previousFetch
		cameraInputAvailable = previousInput
	})
	cameraInputAvailable = func() bool { return false }
	stationIP := privateIPv4ForCameraTest(t)
	gatewayIP := "10.192.38.243"
	if gatewayIP == stationIP {
		gatewayIP = "10.192.38.244"
	}
	fetchCameraNetworkDocument = func(string) (gatewaynetwork.Document, error) {
		return gatewaynetwork.Document{
			CameraGatewaySourceIP: gatewayIP,
			ObservedStationIP:     stationIP,
		}, nil
	}
	settings := Settings{}
	if err := configureCameraAddresses(&settings, "https://gateway.example"); err != nil {
		t.Fatal(err)
	}
	if settings.GatewayIP != gatewayIP || settings.StationIP != stationIP {
		t.Fatalf("discovered camera addresses = Gateway %q, Station %q", settings.GatewayIP, settings.StationIP)
	}
}

func TestConfigureCameraAddressesReportsFetchFailureAndMissingStationFallback(t *testing.T) {
	previousFetch, previousInput := fetchCameraNetworkDocument, cameraInputAvailable
	t.Cleanup(func() {
		fetchCameraNetworkDocument = previousFetch
		cameraInputAvailable = previousInput
	})
	cameraInputAvailable = func() bool { return false }
	fetchCameraNetworkDocument = func(string) (gatewaynetwork.Document, error) {
		return gatewaynetwork.Document{}, errors.New("TLS unavailable")
	}
	if err := configureCameraAddresses(&Settings{}, "https://gateway.example"); err == nil || !strings.Contains(err.Error(), "TLS unavailable") {
		t.Fatalf("Gateway fetch error = %v", err)
	}

	fetchCameraNetworkDocument = func(string) (gatewaynetwork.Document, error) {
		t.Fatal("a configured Gateway source must not trigger discovery")
		return gatewaynetwork.Document{}, nil
	}
	settings := Settings{GatewayIP: "10.192.38.243"}
	if err := configureCameraAddresses(&settings, ""); err == nil || !strings.Contains(err.Error(), "supply --station-ip") {
		t.Fatalf("missing Station address error = %v", err)
	}
}

func TestIsLocalStationIPRejectsMalformedAndPublicAddresses(t *testing.T) {
	for _, value := range []string{"not-an-address", "8.8.8.8"} {
		if isLocalStationIP(value) {
			t.Errorf("isLocalStationIP(%q) = true", value)
		}
	}
}
