package main

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func TestProcessPrivilegedRequestEnforcesCallerAndOperationPolicy(t *testing.T) {
	tests := []struct {
		name       string
		username   string
		request    string
		wantOK     bool
		wantOutput string
		wantError  string
	}{
		{
			name:       "labstation daemon can read secret status",
			username:   "labstationd",
			request:    `{"operation":"secret-status"}`,
			wantOK:     true,
			wantOutput: `{"configured":false}`,
		},
		{
			name:       "root can read secret status",
			username:   "root",
			request:    `{"operation":"secret-status"}`,
			wantOK:     true,
			wantOutput: `{"configured":false}`,
		},
		{
			name:      "operator account is denied",
			username:  "labstation-ops",
			request:   `{"operation":"secret-status"}`,
			wantError: "helper caller is not authorized for this operation",
		},
		{
			name:      "admission-only operation is denied on control socket",
			username:  "root",
			request:   `{"operation":"lease-admission"}`,
			wantError: "helper caller is not authorized for this operation",
		},
		{
			name:      "malformed input is rejected",
			username:  "root",
			request:   `{`,
			wantError: "helper caller is not authorized for this operation",
		},
		{
			name:      "invalid privileged arguments return operation error",
			username:  "labstationd",
			request:   `{"operation":"service-action","unit":"ssh.service","action":"restart"}`,
			wantError: "privileged operation rejected",
		},
		{
			name:      "oversized input is rejected",
			username:  "root",
			request:   strings.Repeat("x", maxPrivilegedRequestBytes),
			wantError: "invalid helper request",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			response := exchangeWithPrivilegedHandler(t, tc.username, tc.request)
			if response.OK != tc.wantOK || response.Error != tc.wantError {
				t.Fatalf("helper response = %#v; want ok=%t error=%q", response, tc.wantOK, tc.wantError)
			}
			if tc.wantOutput != "" && string(response.Output) != tc.wantOutput {
				t.Fatalf("helper output = %s; want %s", response.Output, tc.wantOutput)
			}
		})
	}
}

