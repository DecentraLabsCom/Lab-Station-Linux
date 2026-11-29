package privileged

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCallRejectsInvalidRequestSizesWithoutConnecting(t *testing.T) {
	for name, payload := range map[string][]byte{
		"empty":   nil,
		"too big": make([]byte, maxRequestBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			connected, output, err := Call(context.Background(), payload)
			if connected || output != nil || err == nil {
				t.Fatalf("Call() = (%t, %q, %v), want no connection and a size error", connected, output, err)
			}
		})
	}
}

func TestCallDistinguishesUnavailableHelperFromRejectedRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.sock")
	oldPath := socketPath
	socketPath = path
	t.Cleanup(func() { socketPath = oldPath })

	connected, output, err := Call(context.Background(), []byte(`{"operation":"secret-status"}`))
	if connected || output != nil || err == nil {
		t.Fatalf("unavailable helper result = (%t, %q, %v)", connected, output, err)
	}
}

func TestCallSendsOneLineAndReturnsHelperOutput(t *testing.T) {
	payload := []byte(`{"operation":"secret-status"}`)
	connected, output, err := callAgainstUnixServer(t, payload, "{\"ok\":true,\"output\":{\"configured\":true}}\n", 0)
	if err != nil || !connected {
		t.Fatalf("Call() = (%t, %q, %v)", connected, output, err)
	}
	if string(output) != `{"configured":true}` {
		t.Fatalf("helper output = %s", output)
	}
}

func TestCallReturnsExplicitAndGenericRejectionErrors(t *testing.T) {
	for name, response := range map[string]string{
		"explicit": `{"ok":false,"error":"operation was denied"}`,
		"generic":  `{"ok":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			connected, output, err := callAgainstUnixServer(t, []byte(`{"operation":"secret-status"}`), response, 0)
			if !connected || output != nil || err == nil {
				t.Fatalf("Call() = (%t, %q, %v), want a connected rejection", connected, output, err)
			}
			if name == "explicit" && err.Error() != "operation was denied" {
				t.Fatalf("explicit rejection error = %q", err)
			}
			if name == "generic" && err.Error() != "privileged helper rejected the operation" {
				t.Fatalf("generic rejection error = %q", err)
			}
		})
	}
}

func TestCallRejectsMalformedUnknownTrailingAndOversizedResponses(t *testing.T) {
	for name, response := range map[string]string{
		"malformed":      `{`,
		"unknown field":  `{"ok":true,"unexpected":1}`,
		"trailing value": `{"ok":true} {}`,
		"too large":      strings.Repeat("x", maxResponseBytes+1),
	} {
		t.Run(name, func(t *testing.T) {
			connected, output, err := callAgainstUnixServer(t, []byte(`{"operation":"secret-status"}`), response, 0)
			if !connected || output != nil || err == nil {
				t.Fatalf("Call() = (%t, %q, %v), want connected protocol error", connected, output, err)
			}
			if name != "too large" && err.Error() != "privileged helper returned an invalid response" {
				t.Fatalf("protocol error = %q", err)
			}
			if name == "too large" && err.Error() != "privileged helper response exceeds its size limit" {
				t.Fatalf("size error = %q", err)
			}
		})
	}
}

func TestCallHonorsContextDeadlineAfterConnecting(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	connected, output, err := callAgainstUnixServer(t, []byte(`{"operation":"secret-status"}`), `{"ok":true}`, 75*time.Millisecond, ctx)
	if !connected || output != nil || err == nil {
		t.Fatalf("deadline result = (%t, %q, %v)", connected, output, err)
	}
}

func callAgainstUnixServer(t *testing.T, payload []byte, response string, delay time.Duration, contexts ...context.Context) (bool, []byte, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "helper.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close(); _ = os.Remove(path) })
	oldPath := socketPath
	socketPath = path
	t.Cleanup(func() { socketPath = oldPath })

	serverErr := make(chan error, 1)
	go func() {
		connection, err := listener.AcceptUnix()
		if err != nil {
			serverErr <- err
			return
		}
		defer connection.Close()
		request, readErr := io.ReadAll(connection)
		if readErr != nil {
			serverErr <- readErr
			return
		}
		if want := append(append([]byte(nil), payload...), '\n'); string(request) != string(want) {
			serverErr <- fmt.Errorf("request = %q, want %q", request, want)
			return
		}
		if delay > 0 {
			time.Sleep(delay)
		}
		_, writeErr := io.WriteString(connection, response)
		serverErr <- writeErr
	}()

	ctx := context.Background()
	if len(contexts) > 0 {
		ctx = contexts[0]
	}
	connected, output, callErr := Call(ctx, payload)
	if delay == 0 {
		if err := <-serverErr; err != nil {
			t.Fatalf("fake helper server: %v", err)
		}
	} else {
		select {
		case err := <-serverErr:
			if err != nil && delay == 0 {
				t.Fatalf("fake helper server: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("fake helper server did not finish")
		}
	}
	return connected, output, callErr
}
