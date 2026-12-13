// Package gatewaynetwork reads the network settings published by Lab Gateway.
package gatewaynetwork

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"time"

	"github.com/decentralabs/lab-station-linux/internal/config"
)

type Document struct {
	SchemaVersion                int    `json:"schemaVersion"`
	NetworkMode                  string `json:"networkMode"`
	Available                    bool   `json:"available"`
	SourceAddressesAuthoritative bool   `json:"sourceAddressesAuthoritative"`
	ObservedStationIP            string `json:"observedStationIp"`
	CameraGatewaySourceIP        string `json:"cameraGatewaySourceIp"`
	GuacdSourceIP                string `json:"guacdSourceIp"`
	OpsWorkerSourceIP            string `json:"opsWorkerSourceIp"`
}

func Fetch(address string) (Document, error) {
	return fetchWithClient(address, &http.Client{Timeout: 5 * time.Second})
}

func fetchWithClient(address string, client *http.Client) (Document, error) {
	var doc Document
	origin, err := config.NormalizeGatewayConfigURL(address)
	if err != nil {
		return doc, err
	}
	request, err := http.NewRequest(http.MethodGet, origin+"/.well-known/lab-station-network.json", nil)
	if err != nil {
		return doc, errors.New("Gateway address is invalid")
	}
	request.Header.Set("Accept", "application/json")
	clientCopy := *client
	clientCopy.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	response, err := clientCopy.Do(request)
	if err != nil {
		return doc, errors.New("HTTPS connection or certificate verification failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return doc, fmt.Errorf("Gateway returned HTTP %d", response.StatusCode)
	}
	const maxSize = 64 * 1024
	body, err := io.ReadAll(io.LimitReader(response.Body, maxSize+1))
	if err != nil || len(body) > maxSize {
		return doc, errors.New("could not read Gateway network document within size limit")
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return doc, errors.New("Gateway returned invalid JSON")
	}
	if doc.SchemaVersion != 1 || doc.NetworkMode != "macvlan" || !doc.Available ||
		!doc.SourceAddressesAuthoritative {
		return doc, errors.New("Gateway did not mark its Station source addresses as authoritative")
	}
	return doc, nil
}

func PrivateIPv4(value string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(value)
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return netip.Addr{}, errors.New("expected a private IPv4 address")
	}
	return ip, nil
}
