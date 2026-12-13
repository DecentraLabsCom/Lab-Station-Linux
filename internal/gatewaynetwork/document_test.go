package gatewaynetwork

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const validDocument = `{"schemaVersion":1,"networkMode":"macvlan","available":true,"sourceAddressesAuthoritative":true,"observedStationIp":"10.192.38.20","cameraGatewaySourceIp":"10.192.38.243","guacdSourceIp":"10.192.38.241","opsWorkerSourceIp":"10.192.38.242"}`

func TestFetchAcceptsVerifiedStationNetworkDocument(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/lab-station-network.json" {
			t.Errorf("request path = %q", r.URL.Path)
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("Accept header = %q", r.Header.Get("Accept"))
		}
		_, _ = w.Write([]byte(validDocument))
	}))
	defer server.Close()

	doc, err := fetchWithClient(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != 1 || doc.NetworkMode != "macvlan" || !doc.Available ||
		!doc.SourceAddressesAuthoritative || doc.CameraGatewaySourceIP != "10.192.38.243" ||
		doc.ObservedStationIP != "10.192.38.20" {
		t.Fatalf("network document = %#v", doc)
	}
}

func TestFetchRejectsRedirectStatusOversizeAndInvalidDocument(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		location   string
		wantDetail string
	}{
		{name: "redirect", status: http.StatusFound, location: "/elsewhere", wantDetail: "HTTP 302"},
		{name: "server error", status: http.StatusServiceUnavailable, body: "unavailable", wantDetail: "HTTP 503"},
		{name: "oversize", status: http.StatusOK, body: strings.Repeat("x", 64*1024+1), wantDetail: "size limit"},
		{name: "malformed JSON", status: http.StatusOK, body: "{broken", wantDetail: "invalid JSON"},
		{name: "wrong schema", status: http.StatusOK, body: strings.Replace(validDocument, `"schemaVersion":1`, `"schemaVersion":2`, 1), wantDetail: "authoritative"},
		{name: "not authoritative", status: http.StatusOK, body: strings.Replace(validDocument, `"sourceAddressesAuthoritative":true`, `"sourceAddressesAuthoritative":false`, 1), wantDetail: "authoritative"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.location != "" {
					http.Redirect(w, r, test.location, test.status)
					return
				}
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer server.Close()
			_, err := fetchWithClient(server.URL, server.Client())
			if err == nil || !strings.Contains(err.Error(), test.wantDetail) {
				t.Fatalf("Fetch error = %v, want detail %q", err, test.wantDetail)
			}
		})
	}
}

func TestFetchRejectsInvalidGatewayOriginsAndUntrustedCertificates(t *testing.T) {
	for _, address := range []string{"", "http://gateway.example", "https://gateway.example/path", "https://user@gateway.example"} {
		if _, err := Fetch(address); err == nil {
			t.Errorf("Fetch(%q) unexpectedly succeeded", address)
		}
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(validDocument))
	}))
	defer server.Close()
	if _, err := Fetch(server.URL); err == nil || !strings.Contains(err.Error(), "certificate verification") {
		t.Fatalf("untrusted HTTPS certificate error = %v", err)
	}
}

func TestFetchClientTimeoutRemainsBounded(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(100 * time.Millisecond)
		_, _ = w.Write([]byte(validDocument))
	}))
	defer server.Close()
	client := server.Client()
	client.Timeout = time.Millisecond
	_, err := fetchWithClient(server.URL, client)
	if err == nil || !strings.Contains(err.Error(), "certificate verification") {
		t.Fatalf("bounded request error = %v", err)
	}
}

func TestPrivateIPv4(t *testing.T) {
	for _, test := range []struct {
		value string
		valid bool
	}{
		{value: "10.192.38.241", valid: true},
		{value: "172.16.0.4", valid: true},
		{value: "192.168.1.3", valid: true},
		{value: "8.8.8.8"},
		{value: "127.0.0.1"},
		{value: "::ffff:10.0.0.1"},
		{value: "invalid"},
	} {
		t.Run(test.value, func(t *testing.T) {
			got, err := PrivateIPv4(test.value)
			if test.valid && (err != nil || got.String() != test.value) {
				t.Fatalf("PrivateIPv4(%q) = %v, %v", test.value, got, err)
			}
			if !test.valid && err == nil {
				t.Fatalf("PrivateIPv4(%q) unexpectedly succeeded", test.value)
			}
		})
	}
}

func ExamplePrivateIPv4() {
	address, _ := PrivateIPv4("10.192.38.243")
	fmt.Println(address)
	// Output: 10.192.38.243
}
