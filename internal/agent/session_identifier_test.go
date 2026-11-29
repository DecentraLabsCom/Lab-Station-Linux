package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestValidSessionIdentifierEnforcesTheProtocolAlphabetAndLength(t *testing.T) {
	for _, value := range []string{"1", "session-7", "session.7", "session_7", "session:7", strings.Repeat("a", 64)} {
		if !validSessionIdentifier(value) {
			t.Errorf("validSessionIdentifier(%q) = false", value)
		}
	}
	for _, value := range []string{"", "-session", ".session", "_session", ":session", "session 7", "session/7", strings.Repeat("a", 65)} {
		if validSessionIdentifier(value) {
			t.Errorf("validSessionIdentifier(%q) = true", value)
		}
	}
}

func TestSessionGuardHelpersPreserveReasonsAndRoundGrace(t *testing.T) {
	code, _, message, metadata := localSessionAcknowledgementFailure(2, "session prompt timed out")
	if code != 2 || !strings.Contains(message, "session prompt timed out") || metadata["acknowledgedSessions"] != 2 {
		t.Fatalf("ordinary acknowledgement failure = (%d, %q, %#v)", code, message, metadata)
	}
	_, _, message, _ = localSessionAcknowledgementFailure(0, "session notification is disabled")
	if !strings.Contains(message, "confirmation prompt is disabled") {
		t.Fatalf("disabled prompt explanation = %q", message)
	}

	for _, test := range []struct {
		name     string
		deadline time.Time
		want     int
	}{
		{name: "expired", deadline: time.Now().Add(-time.Second), want: 0},
		{name: "less than one second", deadline: time.Now().Add(100 * time.Millisecond), want: 1},
		{name: "round fractional second upward", deadline: time.Now().Add(1100 * time.Millisecond), want: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := remainingGraceSeconds(test.deadline); got != test.want {
				t.Fatalf("remaining grace = %d, want %d", got, test.want)
			}
		})
	}
}

func TestWaitSessionGraceUsesInjectedWaiterAndPropagatesCancellation(t *testing.T) {
	wantErr := errors.New("grace wait was cancelled")
	station := &Agent{waitGraceFn: func(ctx context.Context, seconds int) error {
		if ctx == nil || seconds != 17 {
			t.Fatalf("waiter received context %v and grace %d", ctx, seconds)
		}
		return wantErr
	}}
	if err := station.waitSessionGrace(context.Background(), 17); !errors.Is(err, wantErr) {
		t.Fatalf("injected session grace wait error = %v", err)
	}
	if err := (&Agent{}).waitSessionGrace(context.Background(), 0); err != nil {
		t.Fatalf("default session grace waiter with no delay: %v", err)
	}
}

func TestExecuteOperatorRoutesUnscopedCommandsThroughAgent(t *testing.T) {
	station, _ := newTestAgent(t, "hybrid", &fakeRuntime{sessionsOK: true})
	result := station.ExecuteOperator(context.Background(), "", "identity", nil)
	if result.ExitCode != 0 || result.Command != "identity" || result.ID == "" || !strings.Contains(result.Stdout, `"contractVersion":"3.0.0"`) {
		t.Fatalf("unscoped operator identity result = %#v", result)
	}
}

func TestHelperSessionAcknowledgementRequestNormalizesRemoteIdentity(t *testing.T) {
	for _, test := range []struct {
		name   string
		remote any
		want   string
	}{
		{name: "local boolean", remote: false, want: "no"},
		{name: "remote boolean", remote: true, want: "yes"},
		{name: "string identity", remote: "yes", want: "yes"},
		{name: "unknown identity", remote: 1, want: "no"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := helperSessionAcknowledgementRequest(map[string]any{
				"id": "42", "user": "researcher", "remote": test.remote, "seat": "seat0", "type": "wayland",
			}, "Confirm this local session", 30)
			if request["operation"] != "confirm-local-session" || request["sessionRemote"] != test.want || request["sessionId"] != "42" || request["message"] != "Confirm this local session" || request["timeoutSeconds"] != 30 {
				t.Fatalf("acknowledgement request = %#v", request)
			}
		})
	}
}