func TestHandlePrivilegedConnectionUsesKernelPeerCredentials(t *testing.T) {
	path := shortSocketPath(t)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close(); _ = os.Remove(path) })

	serverErr := make(chan error, 1)
	go func() {
		connection, err := listener.AcceptUnix()
		if err != nil {
			serverErr <- err
			return
		}
		handlePrivilegedConnection(connection)
		serverErr <- nil
	}()

	client, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(client, `{"operation":"secret-status"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	encoded, readErr := io.ReadAll(client)
	_ = client.Close()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	var response socketResponse
	if err := json.Unmarshal(encoded, &response); err != nil {
		t.Fatalf("server returned invalid JSON: %q (%v)", encoded, err)
	}
	if os.Geteuid() == 0 {
		if !response.OK || string(response.Output) != `{"configured":false}` {
			t.Fatalf("root peer response = %#v", response)
		}
	} else if response.OK || response.Error != "helper caller is not authorized for this operation" {
		t.Fatalf("unprivileged peer response = %#v", response)
	}
}

func TestHandlePrivilegedConnectionRejectsUnresolvedPeerIdentity(t *testing.T) {
	oldLookup := lookupSocketPeer
	lookupSocketPeer = func(string) (*user.User, error) {
		return nil, errors.New("synthetic unknown uid")
	}
	t.Cleanup(func() { lookupSocketPeer = oldLookup })

	path := shortSocketPath(t)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close(); _ = os.Remove(path) })
	serverErr := make(chan error, 1)
	go func() {
		connection, err := listener.AcceptUnix()
		if err != nil {
			serverErr <- err
			return
		}
		handlePrivilegedConnection(connection)
		serverErr <- nil
	}()

	client, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(client, `{"operation":"secret-status"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	encoded, err := io.ReadAll(client)
	_ = client.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	var response socketResponse
	if err := json.Unmarshal(encoded, &response); err != nil {
		t.Fatalf("server returned invalid JSON: %q (%v)", encoded, err)
	}
	if response.OK || response.Error != "caller identity is invalid" {
		t.Fatalf("unresolved kernel peer response = %#v", response)
	}
}

func TestValidateSocketDirectoryRejectsUnsafePathAndMode(t *testing.T) {
	root := t.TempDir()
	regularFile := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateSocketDirectory(regularFile, os.Getgid()); err == nil {
		t.Fatal("regular file was accepted as the helper runtime directory")
	}

	wrongMode := filepath.Join(root, "wrong-mode")
	if err := os.Mkdir(wrongMode, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := validateSocketDirectory(wrongMode, os.Getgid()); err == nil {
		t.Fatal("runtime directory with group/world-restricted mode was accepted")
	}

	linkedTarget := filepath.Join(root, "target")
	if err := os.Mkdir(linkedTarget, 0o750); err != nil {
		t.Fatal(err)
	}
	linkedPath := filepath.Join(root, "linked")
	if err := os.Symlink(linkedTarget, linkedPath); err != nil {
		t.Fatal(err)
	}
	if err := validateSocketDirectory(linkedPath, os.Getgid()); err == nil {
		t.Fatal("symlinked runtime directory was accepted")
	}

	if os.Geteuid() == 0 {
		if err := validateSocketDirectory(linkedTarget, os.Getgid()); err != nil {
			t.Fatalf("root-owned runtime directory with expected group was rejected: %v", err)
		}
	}
}

func TestParseSocketGroupIDRejectsValuesThatCannotBePassedToChown(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int
	}{{value: "0", want: 0}, {value: "1", want: 1}, {value: "2147483647", want: 2147483647}} {
		got, err := parseSocketGroupID(tc.value)
		if err != nil {
			t.Errorf("parseSocketGroupID(%q) failed: %v", tc.value, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseSocketGroupID(%q) = %d, want %d", tc.value, got, tc.want)
		}
	}

	for _, value := range []string{"2147483648", "4294967296", "-1", "not-a-gid"} {
		if got, err := parseSocketGroupID(value); err == nil {
			t.Errorf("parseSocketGroupID(%q) = %d, want an error", value, got)
		}
	}
}

func TestRemoveStaleSocketRejectsOccupiedPathAndUnlinksClosedSocket(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing.sock")
	if err := removeStaleSocket(missing); err != nil {
		t.Fatalf("missing socket should be an empty state: %v", err)
	}

	regularFile := filepath.Join(root, "occupied")
	if err := os.WriteFile(regularFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeStaleSocket(regularFile); err == nil {
		t.Fatal("non-socket file was removed from the helper socket path")
	}
	if contents, err := os.ReadFile(regularFile); err != nil || string(contents) != "keep" {
		t.Fatalf("occupied path changed: contents=%q err=%v", contents, err)
	}

	activePath := filepath.Join(root, "active.sock")
	active, err := net.ListenUnix("unix", &net.UnixAddr{Name: activePath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if err := removeStaleSocket(activePath); err == nil {
		t.Fatal("active helper socket was removed")
	}
	_ = active.Close()

	stalePath := filepath.Join(root, "stale.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: stalePath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	if err := removeStaleSocket(stalePath); err != nil {
		if os.Geteuid() != 0 {
			t.Skipf("stale socket cleanup ownership check requires root: %v", err)
		}
		t.Fatalf("stale socket was not removed: %v", err)
	}
	if _, err := os.Lstat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("stale socket still exists: %v", err)
	}
}

func exchangeWithPrivilegedHandler(t *testing.T, username, request string) socketResponse {
	t.Helper()
	path := shortSocketPath(t)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close(); _ = os.Remove(path) })

	serverErr := make(chan error, 1)
	go func() {
		connection, err := listener.AcceptUnix()
		if err != nil {
			serverErr <- err
			return
		}
		defer connection.Close()
		processPrivilegedRequest(connection, 1000, username)
		serverErr <- nil
	}()

	client, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(client, request+"\n"); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	encoded, err := io.ReadAll(client)
	_ = client.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	var response socketResponse
	if err := json.Unmarshal(encoded, &response); err != nil {
		t.Fatalf("helper returned invalid JSON: %q (%v)", encoded, err)
	}
	return response
}

func shortSocketPath(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "ls-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return filepath.Join(directory, "s")
}
