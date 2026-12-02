package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/decentralabs/lab-station-linux/internal/camera"
	"github.com/decentralabs/lab-station-linux/internal/config"
	"github.com/decentralabs/lab-station-linux/internal/host"
	"github.com/decentralabs/lab-station-linux/internal/privileged"
)

type Agent struct {
	Config                        config.Config
	Runtime                       host.Runtime
	runHelper                     func(context.Context, []byte) error
	cleanWorkData                 func() error
	cleanFMUExecutorStateOverride func(context.Context) error
	waitGraceFn                   func(context.Context, int) error
	rebootMarker                  func() bool
	secretProbe                   func() bool
	mu                            sync.Mutex
	disconnectMu                  sync.Mutex
	logMu                         sync.Mutex
	logSupervisorOnce             sync.Once
	logToSupervisor               bool
	logWarnings                   map[string]logWarningState
	lastLogPrune                  time.Time
	heartbeatLogMu                sync.Mutex
	lastHeartbeatLog              time.Time
	lastHeartbeatReady            bool
	heartbeatLogInitialized       bool
}

type Result struct {
	ID          string         `json:"id"`
	Command     string         `json:"command"`
	CompletedAt string         `json:"completedAt"`
	Success     bool           `json:"success"`
	ExitCode    int            `json:"exitCode"`
	Outcome     string         `json:"outcome"`
	Message     string         `json:"message"`
	Options     []string       `json:"options,omitempty"`
	Stdout      string         `json:"stdout"`
	Stderr      string         `json:"stderr"`
	DurationMs  int64          `json:"durationMs"`
	Metadata    map[string]any `json:"metadata"`
}

type Request struct {
	SchemaVersion int           `json:"schemaVersion"`
	ID            string        `json:"id"`
	Operation     string        `json:"operation"`
	Command       string        `json:"command"`
	Args          []string      `json:"args"`
	Artifact      string        `json:"artifact"`
	SecretID      string        `json:"secretId"`
	SecretValue   string        `json:"secretValue"`
	IssuedAt      string        `json:"issuedAt,omitempty"`
	ExecuteBefore string        `json:"executeBefore,omitempty"`
	Context       *LeaseContext `json:"context,omitempty"`
	OperationID   string        `json:"operationId,omitempty"`
}

var cameraIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)

func New(cfg config.Config) *Agent { return &Agent{Config: cfg, Runtime: host.NewRuntime()} }
func (a *Agent) hostRuntime() host.Runtime {
	if a.Runtime != nil {
		return a.Runtime
	}
	return host.NewRuntime()
}

func (a *Agent) Execute(ctx context.Context, id, command string, args []string) Result {
	started := time.Now()
	if id == "" {
		id = newID()
	}
	operationCtx, cancel := context.WithTimeout(ctx, operationBudget(command, args))
	defer cancel()
	code, stdout, stderr, metadata := a.execute(operationCtx, command, args)
	outcome := "success"
	if code == 1 {
		outcome = "warning"
	} else if code >= 2 {
		outcome = "failure"
	}
	message := outcome
	if strings.TrimSpace(stdout) != "" {
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		message = lines[len(lines)-1]
	}
	if strings.TrimSpace(stderr) != "" && code >= 1 {
		message = strings.TrimSpace(stderr)
	}
	result := Result{ID: id, Command: command, CompletedAt: time.Now().UTC().Format(time.RFC3339Nano), Success: code < 2, ExitCode: code, Outcome: outcome, Message: message, Options: append([]string(nil), args...), Stdout: stdout, Stderr: stderr, DurationMs: time.Since(started).Milliseconds(), Metadata: metadata}
	if command == "camera" {
		result.Message = "Station camera source exported"
		if len(args) == 1 && args[0] == "catalog" {
			result.Message = "Station camera inventory read"
		}
	}
	a.recordOperation(operationResultForStorage(result))
	return result
}

func operationResultForStorage(result Result) Result {
	if result.Command != "camera" {
		return result
	}
	result.Stdout = ""
	result.Stderr = ""
	result.Message = "Station camera source exported"
	if len(result.Options) == 1 && result.Options[0] == "catalog" {
		result.Message = "Station camera inventory read"
	}
	return result
}

// ExecuteOperator routes unscoped operator lifecycle commands through the
// same lease admission checks as dispatcher protocol 1. Reservation-bound
// commands must continue to use dispatcher protocol 2 with lease context.
func (a *Agent) ExecuteOperator(ctx context.Context, id, command string, args []string) Result {
	if id == "" {
		id = newID()
	}
	request := Request{ID: id, Operation: "execute", Command: command, Args: args}
	switch command {
	case "prepare-session":
		return a.executeOperatorPrepare(ctx, request)
	case "release-session":
		return a.executeOperatorRelease(ctx, request)
	default:
		return a.Execute(ctx, id, command, args)
	}
}

func operationBudget(command string, args []string) time.Duration {
	switch command {
	case "prepare-session", "session guard":
		return 150 * time.Second
	case "release-session", "power":
		return 90 * time.Second
	case "service", "fmu-executor":
		if len(args) == 1 && args[0] == "status" {
			return 15 * time.Second
		}
		return 90 * time.Second
	default:
		return 15 * time.Second
	}
}

func (a *Agent) execute(ctx context.Context, command string, args []string) (int, string, string, map[string]any) {
	if err := ValidateCommand(command, args); err != nil {
		return 2, "", err.Error(), map[string]any{"code": "STATION_COMMAND_REJECTED"}
	}
	switch command {
	case "identity":
		status := a.Status()
		identity := map[string]any{"host": status["host"], "version": status["version"], "contractVersion": "3.0.0", "dispatcherVersions": []int{1, 2}, "capabilities": []string{"reservation-lease-v1", "operation-status-v1"}, "platform": status["platform"], "management": status["management"]}
		encoded, _ := json.Marshal(identity)
		return 0, string(encoded), "", map[string]any{"contractVersion": "3.0.0", "platform": "linux"}
	case "status-json":
		encoded, _ := json.Marshal(a.Status())
		return 0, string(encoded), "", map[string]any{"contractVersion": "3.0.0"}
	case "prepare-session":
		return a.prepare(ctx, args)
	case "release-session":
		return a.release(ctx, args)
	case "session guard":
		return a.guard(ctx, args)
	case "local-mode":
		return a.localMode(args[0], args[1:])
	case "power":
		return a.power(ctx, args)
	case "recovery reboot-if-needed":
		return a.recovery(ctx, args)
	case "energy audit":
		encoded, _ := json.Marshal(a.energyAudit())
		return 0, string(encoded), "", map[string]any{"backend": "sysfs+logind"}
	case "service":
		return a.service(ctx, args[0])
	case "fmu-executor":
		return a.fmu(ctx, args[0])
	case "camera":
		output, err := camera.ReadPublishedSource(args, a.Config.Profile)
		if err != nil {
			return 2, "", err.Error(), map[string]any{"code": "CAMERA_SOURCE_UNAVAILABLE"}
		}
		return 0, output, "", map[string]any{"readOnly": true}
	default:
		return 2, "", "Station command is not implemented", map[string]any{"code": "STATION_COMMAND_REJECTED"}
	}
}

func ValidateCommand(command string, args []string) error {
	if len(args) > 12 {
		return errors.New("too many command arguments")
	}
	optionArgs := args
	var validOption map[string]bool
	switch command {
	case "prepare-session":
		validOption = map[string]bool{"--guard-grace": true, "--guard-message": true, "--guard-silent": true, "--guard-notify": true, "--no-guard": true, "--message": true, "--grace": true, "--silent": true, "--no-notify": true, "--reservation-key": true, "--operation-id": true, "--unreserved-remote-labuser-sessions": true}
	case "release-session":
		validOption = map[string]bool{"--reboot": true, "--reboot-timeout": true, "--reservation-key": true, "--operation-id": true, "--require-rdp-disconnected": true, "--protect-local-sessions": true}
	case "session guard":
		validOption = map[string]bool{"--guard-grace": true, "--guard-message": true, "--guard-silent": true, "--guard-notify": true, "--no-guard": true, "--user": true, "--message": true, "--grace": true, "--silent": true, "--no-notify": true, "--operation-id": true}
	case "power":
		if len(args) == 0 || !oneOf(args[0], "shutdown", "hibernate") {
			return errors.New("power action is not allowlisted")
		}
		optionArgs = args[1:]
		validOption = map[string]bool{
			"--delay": true, "--reason": true,
			"--require-wake": true, "--require-idle": true,
		}
	case "recovery reboot-if-needed":
		validOption = map[string]bool{"--force": true, "--timeout": true, "--reason": true}
	case "local-mode":
		if len(args) == 1 && oneOf(args[0], "clear", "status") {
			return nil
		}
		if len(args) == 1 && args[0] == "set" {
			return nil
		}
		if len(args) == 2 && args[0] == "set" && strings.HasPrefix(args[1], "--ttl=") {
			seconds, err := strconv.Atoi(strings.TrimPrefix(args[1], "--ttl="))
			if err == nil && seconds >= 60 && seconds <= 86400 {
				return nil
			}
		}
		return errors.New("local-mode action is not allowlisted")
	case "service":
		if len(args) == 1 && oneOf(args[0], "status", "start", "stop") {
			return nil
		}
		return errors.New("service action is not allowlisted")
	case "fmu-executor":
		if len(args) == 1 && oneOf(args[0], "status", "start", "stop", "restart") {
			return nil
		}
		return errors.New("FMU Executor action is not allowlisted")
	case "camera":
		if len(args) == 1 && args[0] == "catalog" ||
			len(args) == 2 && args[0] == "export" && cameraIDPattern.MatchString(args[1]) {
			return nil
		}
		return errors.New("camera source read command is not allowlisted")
	case "identity", "status-json", "energy audit":
		if len(args) == 0 {
			return nil
		}
		return errors.New("this command takes no arguments")
	default:
		return errors.New("command is not allowlisted")
	}
	for _, arg := range optionArgs {
		if len(arg) > 256 || strings.ContainsAny(arg, "\r\n\x00") {
			return errors.New("invalid command argument")
		}
		if strings.ContainsAny(arg, "`$|;&><") {
			return errors.New("shell metacharacters are not allowed")
		}
		key := strings.SplitN(arg, "=", 2)[0]
		if !strings.HasPrefix(arg, "--") || !validOption[key] {
			return errors.New("command argument is not allowlisted")
		}
		if command == "power" && key == "--require-idle" {
			_, _, hasValue := strings.Cut(arg, "=")
			if args[0] != "shutdown" || hasValue {
				return errors.New("--require-idle only applies to shutdown and takes no value")
			}
		}
		if command == "release-session" && key == "--require-rdp-disconnected" {
			_, _, hasValue := strings.Cut(arg, "=")
			if hasValue {
				return errors.New("--require-rdp-disconnected takes no value")
			}
		}
		if command == "session guard" && key == "--user" {
			_, value, hasValue := strings.Cut(arg, "=")
			if !hasValue || !validLocalUsername(value) {
				return errors.New("session guard user is invalid")
			}
		}
		if command == "prepare-session" && key == "--unreserved-remote-labuser-sessions" {
			_, value, hasValue := strings.Cut(arg, "=")
			if !hasValue || len(value) > 240 {
				return errors.New("remote LABUSER session authorization is invalid")
			}
			if _, err := parseRemoteSessionAuthorization(value); err != nil {
				return err
			}
		}
	}
	switch command {
	case "prepare-session", "release-session", "session guard":
		return nil
	case "power", "recovery reboot-if-needed":
		return nil
	}
	return errors.New("command is not allowlisted")
}

func (a *Agent) Status() map[string]any {
	distro, distroVersion := host.DetectDistro()
	platform := a.hostRuntime()
	supervisor := platform.Supervisor()
	initName := "unknown"
	if supervisor != nil {
		initName = supervisor.Name()
	}
	interfaces := platform.NetworkInterfaces()
	localSessions, remoteSessions, sessionsOK := platform.Sessions()
	remoteClientConnected, remoteClientStateKnown := false, false
	if a.Config.Profile != "fmu-only" {
		remoteClientConnected, remoteClientStateKnown = platform.RDPClientsConnected()
	}
	xrdpState := serviceState(supervisor, "xrdp.service")
	if xrdpState == "unknown" {
		xrdpState = serviceState(supervisor, "xrdp")
	}
	applicationConfigured := a.Config.Profile != "fmu-only" && a.applicationAvailable()
	physicalAvailable := a.Config.Profile != "fmu-only"
	tinyDeskReady := !physicalAvailable || a.tinyDeskConfigurationReady()
	remoteReady := applicationConfigured && xrdpState == "active" && tinyDeskReady
	rdpSessionPolicy := map[string]any{"applicable": physicalAvailable}
	if physicalAvailable {
		for key, value := range xrdpDisconnectedSessionPolicyStatus("/etc/xrdp/sesman.ini") {
			rdpSessionPolicy[key] = value
		}
	}
	fmuState := serviceState(supervisor, "decentralabs-labstation-fmu.service")
	fmuConfigured := a.fmuSecretConfigured()
	fmuReady := fmuConfigured && fmuState == "active"
	wakeSupported, wakeEnabled := platform.WakeStatus(interfaces)
	wakePersistent := platform.WakePersistent(interfaces)
	wakeIssues := []string{}
	if !wakeSupported {
		wakeIssues = append(wakeIssues, "no network interface reports Wake-on-LAN support")
	}
	if wakeSupported && !wakeEnabled {
		wakeIssues = append(wakeIssues, "Wake-on-LAN is not enabled on a supported interface")
	}
	if wakeSupported && wakeEnabled && !wakePersistent {
		wakeIssues = append(wakeIssues, "Wake-on-LAN persistence is not managed or enabled")
	}
	physicalIssues := []string{}
	if physicalAvailable && !applicationConfigured {
		physicalIssues = append(physicalIssues, "configured application is unavailable")
	}
	if physicalAvailable && xrdpState != "active" {
		physicalIssues = append(physicalIssues, "xrdp service is not active")
	}
	if physicalAvailable && !tinyDeskReady {
		physicalIssues = append(physicalIssues, "Tiny Desk session or its 240-second disconnected-session hard limit is not ready; verify XRDP startup configuration, wmctrl, xdotool when close coordinates are configured, the labuser password and xrdp channel restrictions")
	}
	if physicalAvailable && !sessionsOK {
		physicalIssues = append(physicalIssues, "login session inventory is unavailable")
	}
	if physicalAvailable && a.Config.Profile == "hybrid" && len(localSessions) > 0 && !a.Config.AllowLocalSessionEviction {
		physicalIssues = append(physicalIssues, "local session is active and session eviction is disabled")
	}
	physicalReady := physicalAvailable && remoteReady && sessionsOK
	if a.Config.Profile == "hybrid" && len(localSessions) > 0 && !a.Config.AllowLocalSessionEviction {
		physicalReady = false
	}
	ready := physicalReady
	if a.Config.Profile == "fmu-only" {
		ready = fmuReady
	}
	stateName := "ready"
	if !ready {
		stateName = "degraded"
	}
	if !physicalAvailable && !fmuReady {
		stateName = "unavailable"
	}
	issues := append([]string{}, physicalIssues...)
	if a.Config.Profile == "fmu-only" {
		issues = []string{}
		if !fmuReady {
			issues = append(issues, "FMU Executor is not ready")
		}
	}
	remoteMode := "tiny-desk"
	if a.Config.Profile == "fmu-only" {
		remoteMode = "none"
		physicalIssues = []string{"profile is fmu-only"}
	}
	active := make([]map[string]any, 0, len(localSessions)+len(remoteSessions))
	active = append(active, localSessions...)
	active = append(active, remoteSessions...)
	remoteLabUserSessionIDs := make([]string, 0)
	for _, session := range remoteSessions {
		if isTinyDeskRemoteSession(session) {
			remoteLabUserSessionIDs = append(remoteLabUserSessionIDs, fmt.Sprint(session["id"]))
		}
	}
	status := map[string]any{
		"schemaVersion": "3.0.0", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "host": a.Config.Name, "version": a.Config.Version,
		"platform":     map[string]any{"os": "linux", "distro": distro, "distroVersion": distroVersion, "arch": architecture(), "kernel": platform.KernelRelease(), "init": initName, "capabilities": []string{"ssh-dispatcher", "dispatcher-v1", "dispatcher-v2", "reservation-lease-v1", "operation-status-v1", "status-v3", "heartbeat", "local-mode", "power", "power-idle-guard-v1"}},
		"profile":      a.Config.Profile,
		"management":   map[string]any{"transport": "ssh", "port": a.Config.ManagementPort, "ready": serviceState(supervisor, "ssh.service") == "active" || serviceState(supervisor, "sshd.service") == "active", "dispatcher": true},
		"remoteAccess": map[string]any{"mode": remoteMode, "backend": "xrdp-xorg", "available": physicalAvailable, "ready": remoteReady, "issues": physicalIssues, "applicationId": a.Config.Application.ID, "user": a.Config.Application.User},
		"summary":      map[string]any{"state": stateName, "ready": ready, "issues": issues},
		"readiness": map[string]any{
			"physicalLab":  host.Capability{Available: physicalAvailable, Ready: physicalReady, Backend: "tiny-desk", Issues: physicalIssues},
			"wake":         host.Capability{Available: wakeSupported, Ready: wakeSupported && wakeEnabled && wakePersistent, Backend: "ethtool", Issues: wakeIssues},
			"fmu":          host.Capability{Available: fileExists("/opt/decentralabs/fmu-executor/app/main.py"), Ready: fmuReady, Backend: "native", Issues: capabilityIssues(fmuReady, "FMU Executor is not installed or its token/service is unavailable")},
			"remoteAccess": host.Capability{Available: physicalAvailable, Ready: remoteReady, Backend: "xrdp-xorg", Issues: physicalIssues},
		},
		"sessions":   map[string]any{"active": active, "localSessionActive": len(localSessions) > 0, "remoteSessionActive": hasLabUserRemote(remoteSessions), "remoteClientConnected": remoteClientConnected, "remoteClientStateKnown": remoteClientStateKnown, "labUserActive": hasLabUserRemote(remoteSessions), "labUserRemoteActive": hasLabUserRemote(remoteSessions), "remoteLabUserSessionIds": remoteLabUserSessionIDs, "localActive": len(localSessions), "remoteActive": len(remoteSessions), "queryOk": sessionsOK},
		"operations": a.latestOperation(), "localModeEnabled": a.localModeEnabled(),
		"reservationDisconnectClose": a.reservationDisconnectCloseStatus(),
		"identity":                   map[string]any{"hostname": a.Config.Name, "agentVersion": a.Config.Version, "contractVersion": "3.0.0", "dispatcherVersions": []int{1, 2}, "capabilities": []string{"reservation-lease-v1", "operation-status-v1"}},
		"localGraphics":              map[string]any{"present": platform.LocalGraphicsPresent(), "displayManager": "not_modified_by_lab_station"},
		"application":                map[string]any{"id": a.Config.Application.ID, "configured": applicationConfigured, "available": applicationConfigured, "commandHash": a.applicationHash(), "configHash": a.configurationHash()},
		"policy":                     map[string]any{"setup": "managed", "privilegedHelper": fileExists("/usr/lib/decentralabs/lab-station/labstation-helper"), "allowLocalSessionEviction": a.Config.AllowLocalSessionEviction, "rdpDisconnectedSession": rdpSessionPolicy},
		"wake":                       map[string]any{"interfaces": interfaces, "supported": wakeSupported, "enabled": wakeEnabled, "persistent": wakePersistent, "complianceIssues": wakeIssues},
		"power":                      a.powerCapabilities(),
		"fmuExecutor":                map[string]any{"mode": "native", "available": fileExists("/opt/decentralabs/fmu-executor/app/main.py"), "version": fileText("/opt/decentralabs/fmu-executor/VERSION"), "serviceState": fmuState, "ready": fmuReady, "tokenConfigured": fmuConfigured, "port": 8091},
		"supportTier":                "unverified",
		"platformSpecific":           map[string]any{"linux": map[string]any{"supervisor": initName, "packageManager": firstValue(host.DetectPackageManager())}},
	}
	return status
}

func (a *Agent) Artifact(name string) ([]byte, error) {
	var path string
	switch name {
	case "heartbeat", "status":
		// Dispatchers must report current readiness; the daemon snapshot may be
		// computed under a stricter systemd privilege context.
		return json.Marshal(a.Status())
	case "session-events":
		path = filepath.Join(a.Config.StateDir, "session-guard-events.jsonl")
	default:
		return nil, errors.New("artifact is not allowlisted")
	}
	data, err := os.ReadFile(path)
	if err == nil {
		return data, nil
	}
	return nil, err
}

func (a *Agent) localModeEnabled() bool {
	path := filepath.Join(a.Config.StateDir, "local-mode.flag")
	if a.Config.Profile != "hybrid" {
		_ = os.Remove(path)
		return false
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return false
	}
	if err != nil {
		return true
	}
	expires := localModeExpiry(raw)
	if !expires.IsZero() && time.Now().After(expires) {
		if err := os.Remove(path); err == nil || os.IsNotExist(err) {
			return false
		}
	}
	return true
}

func localModeExpiry(raw []byte) time.Time {
	var state struct {
		ExpiresAt string `json:"expiresAt"`
	}
	if json.Unmarshal(raw, &state) == nil && state.ExpiresAt != "" {
		expires, err := time.Parse(time.RFC3339Nano, state.ExpiresAt)
		if err == nil {
			return expires
		}
		// An explicit but invalid expiry is not evidence that local mode ended.
		return time.Time{}
	}
	created, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw)))
	if err != nil {
		// Marker-only and malformed legacy files stay active until explicit clear.
		return time.Time{}
	}
	return created.Add(8 * time.Hour)
}

func (a *Agent) localMode(action string, args []string) (int, string, string, map[string]any) {
	lock, lockErr := a.lockState()
	if lockErr != nil {
		return 2, "", "station state lock unavailable", map[string]any{"code": "STATION_STATE_LOCK_FAILED"}
	}
	defer unlockState(lock)
	path := filepath.Join(a.Config.StateDir, "local-mode.flag")
	if action == "status" {
		enabled := a.localModeEnabled()
		status := map[string]any{"enabled": enabled}
		if enabled {
			if raw, err := os.ReadFile(path); err == nil {
				expires := localModeExpiry(raw)
				if !expires.IsZero() {
					status["expiresAt"] = expires.UTC().Format(time.RFC3339Nano)
				}
			}
		}
		encoded, _ := json.Marshal(status)
		return 0, string(encoded), "", nil
	}
	if err := os.MkdirAll(a.Config.StateDir, 0750); err != nil {
		return 2, "", err.Error(), nil
	}
	if action == "clear" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return 2, "", err.Error(), nil
		}
		return 0, "local mode cleared", "", nil
	}
	if a.Config.Profile != "hybrid" {
		return 2, "", "local mode is only supported by the hybrid profile", map[string]any{"code": "STATION_PROFILE_UNSUPPORTED"}
	}
	ttl := 8 * time.Hour
	if len(args) > 0 {
		if !strings.HasPrefix(args[0], "--ttl=") {
			return 2, "", "local-mode accepts only --ttl=seconds", map[string]any{"code": "STATION_COMMAND_REJECTED"}
		}
		seconds, err := strconv.Atoi(strings.TrimPrefix(args[0], "--ttl="))
		if err != nil || seconds < 60 || seconds > 86400 {
			return 2, "", "local-mode TTL must be between 60 and 86400 seconds", map[string]any{"code": "STATION_COMMAND_REJECTED"}
		}
		ttl = time.Duration(seconds) * time.Second
	}
	leaseLock, err := lockLeaseJournal(a.Config.StateDir)
	if err != nil {
		return 2, "", "reservation state is unavailable; local mode was not enabled", map[string]any{"code": "STATION_JOURNAL_UNAVAILABLE"}
	}
	defer unlockState(leaseLock)
	leaseState, err := loadLeaseState(a.Config.StateDir)
	if err != nil {
		return 2, "", "reservation state is unavailable; local mode was not enabled", map[string]any{"code": "STATION_JOURNAL_UNAVAILABLE"}
	}
	if leaseState.Active != nil {
		return 2, "", "an active reservation prevents enabling local mode", map[string]any{"code": "STATION_LEASE_CONFLICT"}
	}
	_, remoteSessions, sessionsOK := a.hostRuntime().Sessions()
	if !sessionsOK {
		return 2, "", "session inventory unavailable; local mode was not enabled", map[string]any{"code": "STATION_SESSION_QUERY_FAILED"}
	}
	if hasLabUserRemote(remoteSessions) {
		return 2, "", "an active remote lab-user session prevents enabling local mode", map[string]any{"code": "STATION_REMOTE_SESSION_ACTIVE"}
	}
	now := time.Now().UTC()
	expires := now.Add(ttl)
	if err := atomicJSON(path, map[string]any{"enabled": true, "setAt": now.Format(time.RFC3339Nano), "expiresAt": expires.Format(time.RFC3339Nano)}); err != nil {
		return 2, "", err.Error(), nil
	}
	return 0, "local mode enabled", "", map[string]any{"expiresAt": expires.Format(time.RFC3339Nano)}
}

func (a *Agent) prepare(ctx context.Context, args []string) (int, string, string, map[string]any) {
	if err := ctx.Err(); err != nil {
		return 2, "", "session prepare was cancelled", map[string]any{"code": "STATION_OPERATION_CANCELLED", "retryable": true}
	}
	guardOptions, guardErr := parseSessionGuardOptions(args, a.Config.GuardGraceSeconds, false)
	if guardErr != nil {
		return 2, "", guardErr.Error(), map[string]any{"code": "STATION_COMMAND_REJECTED"}
	}
	if a.Config.Profile == "fmu-only" {
		return 2, "", "profile does not support a physical laboratory session", map[string]any{"code": "STATION_PROFILE_UNSUPPORTED", "retryable": true}
	}
	if a.localModeEnabled() {
		return 2, "", "local mode is active", map[string]any{"code": "STATION_LOCAL_MODE_ACTIVE", "retryable": true}
	}
	manualMaintenance, _ := ctx.Value(manualPrepareContextKey{}).(bool)
	local, remote, sessionsOK := a.hostRuntime().Sessions()
	if !sessionsOK {
		return 2, "", "session inventory unavailable; refusing to prepare station", map[string]any{"code": "STATION_SESSION_QUERY_FAILED", "retryable": true}
	}
	remoteTargets, remoteAuthorized := remoteLabUserHandoffTargets(remote, guardOptions.UnreservedRemoteLabUserSessionIDs)
	if !remoteAuthorized {
		if manualMaintenance {
			return manualPrepareRemoteSessionRefusal()
		}
		return remoteLabUserPrepareRefusal()
	}
	handoffSessions := joinSessionTargets(local, remoteTargets)
	localSessionDecision := localSessionPrepareDecision(a.Config.Profile, len(handoffSessions), a.Config.AllowLocalSessionEviction)
	if localSessionDecision == "refuse" {
		message := "unexpected local session on dedicated station"
		if a.Config.Profile == "hybrid" {
			message = "local user session is active; local-session eviction is disabled"
		}
		return 2, "", message, map[string]any{"code": "STATION_LOCAL_SESSION_ACTIVE", "sessions": handoffSessions, "retryable": true}
	}
	acknowledgedSessions := 0
	releasedSessionCount := 0
	if localSessionDecision == "notify-evict" {
		graceSeconds := guardOptions.GraceSeconds
		if graceSeconds < 30 {
			graceSeconds = 30
		}
		if err := a.hostRuntime().NotifyLocalUsers(guardOptions.Message); err != nil {
			a.logError("prepare-local-session-notification-failed", map[string]any{"error": err.Error()})
			return 2, "", "unable to notify local users; no session was released", map[string]any{"code": "STATION_SESSION_NOTIFICATION_FAILED", "retryable": true, "cleanupSkipped": true}
		}
		if err := a.waitSessionGrace(ctx, graceSeconds); err != nil {
			return 2, "", "session handoff was cancelled", map[string]any{"code": "STATION_GUARD_CANCELLED", "retryable": true}
		}
		if a.localModeEnabled() {
			return 2, "", "local mode became active during the session warning", map[string]any{"code": "STATION_LOCAL_MODE_ACTIVE", "retryable": true}
		}
		currentLocal, currentRemote, currentOK := a.hostRuntime().Sessions()
		currentRemoteTargets, authorized := remoteLabUserHandoffTargets(currentRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
		currentTargets := joinSessionTargets(currentLocal, currentRemoteTargets)
		if !currentOK {
			return 2, "", "session inventory became unavailable during the warning; no session was released", map[string]any{"code": "STATION_SESSION_QUERY_FAILED", "retryable": true}
		}
		if !authorized {
			return remoteLabUserPrepareRefusal()
		}
		if !sameSessionSnapshot(handoffSessions, currentTargets) {
			return 2, "", "session inventory changed during the warning; no session was released", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": true}
		}
		releasedSessionCount = len(currentTargets)
		releaseStarted := false
		for _, session := range currentTargets {
			latestLocal, latestRemote, latestOK := a.hostRuntime().Sessions()
			latestRemoteTargets, latestAuthorized := remoteLabUserHandoffTargets(latestRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
			latestTargets := joinSessionTargets(latestLocal, latestRemoteTargets)
			if !latestOK {
				return 2, "", "session inventory became unavailable before session release", map[string]any{"code": "STATION_SESSION_QUERY_FAILED", "retryable": !releaseStarted}
			}
			if !latestAuthorized {
				return remoteLabUserPrepareRefusal()
			}
			if !sameSessionSnapshot(currentTargets, latestTargets) {
				return 2, "", "session inventory changed during handoff; no further session was released", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": !releaseStarted}
			}
			if !sessionSnapshotContainsID(latestTargets, fmt.Sprint(session["id"])) {
				continue
			}
			if err := a.helper(ctx, helperSessionRequest(session, false, 0, false)); err != nil {
				return 2, "", "unable to release user session", map[string]any{"code": "STATION_SESSION_TERMINATION_FAILED", "retryable": !releaseStarted}
			}
			releaseStarted = true
		}
		remainingLocal, remainingRemote, currentOK := a.hostRuntime().Sessions()
		remainingRemoteTargets, authorized := remoteLabUserHandoffTargets(remainingRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
		if !currentOK || !authorized || len(remainingLocal) != 0 || len(remainingRemoteTargets) != 0 {
			return 2, "", "a user session remained active after the handoff", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": false}
		}
	} else if localSessionDecision == "evict" {
		if a.Config.Profile == "hybrid" {
			if !guardOptions.NoGuard {
				graceSeconds := guardOptions.GraceSeconds
				if graceSeconds < 30 {
					graceSeconds = 30
				}
				if !guardOptions.Notify {
					return localSessionAcknowledgementFailure(0, "session notification is disabled")
				}
				graceDeadline := time.Now().Add(time.Duration(graceSeconds) * time.Second)
				for _, session := range handoffSessions {
					latestLocal, latestRemote, latestOK := a.hostRuntime().Sessions()
					latestRemoteTargets, latestAuthorized := remoteLabUserHandoffTargets(latestRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
					latestTargets := joinSessionTargets(latestLocal, latestRemoteTargets)
					if !latestOK {
						return 2, "", "session inventory unavailable before the confirmation prompt", map[string]any{"code": "STATION_SESSION_QUERY_FAILED", "retryable": true, "cleanupSkipped": true}
					}
					if !latestAuthorized || !sameSessionSnapshot(handoffSessions, latestTargets) {
						return 2, "", "session inventory changed during confirmation; no session was closed", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": true, "cleanupSkipped": true}
					}
					if !sessionSnapshotContainsID(latestTargets, fmt.Sprint(session["id"])) {
						continue
					}
					remaining := remainingGraceSeconds(graceDeadline)
					if remaining <= 0 {
						currentLocal, currentRemote, currentOK := a.hostRuntime().Sessions()
						currentRemoteTargets, authorized := remoteLabUserHandoffTargets(currentRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
						currentTargets := joinSessionTargets(currentLocal, currentRemoteTargets)
						if !currentOK {
							return 2, "", "session inventory unavailable after the confirmation deadline", map[string]any{"code": "STATION_SESSION_QUERY_FAILED", "retryable": true, "cleanupSkipped": true}
						}
						if !authorized || !sameSessionSnapshot(handoffSessions, currentTargets) {
							return 2, "", "session inventory changed during confirmation; no session was closed", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": true, "cleanupSkipped": true}
						}
						if sessionSnapshotContainsID(currentTargets, fmt.Sprint(session["id"])) {
							return localSessionAcknowledgementFailure(acknowledgedSessions, "session acknowledgement timed out")
						}
						continue
					}
					if err := a.helper(ctx, helperSessionAcknowledgementRequest(session, guardOptions.Message, remaining)); err != nil {
						currentLocal, currentRemote, currentOK := a.hostRuntime().Sessions()
						currentRemoteTargets, authorized := remoteLabUserHandoffTargets(currentRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
						currentTargets := joinSessionTargets(currentLocal, currentRemoteTargets)
						if !currentOK {
							return 2, "", "session inventory unavailable after the confirmation prompt", map[string]any{"code": "STATION_SESSION_QUERY_FAILED", "retryable": true, "cleanupSkipped": true}
						}
						if !authorized || !sameSessionSnapshot(handoffSessions, currentTargets) {
							return 2, "", "session inventory changed during confirmation; no session was closed", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": true, "cleanupSkipped": true}
						}
						if sessionSnapshotContainsID(currentTargets, fmt.Sprint(session["id"])) {
							return localSessionAcknowledgementFailure(acknowledgedSessions, "session did not acknowledge the warning")
						}
						continue
					}
					acknowledgedSessions++
					currentLocal, currentRemote, currentOK := a.hostRuntime().Sessions()
					currentRemoteTargets, authorized := remoteLabUserHandoffTargets(currentRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
					currentTargets := joinSessionTargets(currentLocal, currentRemoteTargets)
					if !currentOK || !authorized || !sameSessionSnapshot(handoffSessions, currentTargets) {
						return 2, "", "session inventory changed during confirmation; no session was closed", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": true, "cleanupSkipped": true}
					}
				}
				if err := a.waitSessionGrace(ctx, remainingGraceSeconds(graceDeadline)); err != nil {
					return 2, "", "session guard was cancelled", map[string]any{"code": "STATION_GUARD_CANCELLED", "retryable": true}
				}
			}
			if a.localModeEnabled() {
				return 2, "", "local mode became active during the session guard", map[string]any{"code": "STATION_LOCAL_MODE_ACTIVE", "retryable": true}
			}
			currentLocal, currentRemote, currentOK := a.hostRuntime().Sessions()
			currentRemoteTargets, authorized := remoteLabUserHandoffTargets(currentRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
			currentTargets := joinSessionTargets(currentLocal, currentRemoteTargets)
			if !currentOK || !authorized || !sameSessionSnapshot(handoffSessions, currentTargets) {
				return 2, "", "local session inventory changed during the session guard", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": true}
			}
			releasedSessionCount = len(currentTargets)
			releaseStarted := false
			for _, session := range currentTargets {
				latestLocal, latestRemote, latestOK := a.hostRuntime().Sessions()
				latestRemoteTargets, latestAuthorized := remoteLabUserHandoffTargets(latestRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
				latestTargets := joinSessionTargets(latestLocal, latestRemoteTargets)
				if !latestOK {
					return 2, "", "session inventory became unavailable during session release", map[string]any{"code": "STATION_SESSION_QUERY_FAILED", "retryable": !releaseStarted}
				}
				if !latestAuthorized || !sameSessionSnapshot(currentTargets, latestTargets) {
					return 2, "", "session inventory changed during session release", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": !releaseStarted}
				}
				if !sessionSnapshotContainsID(latestTargets, fmt.Sprint(session["id"])) {
					continue
				}
				if a.localModeEnabled() {
					return 2, "", "local mode became active during session release", map[string]any{"code": "STATION_LOCAL_MODE_ACTIVE", "retryable": !releaseStarted}
				}
				if err := a.helper(ctx, helperSessionRequest(session, false, 0, false)); err != nil {
					return 2, "", "unable to release user session", map[string]any{"code": "STATION_SESSION_TERMINATION_FAILED"}
				}
				releaseStarted = true
			}
			remainingLocal, remainingRemote, currentOK := a.hostRuntime().Sessions()
			remainingRemoteTargets, authorized := remoteLabUserHandoffTargets(remainingRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
			if !currentOK || !authorized || len(remainingLocal) != 0 || len(remainingRemoteTargets) != 0 {
				return 2, "", "session inventory changed or a user session remained active after release", map[string]any{"code": "STATION_SESSION_CHANGED"}
			}
		}
	} else {
		currentLocal, currentRemote, currentOK := a.hostRuntime().Sessions()
		currentRemoteTargets, authorized := remoteLabUserHandoffTargets(currentRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
		if !currentOK {
			return 2, "", "station state changed while preparing", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": true}
		}
		if !authorized || len(currentRemoteTargets) > 0 {
			if manualMaintenance {
				return manualPrepareRemoteSessionRefusal()
			}
			return remoteLabUserPrepareRefusal()
		}
		if len(currentLocal) != 0 || a.localModeEnabled() {
			return 2, "", "station state changed while preparing", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": true}
		}
	}
	currentLocal, currentRemote, currentOK := a.hostRuntime().Sessions()
	if !currentOK {
		return 2, "", "session inventory unavailable before cleanup; no cleanup ran", map[string]any{"code": "STATION_SESSION_QUERY_FAILED", "retryable": true}
	}
	currentRemoteTargets, authorized := remoteLabUserHandoffTargets(currentRemote, guardOptions.UnreservedRemoteLabUserSessionIDs)
	if !authorized || len(currentRemoteTargets) > 0 {
		if manualMaintenance {
			return manualPrepareRemoteSessionRefusal()
		}
		return remoteLabUserPrepareRefusal()
	}
	if len(currentLocal) > 0 {
		return 2, "", "a new local session became active before cleanup; no cleanup ran", map[string]any{"code": "STATION_SESSION_CHANGED", "retryable": true}
	}
	if err := ctx.Err(); err != nil {
		return 2, "", "session prepare was cancelled", map[string]any{"code": "STATION_OPERATION_CANCELLED"}
	}
	cleanupWarnings := []string{}
	if a.Config.Profile != "fmu-only" {
		if err := a.cleanFMUExecutorState(ctx); err != nil {
			cleanupWarnings = append(cleanupWarnings, "FMU Executor state could not be fully cleaned")
			a.logWarning("prepare-cleanup-warning", map[string]any{"error": err.Error()})
		}
		cleanWorkData := a.cleanWorkData
		var cleanupErr error
		if cleanWorkData != nil {
			cleanupErr = cleanWorkData()
		} else {
			cleanupErr = a.helper(ctx, map[string]any{"operation": "tiny-desk-clean"})
		}
		if cleanupErr != nil {
			cleanupWarnings = append(cleanupWarnings, "Tiny Desk working data could not be fully cleaned")
			a.logWarning("prepare-cleanup-warning", map[string]any{"error": cleanupErr.Error()})
		}
	}
	if err := ctx.Err(); err != nil {
		return 2, "", "session prepare was cancelled", map[string]any{"code": "STATION_OPERATION_CANCELLED"}
	}
	_ = os.MkdirAll(a.Config.StateDir, 0750)
	a.appendEvent(map[string]any{"kind": "prepare-session", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "sessionsReleased": releasedSessionCount, "acknowledgedSessions": acknowledgedSessions, "guardBypassed": guardOptions.NoGuard && localSessionDecision == "evict", "cleanupWarnings": cleanupWarnings})
	if len(cleanupWarnings) > 0 {
		message := "station preparation requires recovery because cleanup was incomplete"
		return 2, "", message, map[string]any{"code": "STATION_PREPARE_CLEANUP_FAILED", "profile": a.Config.Profile, "releasedSessions": releasedSessionCount, "acknowledgedSessions": acknowledgedSessions, "cleanupWarnings": cleanupWarnings}
	}
	return 0, "station prepared", "", map[string]any{"profile": a.Config.Profile, "releasedSessions": releasedSessionCount, "acknowledgedSessions": acknowledgedSessions, "guardBypassed": guardOptions.NoGuard && localSessionDecision == "evict", "cleanupWarnings": cleanupWarnings}
}

func remoteLabUserHandoffTargets(remoteSessions []map[string]any, authorizedIDs []string) ([]map[string]any, bool) {
	authorized := make(map[string]bool, len(authorizedIDs))
	for _, id := range authorizedIDs {
		if !validSessionIdentifier(id) || authorized[id] {
			return nil, false
		}
		authorized[id] = true
	}
	targets := make([]map[string]any, 0)
	for _, session := range remoteSessions {
		if !strings.EqualFold(fmt.Sprint(session["user"]), "labuser") {
			continue
		}
		id := fmt.Sprint(session["id"])
		if !isTinyDeskRemoteSession(session) || !authorized[id] {
			return nil, false
		}
		targets = append(targets, session)
	}
	return targets, true
}

func joinSessionTargets(localSessions, remoteSessions []map[string]any) []map[string]any {
	targets := make([]map[string]any, 0, len(localSessions)+len(remoteSessions))
	targets = append(targets, localSessions...)
	targets = append(targets, remoteSessions...)
	return targets
}

func dedicatedLocalReleaseTargets(sessions []map[string]any) []map[string]any {
	targets := make([]map[string]any, 0, len(sessions))
	for _, session := range sessions {
		if session["kind"] != "local" {
			continue
		}
		if active, ok := session["active"].(bool); ok && !active {
			continue
		}
		user, _ := session["user"].(string)
		user = strings.TrimSpace(user)
		if user == "" || strings.EqualFold(user, "labuser") {
			continue
		}
		targets = append(targets, session)
	}
	return targets
}

func isTinyDeskRemoteSession(session map[string]any) bool {
	if !strings.EqualFold(fmt.Sprint(session["user"]), "labuser") || !strings.EqualFold(fmt.Sprint(session["type"]), "x11") {
		return false
	}
	remote, ok := session["remote"].(bool)
	if !ok {
		return false
	}
	seat := strings.TrimSpace(fmt.Sprint(session["seat"]))
	return remote || (!remote && seat == "")
}

func localSessionAcknowledgementFailure(acknowledged int, reason string) (int, string, string, map[string]any) {
	message := "local session was not acknowledged; no session was closed. " + reason + ". Retry Prepare after the local user can respond or signs out."
	if reason == "session notification is disabled" {
		message = "local-session acknowledgement is required, but the confirmation prompt is disabled; no session was closed. Enable the prompt or use the explicit --no-guard administrative bypass."
	}
	return 2, "", message, map[string]any{"code": "STATION_SESSION_ACKNOWLEDGEMENT_REQUIRED", "retryable": true, "cleanupSkipped": true, "acknowledgedSessions": acknowledged}
}

func remainingGraceSeconds(deadline time.Time) int {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return 0
	}
	return int((remaining + time.Second - 1) / time.Second)
}

func (a *Agent) waitSessionGrace(ctx context.Context, seconds int) error {
	if a.waitGraceFn != nil {
		return a.waitGraceFn(ctx, seconds)
	}
	return waitGrace(ctx, seconds)
}

func manualPrepareRemoteSessionRefusal() (int, string, string, map[string]any) {
	message := "Manual Prepare deletes LABUSER temporary files, Downloads, and lab scratch data and may interrupt open apps. An active remote LABUSER session was detected, so no cleanup ran. Wait for it to disconnect before retrying."
	return 2, "", message, map[string]any{"code": "STATION_REMOTE_SESSION_ACTIVE", "retryable": true, "cleanupSkipped": true}
}

func remoteLabUserPrepareRefusal() (int, string, string, map[string]any) {
	return 2, "", "an active remote LABUSER session is using the Station; no reservation Prepare ran", map[string]any{"code": "STATION_REMOTE_SESSION_ACTIVE", "retryable": true, "cleanupSkipped": true}
}

func localSessionPrepareDecision(profile string, localSessionCount int, allowEviction bool) string {
	if localSessionCount <= 0 {
		return "continue"
	}
	if profile == "dedicated" {
		return "notify-evict"
	}
	if profile == "hybrid" && allowEviction {
		return "evict"
	}
	return "refuse"
}

func (a *Agent) release(ctx context.Context, args []string) (int, string, string, map[string]any) {
	if err := ctx.Err(); err != nil {
		return 2, "", "session release was cancelled", map[string]any{"code": "STATION_OPERATION_CANCELLED", "retryable": true}
	}
	if a.Config.Profile == "fmu-only" {
		return 2, "", "profile does not support a physical laboratory session", map[string]any{"code": "STATION_PROFILE_UNSUPPORTED", "retryable": false}
	}
	reboot := false
	requireRDPDisconnected := false
	protectLocalSessions := false
	rebootTimeout := 0
	rebootTimeoutProvided := false
	for _, arg := range args {
		key, value, hasValue := strings.Cut(arg, "=")
		switch key {
		case "--require-rdp-disconnected":
			requireRDPDisconnected = true
		case "--protect-local-sessions":
			if hasValue {
				return 2, "", "--protect-local-sessions does not take a value", map[string]any{"code": "STATION_COMMAND_REJECTED", "retryable": false}
			}
			protectLocalSessions = true
		case "--reboot":
			enabled, err := booleanOptionValue(value, hasValue, true)
			if err != nil {
				return 2, "", err.Error(), map[string]any{"code": "STATION_COMMAND_REJECTED", "retryable": false}
			}
			reboot = enabled
		case "--reboot-timeout":
			if !hasValue {
				return 2, "", "reboot timeout requires --reboot-timeout=seconds", map[string]any{"code": "STATION_COMMAND_REJECTED", "retryable": false}
			}
			seconds, err := strconv.Atoi(value)
			if err != nil || seconds < 0 || seconds > 30 {
				return 2, "", "reboot timeout must be between 0 and 30 seconds", map[string]any{"code": "STATION_COMMAND_REJECTED", "retryable": false}
			}
			rebootTimeout = seconds
			rebootTimeoutProvided = true
		}
	}
	local, remote, sessionsOK := a.hostRuntime().Sessions()
	if !sessionsOK {
		return 2, "", "session inventory unavailable; refusing to release station", map[string]any{"code": "STATION_SESSION_QUERY_FAILED", "retryable": true}
	}
	if protectLocalSessions {
		if a.localModeEnabled() {
			return 2, "", "local mode is active; automatic Release was deferred", map[string]any{"code": "STATION_LOCAL_MODE_ACTIVE", "retryable": true}
		}
		if safe, reason := expiredLeaseSessionSafety(a.Config.Profile, local, remote); !safe {
			return 2, "", "automatic Release was deferred: " + reason, map[string]any{"code": "STATION_RELEASE_PROTECTED_SESSION_ACTIVE", "retryable": true}
		}
	}
	administrativeRelease, _ := ctx.Value(administrativeReleaseContextKey{}).(bool)
	if administrativeRelease && hasLabUserRemote(remote) {
		return 2, "", "an active remote LABUSER session is protected; administrative Release did not run", map[string]any{"code": "STATION_REMOTE_SESSION_ACTIVE", "retryable": true}
	}
	if requireRDPDisconnected {
		if connected, known := a.hostRuntime().RDPClientsConnected(); !known {
			return 2, "", "RDP connection state is unavailable; refusing automatic session release", map[string]any{"code": "STATION_RDP_CLIENT_STATE_UNKNOWN", "retryable": true}
		} else if connected {
			return 2, "", "an RDP client reconnected; automatic session release was cancelled", map[string]any{"code": "STATION_RDP_CLIENT_CONNECTED", "retryable": false}
		}
	}
	localTerminationRetryable := false
	terminated, closedLocal, closeFailureCode, closeFailure := func() (int, int, string, string) {
		a.disconnectMu.Lock()
		defer a.disconnectMu.Unlock()

		currentLocal, currentRemote, currentKnown := a.hostRuntime().Sessions()
		if !currentKnown {
			return 0, 0, "STATION_SESSION_QUERY_FAILED", "session inventory became unavailable before session release"
		}
		if protectLocalSessions {
			if a.localModeEnabled() {
				return 0, 0, "STATION_LOCAL_MODE_ACTIVE", "local mode became active before automatic session release"
			}
			if safe, reason := expiredLeaseSessionSafety(a.Config.Profile, currentLocal, currentRemote); !safe {
				return 0, 0, "STATION_RELEASE_PROTECTED_SESSION_ACTIVE", "automatic Release was deferred: " + reason
			}
		}
		closed := 0
		closedLocalSessions := 0
		for _, session := range currentRemote {
			if !isTinyDeskRemoteSession(session) {
				continue
			}
			if requireRDPDisconnected {
				if connected, known := a.hostRuntime().RDPClientsConnected(); !known {
					return closed, closedLocalSessions, "STATION_RDP_CLIENT_STATE_UNKNOWN", "RDP connection state is unavailable; refusing automatic session release"
				} else if connected {
					return closed, closedLocalSessions, "STATION_RDP_CLIENT_CONNECTED", "an RDP client reconnected; automatic session release was cancelled"
				}
			}
			if err := a.helper(ctx, helperSessionRequest(session, true, a.Config.Application.CloseTimeoutSeconds, true)); err != nil {
				return closed, closedLocalSessions, "STATION_SESSION_TERMINATION_FAILED", "unable to close Tiny Desk session: " + err.Error()
			}
			closed++
		}
		if a.Config.Profile == "dedicated" {
			localTargets := dedicatedLocalReleaseTargets(currentLocal)
			for _, session := range localTargets {
				latestLocal, _, latestKnown := a.hostRuntime().Sessions()
				if !latestKnown {
					return closed, closedLocalSessions, "STATION_SESSION_QUERY_FAILED", "session inventory became unavailable before local session release"
				}
				latestTargets := dedicatedLocalReleaseTargets(latestLocal)
				if !sameSessionSnapshot(localTargets, latestTargets) {
					return closed, closedLocalSessions, "STATION_SESSION_CHANGED", "local session inventory changed during Release"
				}
				if !sessionSnapshotContainsID(latestTargets, fmt.Sprint(session["id"])) {
					continue
				}
				if err := a.helper(ctx, helperSessionRequest(session, false, 0, false)); err != nil {
					latestLocal, _, latestKnown = a.hostRuntime().Sessions()
					if !latestKnown {
						return closed, closedLocalSessions, "STATION_SESSION_QUERY_FAILED", "session inventory became unavailable after local session release"
					}
					latestTargets = dedicatedLocalReleaseTargets(latestLocal)
					if !sameSessionSnapshot(localTargets, latestTargets) {
						return closed, closedLocalSessions, "STATION_SESSION_CHANGED", "local session inventory changed during Release"
					}
					if !sessionSnapshotContainsID(latestTargets, fmt.Sprint(session["id"])) {
						closedLocalSessions++
						continue
					}
					localTerminationRetryable = true
					return closed, closedLocalSessions, "STATION_SESSION_TERMINATION_FAILED", "unable to close local session: " + err.Error()
				}
				closedLocalSessions++
			}
			remainingLocal, _, remainingKnown := a.hostRuntime().Sessions()
			if !remainingKnown {
				return closed, closedLocalSessions, "STATION_SESSION_QUERY_FAILED", "session inventory became unavailable after local session release"
			}
			remainingTargets := dedicatedLocalReleaseTargets(remainingLocal)
			if !sameSessionSnapshot(localTargets, remainingTargets) {
				return closed, closedLocalSessions, "STATION_SESSION_CHANGED", "local session inventory changed during Release"
			}
			if len(remainingTargets) > 0 {
				localTerminationRetryable = true
				return closed, closedLocalSessions, "STATION_SESSION_TERMINATION_FAILED", "a local non-LABUSER session remains active after Release"
			}
		}
		return closed, closedLocalSessions, "", ""
	}()
	if closeFailure != "" {
		retryable := closeFailureCode == "STATION_RDP_CLIENT_STATE_UNKNOWN" ||
			closeFailureCode == "STATION_SESSION_QUERY_FAILED" ||
			closeFailureCode == "STATION_SESSION_CHANGED" ||
			(closeFailureCode == "STATION_SESSION_TERMINATION_FAILED" && localTerminationRetryable) ||
			closeFailureCode == "STATION_RELEASE_PROTECTED_SESSION_ACTIVE"
		return 2, "", closeFailure, map[string]any{
			"code": closeFailureCode, "retryable": retryable,
			"closedLabuserSessions": terminated, "closedLocalSessions": closedLocal,
		}
	}
	rebootScheduled := false
	rebootDeferred := false
	rebootReason := ""
	fmuCleanupAttempted := false
	fmuCleanupCompleted := false
	releaseMetadata := func() map[string]any {
		metadata := map[string]any{
			"profile":               a.Config.Profile,
			"closedLabuserSessions": terminated,
			"closedLocalSessions":   closedLocal,
			"fmuCleanupAttempted":   fmuCleanupAttempted,
			"fmuCleanupCompleted":   fmuCleanupCompleted,
			"retryable":             false,
			"rebootRequested":       reboot,
			"rebootScheduled":       rebootScheduled,
			"rebootDeferred":        rebootDeferred,
		}
		if rebootReason != "" {
			metadata["rebootReason"] = rebootReason
		}
		if reboot || rebootTimeoutProvided {
			metadata["rebootTimeout"] = rebootTimeout
		}
		return metadata
	}
	recordReleaseEvent := func() {
		event := map[string]any{
			"kind":                  "release-session",
			"timestamp":             time.Now().UTC().Format(time.RFC3339Nano),
			"closedLabuserSessions": terminated,
			"closedLocalSessions":   closedLocal,
			"fmuCleanupAttempted":   fmuCleanupAttempted,
			"fmuCleanupCompleted":   fmuCleanupCompleted,
			"retryable":             false,
			"rebootRequested":       reboot,
			"rebootScheduled":       rebootScheduled,
			"rebootDeferred":        rebootDeferred,
		}
		if rebootReason != "" {
			event["rebootReason"] = rebootReason
		}
		if reboot || rebootTimeoutProvided {
			event["rebootTimeout"] = rebootTimeout
		}
		a.appendEvent(event)
	}
	if protectLocalSessions {
		if a.localModeEnabled() {
			fmuCleanupAttempted = false
			recordReleaseEvent()
			metadata := releaseMetadata()
			metadata["code"] = "STATION_LOCAL_MODE_ACTIVE"
			return 2, "automatic Release was deferred because local mode became active", "", metadata
		}
		currentLocal, currentRemote, currentKnown := a.hostRuntime().Sessions()
		if !currentKnown {
			fmuCleanupAttempted = false
			recordReleaseEvent()
			metadata := releaseMetadata()
			metadata["code"] = "STATION_SESSION_QUERY_FAILED"
			return 2, "session inventory became unavailable before FMU cleanup", "", metadata
		}
		if safe, reason := expiredLeaseSessionSafety(a.Config.Profile, currentLocal, currentRemote); !safe {
			fmuCleanupAttempted = false
			recordReleaseEvent()
			metadata := releaseMetadata()
			metadata["code"] = "STATION_RELEASE_PROTECTED_SESSION_ACTIVE"
			metadata["reason"] = reason
			return 2, "automatic Release was deferred before FMU cleanup: " + reason, "", metadata
		}
	}
	fmuCleanupAttempted = true
	if err := a.cleanFMUExecutorState(ctx); err != nil {
		a.logError("release-fmu-cleanup-failed", map[string]any{"error": err.Error()})
		if reboot {
			rebootDeferred = true
			rebootReason = "FMU Executor cleanup failed"
		}
		recordReleaseEvent()
		metadata := releaseMetadata()
		metadata["code"] = "STATION_FMU_CLEANUP_FAILED"
		return 2, "Release-session failed because FMU Executor sessions or temporary state could not be fully cleaned", "", metadata
	}
	fmuCleanupCompleted = true
	if reboot {
		deadline := time.Now().Add(time.Duration(rebootTimeout) * time.Second)
		for {
			local, remote, sessionsOK := a.hostRuntime().Sessions()
			if !sessionsOK {
				rebootDeferred = true
				rebootReason = "session query failed"
				recordReleaseEvent()
				return 1, "station released; reboot deferred because session inventory is unavailable", "", releaseMetadata()
			}
			if len(local) == 0 && !hasLabUserRemote(remote) {
				break
			}
			if rebootTimeout == 0 || !time.Now().Before(deadline) {
				rebootDeferred = true
				rebootReason = "active user sessions"
				recordReleaseEvent()
				return 1, "station released; reboot deferred while users are active", "", releaseMetadata()
			}
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				rebootDeferred = true
				rebootReason = "reboot wait cancelled"
				recordReleaseEvent()
				return 1, "station released; reboot wait was cancelled", "", releaseMetadata()
			case <-timer.C:
			}
		}
		if err := a.helper(ctx, map[string]any{"operation": "power-reboot"}); err != nil {
			rebootDeferred = true
			rebootReason = "reboot request failed"
			recordReleaseEvent()
			return 1, "station released; reboot request failed", "", releaseMetadata()
		}
		rebootScheduled = true
	}
	recordReleaseEvent()
	return 0, "station released", "", releaseMetadata()
}

func helperSessionRequest(session map[string]any, force bool, closeTimeoutSeconds int, terminateOnCloseFailure bool) map[string]any {
	remote := "no"
	switch value := session["remote"].(type) {
	case bool:
		if value {
			remote = "yes"
		}
	case string:
		remote = value
	}
	return map[string]any{
		"operation":               "terminate-session",
		"sessionId":               fmt.Sprint(session["id"]),
		"sessionUser":             fmt.Sprint(session["user"]),
		"sessionRemote":           remote,
		"sessionSeat":             fmt.Sprint(session["seat"]),
		"sessionType":             fmt.Sprint(session["type"]),
		"forceSession":            force,
		"terminateOnCloseFailure": terminateOnCloseFailure,
		"closeTimeoutSeconds":     closeTimeoutSeconds,
	}
}

func helperSessionAcknowledgementRequest(session map[string]any, message string, timeoutSeconds int) map[string]any {
	remote := "no"
	switch value := session["remote"].(type) {
	case bool:
		if value {
			remote = "yes"
		}
	case string:
		remote = value
	}
	return map[string]any{
		"operation":      "confirm-local-session",
		"sessionId":      fmt.Sprint(session["id"]),
		"sessionUser":    fmt.Sprint(session["user"]),
		"sessionRemote":  remote,
		"sessionSeat":    fmt.Sprint(session["seat"]),
		"sessionType":    fmt.Sprint(session["type"]),
		"message":        message,
		"timeoutSeconds": timeoutSeconds,
	}
}

func sameSessionSnapshot(before, after []map[string]any) bool {
	if len(after) > len(before) {
		return false
	}
	original := make(map[string]map[string]any, len(before))
	for _, session := range before {
		id := fmt.Sprint(session["id"])
		if _, exists := original[id]; exists {
			return false
		}
		original[id] = session
	}
	index := make(map[string]map[string]any, len(after))
	for _, session := range after {
		id := fmt.Sprint(session["id"])
		if _, exists := index[id]; exists {
			return false
		}
		index[id] = session
	}
	for id, current := range index {
		session, found := original[id]
		if !found || fmt.Sprint(current["user"]) != fmt.Sprint(session["user"]) || fmt.Sprint(current["remote"]) != fmt.Sprint(session["remote"]) || fmt.Sprint(current["seat"]) != fmt.Sprint(session["seat"]) || fmt.Sprint(current["type"]) != fmt.Sprint(session["type"]) {
			return false
		}
	}
	return true
}

func sessionSnapshotContainsID(sessions []map[string]any, expectedID string) bool {
	for _, session := range sessions {
		if fmt.Sprint(session["id"]) == expectedID {
			return true
		}
	}
	return false
}

type sessionGuardOptions struct {
	GraceSeconds                      int
	Message                           string
	Notify                            bool
	NoGuard                           bool
	User                              string
	UnreservedRemoteLabUserSessionIDs []string
}

func parseSessionGuardOptions(args []string, defaultGrace int, allowUser bool) (sessionGuardOptions, error) {
	options := sessionGuardOptions{GraceSeconds: defaultGrace, Message: "A remote laboratory reservation is starting. Save your work; this session will close after the grace period.", Notify: true}
	authorizationSeen := false
	for _, arg := range args {
		key, value, hasValue := strings.Cut(arg, "=")
		switch key {
		case "--guard-grace", "--grace":
			if !hasValue {
				return options, errors.New("guard grace requires --guard-grace=seconds")
			}
			seconds, err := strconv.Atoi(value)
			if err != nil || seconds < 0 || seconds > 90 {
				return options, errors.New("guard grace must be between 0 and 90 seconds")
			}
			options.GraceSeconds = seconds
		case "--guard-message", "--message":
			if !hasValue || strings.TrimSpace(value) == "" || len(value) > 256 {
				return options, errors.New("guard message must contain 1 to 256 characters")
			}
			options.Message = value
		case "--guard-notify":
			enabled, err := booleanOptionValue(value, hasValue, true)
			if err != nil {
				return options, err
			}
			options.Notify = enabled
		case "--guard-silent", "--silent", "--no-notify":
			enabled, err := booleanOptionValue(value, hasValue, true)
			if err != nil {
				return options, err
			}
			options.Notify = !enabled
		case "--no-guard":
			enabled, err := booleanOptionValue(value, hasValue, true)
			if err != nil {
				return options, err
			}
			options.NoGuard = enabled
		case "--user":
			if !allowUser {
				return options, errors.New("user targeting is available only for session guard")
			}
			if !hasValue || !validLocalUsername(value) {
				return options, errors.New("session guard user is invalid")
			}
			options.User = value
		case "--unreserved-remote-labuser-sessions":
			if authorizationSeen {
				return options, errors.New("remote LABUSER session authorization may be supplied only once")
			}
			authorizationSeen = true
			if !hasValue {
				return options, errors.New("remote LABUSER session authorization requires session IDs")
			}
			ids, err := parseRemoteSessionAuthorization(value)
			if err != nil {
				return options, err
			}
			options.UnreservedRemoteLabUserSessionIDs = ids
		}
	}
	return options, nil
}

func parseRemoteSessionAuthorization(value string) ([]string, error) {
	parts := strings.Split(value, ",")
	if len(parts) == 0 || len(parts) > 32 {
		return nil, errors.New("remote LABUSER session authorization has an invalid number of session IDs")
	}
	seen := make(map[string]bool, len(parts))
	ids := make([]string, 0, len(parts))
	for _, id := range parts {
		if !validSessionIdentifier(id) || seen[id] {
			return nil, errors.New("remote LABUSER session authorization contains an invalid or duplicate session ID")
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

func validSessionIdentifier(value string) bool {
	if len(value) < 1 || len(value) > 64 {
		return false
	}
	for index, char := range value {
		alphaNumeric := char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9'
		if index == 0 && !alphaNumeric {
			return false
		}
		if !alphaNumeric && !strings.ContainsRune("_.:-", char) {
			return false
		}
	}
	return true
}

func booleanOptionValue(value string, hasValue, defaultValue bool) (bool, error) {
	if !hasValue {
		return defaultValue, nil
	}
	if value == "true" {
		return true, nil
	}
	if value == "false" {
		return false, nil
	}
	return false, errors.New("guard boolean option must be true or false")
}
func validLocalUsername(value string) bool {
	if len(value) < 1 || len(value) > 64 {
		return false
	}
	for _, char := range value {
		if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || strings.ContainsRune("_.-", char)) {
			return false
		}
	}
	return true
}
func waitGrace(ctx context.Context, seconds int) error {
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (a *Agent) guard(ctx context.Context, args []string) (int, string, string, map[string]any) {
	options, err := parseSessionGuardOptions(args, a.Config.GuardGraceSeconds, true)
	if err != nil {
		return 2, "", err.Error(), map[string]any{"code": "STATION_COMMAND_REJECTED"}
	}
	lock, err := a.lockState()
	if err != nil {
		return 2, "", "station state lock unavailable", map[string]any{"code": "STATION_STATE_LOCK_FAILED"}
	}
	defer unlockState(lock)
	a.mu.Lock()
	defer a.mu.Unlock()
	local, _, ok := a.hostRuntime().Sessions()
	if !ok {
		return 1, "session inventory unavailable", "", map[string]any{"queryOk": false}
	}
	selected := filterUserSessions(local, options.User)
	notificationDelivered := false
	if len(selected) > 0 && !options.NoGuard {
		if options.Notify {
			if err := a.hostRuntime().NotifyLocalUsers(options.Message); err == nil {
				notificationDelivered = true
			}
		}
		if options.GraceSeconds > 0 {
			if err := a.waitSessionGrace(ctx, options.GraceSeconds); err != nil {
				return 2, "", "session guard was cancelled", map[string]any{"code": "STATION_GUARD_CANCELLED"}
			}
		}
		local, _, ok = a.hostRuntime().Sessions()
		if !ok {
			return 1, "session inventory unavailable after guard", "", map[string]any{"queryOk": false}
		}
		selected = filterUserSessions(local, options.User)
	}
	requestedNotification := options.Notify && !options.NoGuard
	a.appendEvent(map[string]any{"kind": "session-guard", "timestamp": time.Now().UTC().Format(time.RFC3339Nano), "user": options.User, "graceSeconds": options.GraceSeconds, "notified": notificationDelivered, "activeSessions": len(selected)})
	code := 0
	message := fmt.Sprintf("%d local sessions remain", len(selected))
	if len(selected) > 0 || requestedNotification && !notificationDelivered {
		code = 1
	}
	return code, message, "", map[string]any{"localSessions": selected, "queryOk": true, "graceSeconds": options.GraceSeconds, "notificationRequested": requestedNotification, "notificationDelivered": notificationDelivered, "noGuard": options.NoGuard}
}
func filterUserSessions(sessions []map[string]any, user string) []map[string]any {
	if user == "" {
		return sessions
	}
	selected := []map[string]any{}
	for _, session := range sessions {
		if session["user"] == user {
			selected = append(selected, session)
		}
	}
	return selected
}

func (a *Agent) power(ctx context.Context, args []string) (int, string, string, map[string]any) {
	action := args[0]
	if action == "hibernate" && !a.hostRuntime().HibernateSupported() {
		return 2, "", "hibernate is unsupported or has no active swap target", map[string]any{"code": "STATION_POWER_UNSUPPORTED"}
	}
	delay := 0
	reason := "requested by Lab Gateway"
	requireWake := false
	requireIdle := false
	for _, arg := range args[1:] {
		key, value, hasValue := strings.Cut(arg, "=")
		switch key {
		case "--delay":
			if !hasValue {
				return 2, "", "power delay requires --delay=seconds", map[string]any{"code": "STATION_COMMAND_REJECTED"}
			}
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 0 || parsed > 3600 {
				return 2, "", "power delay must be between 0 and 3600 seconds", map[string]any{"code": "STATION_COMMAND_REJECTED"}
			}
			delay = parsed
		case "--reason":
			if !hasValue || strings.TrimSpace(value) == "" || len(value) > 128 {
				return 2, "", "power reason must contain 1 to 128 characters", map[string]any{"code": "STATION_COMMAND_REJECTED"}
			}
			reason = value
		case "--require-wake":
			requireWake = !hasValue || value == "true"
			if hasValue && value != "true" && value != "false" {
				return 2, "", "--require-wake must be true or false", map[string]any{"code": "STATION_COMMAND_REJECTED"}
			}
		case "--require-idle":
			if hasValue || action != "shutdown" {
				return 2, "", "--require-idle is only supported for shutdown", map[string]any{
					"code": "STATION_COMMAND_REJECTED",
				}
			}
			requireIdle = true
		default:
			return 2, "", "power option is not allowlisted", map[string]any{"code": "STATION_COMMAND_REJECTED"}
		}
	}
	platform := a.hostRuntime()
	if requireWake {
		interfaces := platform.NetworkInterfaces()
		wakeSupported, wakeEnabled := platform.WakeStatus(interfaces)
		wakePersistent := platform.WakePersistent(interfaces)
		if !wakeSupported || !wakeEnabled || !wakePersistent {
			return 2, "", "Wake-on-LAN is not enabled persistently on a supported interface", map[string]any{"code": "STATION_WAKE_NOT_READY"}
		}
	}
	if requireIdle {
		if reason := a.shutdownIdleBlockReason(platform); reason != "" {
			return 2, "", "shutdown blocked: " + reason, map[string]any{
				"code": "STATION_SHUTDOWN_BLOCKED", "reason": reason,
			}
		}
	}
	if delay > 0 {
		timer := time.NewTimer(time.Duration(delay) * time.Second)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return 2, "", "power action cancelled", map[string]any{"code": "STATION_POWER_CANCELLED"}
		case <-timer.C:
		}
	}
	if requireIdle {
		if reason := a.shutdownIdleBlockReason(platform); reason != "" {
			return 2, "", "shutdown blocked: " + reason, map[string]any{
				"code": "STATION_SHUTDOWN_BLOCKED", "reason": reason,
			}
		}
	}
	interfaces := platform.NetworkInterfaces()
	wakeSupported, wakeEnabled := platform.WakeStatus(interfaces)
	wakePersistent := platform.WakePersistent(interfaces)
	if requireWake && (!wakeSupported || !wakeEnabled || !wakePersistent) {
		return 2, "", "Wake-on-LAN is not enabled persistently on a supported interface", map[string]any{"code": "STATION_WAKE_NOT_READY"}
	}
	operation := "power-" + action
	if err := a.helper(ctx, map[string]any{"operation": operation}); err != nil {
		return 2, "", "privileged power operation failed", map[string]any{"code": "STATION_POWER_FAILED"}
	}
	warning := ""
	if action == "shutdown" && (!wakeSupported || !wakeEnabled || !wakePersistent) {
		warning = "shutdown requested, but Wake-on-LAN is not ready persistently"
	}
	code := 0
	if warning != "" {
		code = 1
	}
	return code, action + " requested", "", map[string]any{"action": action, "requested": true, "reason": reason, "delaySeconds": delay, "wakeReady": wakeSupported && wakeEnabled && wakePersistent, "warning": warning}
}

func (a *Agent) shutdownIdleBlockReason(platform host.Runtime) string {
	if a.localModeEnabled() {
		return "local mode is active"
	}
	localSessions, remoteSessions, sessionsOK := platform.Sessions()
	if !sessionsOK {
		return "session inventory is unavailable"
	}
	for _, sessions := range [][]map[string]any{localSessions, remoteSessions} {
		for _, session := range sessions {
			active, ok := session["active"].(bool)
			if !ok {
				return "session inventory is invalid"
			}
			if active && session["kind"] != "management" && session["kind"] != "service" {
				return "a user session is active"
			}
		}
	}
	return ""
}

func (a *Agent) recovery(ctx context.Context, args []string) (int, string, string, map[string]any) {
	force := false
	reason := "required system update"
	timeoutSeconds := 0
	for _, arg := range args {
		if arg == "--force" {
			force = true
			continue
		}
		if key, value, ok := strings.Cut(arg, "="); ok {
			switch key {
			case "--reason":
				if strings.TrimSpace(value) == "" || len(value) > 128 {
					return 2, "", "recovery reason must contain 1 to 128 characters", map[string]any{"code": "STATION_COMMAND_REJECTED"}
				}
				reason = value
			case "--timeout":
				parsed, err := strconv.Atoi(value)
				if err != nil || parsed < 0 || parsed > 30 {
					return 2, "", "recovery timeout must be between 0 and 30 seconds", map[string]any{"code": "STATION_COMMAND_REJECTED"}
				}
				timeoutSeconds = parsed
			default:
				return 2, "", "recovery option is not allowlisted", map[string]any{"code": "STATION_COMMAND_REJECTED"}
			}
		} else {
			return 2, "", "recovery option requires a value", map[string]any{"code": "STATION_COMMAND_REJECTED"}
		}
	}
	if !a.rebootRequired() {
		return 1, "no recovery action required", "", map[string]any{"rebootRequested": false, "reason": "no supported reboot-required marker is present"}
	}
	if a.localModeEnabled() {
		return 1, "recovery deferred while local mode is active", "", map[string]any{"rebootRequested": false, "reason": "local mode is active"}
	}
	deadline := time.Now().Add(time.Duration(timeoutSeconds) * time.Second)
	for {
		local, remote, sessionsOK := a.hostRuntime().Sessions()
		if !sessionsOK {
			return 1, "recovery deferred because session inventory is unavailable", "", map[string]any{"rebootRequested": false, "reason": "session query failed"}
		}
		if len(local) == 0 && !hasLabUserRemote(remote) {
			break
		}
		if timeoutSeconds == 0 || !time.Now().Before(deadline) {
			return 1, "recovery deferred while laboratory users are active", "", map[string]any{"rebootRequested": false, "reason": "active user sessions", "timeoutSeconds": timeoutSeconds}
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 1, "recovery deferred because its wait was cancelled", "", map[string]any{"rebootRequested": false, "reason": "recovery wait cancelled"}
		case <-timer.C:
		}
		if a.localModeEnabled() {
			return 1, "recovery deferred while local mode is active", "", map[string]any{"rebootRequested": false, "reason": "local mode is active"}
		}
	}
	lock, err := a.lockState()
	if err != nil {
		return 2, "", "station state lock unavailable", map[string]any{"code": "STATION_STATE_LOCK_FAILED"}
	}
	defer unlockState(lock)
	lastPath := filepath.Join(a.Config.StateDir, "recovery-last.json")
	if raw, err := os.ReadFile(lastPath); err == nil {
		var state map[string]string
		if json.Unmarshal(raw, &state) == nil {
			if parsed, parseErr := time.Parse(time.RFC3339, state["requestedAt"]); parseErr == nil && time.Since(parsed) < 24*time.Hour {
				return 1, "recovery deferred by the 24-hour reboot limit", "", map[string]any{"rebootRequested": false, "reason": "reboot cooldown is active", "forced": force}
			}
		}
	}
	requestedAt := time.Now().UTC().Format(time.RFC3339Nano)
	if err := atomicJSON(lastPath, map[string]any{"requestedAt": requestedAt, "reason": reason}); err != nil {
		return 2, "", "unable to record recovery request", map[string]any{"code": "STATION_STATE_WRITE_FAILED"}
	}
	if err := a.helper(ctx, map[string]any{"operation": "power-reboot"}); err != nil {
		_ = os.Remove(lastPath)
		return 2, "", "privileged recovery reboot failed", map[string]any{"code": "STATION_POWER_FAILED"}
	}
	return 0, "recovery reboot requested", "", map[string]any{"rebootRequested": true, "requestedAt": requestedAt, "reason": reason, "forced": force}
}

func (a *Agent) energyAudit() map[string]any {
	state := a.hostRuntime().EnergyStatus()
	return map[string]any{"suspendStates": state.SuspendStates, "activeSwap": state.ActiveSwap, "hibernateSupported": state.HibernateSupported, "supervisor": state.Supervisor, "inhibitors": map[string]any{"available": state.InhibitorsAvailable, "activeCount": state.ActiveInhibitors}, "automaticSuspendPolicy": state.AutomaticSuspendPolicy, "issues": state.Issues}
}
func (a *Agent) powerCapabilities() map[string]any {
	hibernate := a.hostRuntime().HibernateSupported()
	return map[string]any{"shutdown": map[string]any{"available": fileExists("/usr/lib/decentralabs/lab-station/labstation-helper"), "ready": true}, "hibernate": map[string]any{"available": hibernate, "ready": hibernate}}
}

func (a *Agent) service(ctx context.Context, action string) (int, string, string, map[string]any) {
	sup := a.hostRuntime().Supervisor()
	if sup == nil {
		return 2, "", "service supervisor unavailable", map[string]any{"code": "STATION_SERVICE_UNAVAILABLE"}
	}
	unit := serviceUnit(sup.Name(), "decentralabs-labstation.service")
	if action == "status" {
		state, err := sup.ServiceState(unit)
		if err != nil {
			return 1, state, err.Error(), map[string]any{"backend": sup.Name()}
		}
		return 0, state, "", map[string]any{"backend": sup.Name()}
	}
	if err := a.helper(ctx, map[string]any{"operation": "service-action", "unit": unit, "action": action}); err != nil {
		return 2, "", "service action failed", map[string]any{"backend": sup.Name()}
	}
	return 0, "service " + action, "", map[string]any{"backend": sup.Name()}
}

func (a *Agent) fmu(ctx context.Context, action string) (int, string, string, map[string]any) {
	sup := a.hostRuntime().Supervisor()
	if sup == nil {
		return 2, "", "service supervisor unavailable", nil
	}
	unit := serviceUnit(sup.Name(), "decentralabs-labstation-fmu.service")
	if action == "status" {
		state, err := sup.ServiceState(unit)
		if err != nil {
			return 1, state, err.Error(), map[string]any{"backend": sup.Name()}
		}
		return 0, state, "", map[string]any{"backend": sup.Name()}
	}
	if err := a.helper(ctx, map[string]any{"operation": "service-action", "unit": unit, "action": action}); err != nil {
		return 2, "", "FMU Executor action failed", map[string]any{"backend": sup.Name()}
	}
	return 0, "FMU Executor " + action, "", map[string]any{"backend": sup.Name()}
}

func (a *Agent) helper(ctx context.Context, request map[string]any) error {
	encoded, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if a.runHelper != nil {
		return a.runHelper(ctx, encoded)
	}
	connected, _, socketErr := privileged.Call(ctx, encoded)
	if connected {
		return socketErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/sudo", "-n", "/usr/lib/decentralabs/lab-station/labstation-helper")
	cmd.Stdin = strings.NewReader(string(encoded))
	output, err := cmd.CombinedOutput()
	if err != nil {
		if socketErr != nil {
			return fmt.Errorf("privileged helper socket unavailable (%v); sudo fallback failed: %s", socketErr, strings.TrimSpace(string(output)))
		}
		return fmt.Errorf("helper rejected operation: %s", strings.TrimSpace(string(output)))
	}
	return nil
}

func (a *Agent) fmuSecretConfigured() bool {
	if a.secretProbe != nil {
		return a.secretProbe()
	}
	request := []byte(`{"operation":"secret-status"}` + "\n")
	probeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	connected, output, err := privileged.Call(probeCtx, request)
	if connected {
		if err != nil {
			return false
		}
		var status struct {
			Configured bool `json:"configured"`
		}
		return json.Unmarshal(output, &status) == nil && status.Configured
	}
	cmd := exec.CommandContext(probeCtx, "/usr/bin/sudo", "-n", "/usr/lib/decentralabs/lab-station/labstation-helper")
	cmd.Stdin = strings.NewReader(string(request))
	fallbackOutput, err := cmd.Output()
	if err != nil {
		return false
	}
	var status struct {
		Configured bool `json:"configured"`
	}
	return json.Unmarshal(fallbackOutput, &status) == nil && status.Configured
}

func (a *Agent) lockState() (*os.File, error) {
	if err := os.MkdirAll(a.Config.StateDir, 0770); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(a.Config.StateDir, "station.lock"), os.O_CREATE|os.O_RDWR, 0660)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}
func unlockState(file *os.File) {
	if file == nil {
		return
	}
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	_ = file.Close()
}

func (a *Agent) recordOperation(result Result) {
	switch result.Command {
	case "prepare-session", "release-session", "power", "recovery reboot-if-needed":
	case "local-mode", "service", "fmu-executor":
		if len(result.Options) == 0 || result.Options[0] == "status" {
			return
		}
	default:
		return
	}
	data := map[string]any{"id": result.ID, "operationId": result.ID, "command": result.Command, "timestamp": result.CompletedAt, "exitCode": result.ExitCode, "outcome": result.Outcome, "message": result.Message, "profile": a.Config.Profile, "metadata": result.Metadata}
	_ = os.MkdirAll(a.Config.StateDir, 0750)
	_ = atomicJSON(filepath.Join(a.Config.StateDir, "service-state.json"), data)
}
func (a *Agent) latestOperation() map[string]any {
	raw, err := os.ReadFile(filepath.Join(a.Config.StateDir, "service-state.json"))
	if err != nil {
		return map[string]any{}
	}
	var value map[string]any
	if json.Unmarshal(raw, &value) != nil {
		return map[string]any{}
	}
	return value
}
func (a *Agent) appendEvent(value map[string]any) {
	_ = os.MkdirAll(a.Config.StateDir, 0750)
	file, err := os.OpenFile(filepath.Join(a.Config.StateDir, "session-guard-events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0660)
	if err != nil {
		return
	}
	defer file.Close()
	_ = json.NewEncoder(file).Encode(value)
}
func (a *Agent) applicationHash() string {
	if !a.applicationAvailable() {
		return ""
	}
	if len(a.Config.Applications) > 0 {
		hash := sha256.New()
		configuration, err := json.Marshal(a.Config.Applications)
		if err != nil {
			return ""
		}
		_, _ = hash.Write(configuration)
		for _, application := range a.Config.Applications {
			path, err := filepath.EvalSymlinks(application.Command)
			if err != nil {
				return ""
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return ""
			}
			_, _ = hash.Write([]byte{0})
			_, _ = hash.Write(data)
		}
		return hex.EncodeToString(hash.Sum(nil))
	}
	path, err := filepath.EvalSymlinks(a.Config.Application.Command)
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}
func (a *Agent) configurationHash() string {
	path := a.Config.SourcePath
	if path == "" {
		path = os.Getenv("LABSTATION_CONFIG")
	}
	if path == "" {
		path = "/etc/decentralabs/lab-station/station.toml"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	hash := sha256.New()
	_, _ = hash.Write(raw)
	_, _ = hash.Write([]byte{0})
	_, _ = hash.Write([]byte(a.applicationHash()))
	return hex.EncodeToString(hash.Sum(nil))
}
func (a *Agent) applicationAvailable() bool {
	if len(a.Config.Applications) > 0 {
		if config.ValidateApplicationLaunches(a.Config.Applications) != nil {
			return false
		}
		for _, application := range a.Config.Applications {
			if !applicationPathAvailable(application.Command) {
				return false
			}
		}
		return true
	}
	return applicationPathAvailable(a.Config.Application.Command)
}

func applicationPathAvailable(path string) bool {
	if !strings.HasPrefix(filepath.Clean(path), "/opt/lab/apps/") {
		return false
	}
	root, err := filepath.EvalSymlinks("/opt/lab/apps")
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return false
	}
	base := strings.ToLower(filepath.Base(resolved))
	if oneOf(base, "sh", "bash", "dash", "zsh", "fish", "env") {
		return false
	}
	return executable(resolved)
}

func serviceState(sup host.Supervisor, unit string) string {
	if sup == nil {
		return "unknown"
	}
	state, err := sup.ServiceState(serviceUnit(sup.Name(), unit))
	if err != nil {
		return "unknown"
	}
	return state
}

func tinyDeskCloseCoordinatesConfigured(cfg config.Config) bool {
	if len(cfg.Applications) > 0 {
		return len(cfg.Applications[0].CloseCoordinates) > 0
	}
	return len(cfg.Application.CloseCoordinates) > 0
}

func (a *Agent) tinyDeskConfigurationReady() bool {
	sessionPath := filepath.Join(tinyDeskSessionHome, ".xsession")
	if !fileExists(sessionPath) || !executable("/usr/bin/openbox") || !executable("/usr/bin/wmctrl") || !executable("/usr/bin/labstationctl") {
		return false
	}
	if tinyDeskCloseCoordinatesConfigured(a.Config) && !executable("/usr/bin/xdotool") {
		return false
	}
	account, err := user.Lookup("labuser")
	if err != nil || account.HomeDir != tinyDeskSessionHome {
		return false
	}
	managedRoot := filepath.Dir(tinyDeskSessionHome)
	rootInfo, err := os.Lstat(managedRoot)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 || rootInfo.Mode().Perm() != 0755 {
		return false
	}
	if stat, ok := rootInfo.Sys().(*syscall.Stat_t); !ok || stat.Uid != 0 {
		return false
	}
	homeInfo, err := os.Lstat(tinyDeskSessionHome)
	if err != nil || !homeInfo.IsDir() || homeInfo.Mode()&os.ModeSymlink != 0 || homeInfo.Mode().Perm() != 0755 {
		return false
	}
	if stat, ok := homeInfo.Sys().(*syscall.Stat_t); !ok || stat.Uid != 0 {
		return false
	}
	sessionInfo, err := os.Lstat(sessionPath)
	if err != nil || !sessionInfo.Mode().IsRegular() || sessionInfo.Mode()&os.ModeSymlink != 0 || sessionInfo.Mode().Perm()&0022 != 0 {
		return false
	}
	if stat, ok := sessionInfo.Sys().(*syscall.Stat_t); !ok || stat.Uid != 0 {
		return false
	}
	data, err := os.ReadFile(sessionPath)
	if err != nil || !strings.Contains(string(data), "export HOME="+tinyDeskWorkHome) || !strings.Contains(string(data), "openbox --config-file /usr/share/decentralabs/lab-station/tiny-desk-rc.xml") || !strings.Contains(string(data), "exec /usr/bin/labstationctl app launch") {
		return false
	}
	errorLog, err := os.Readlink(filepath.Join(tinyDeskSessionHome, ".xsession-errors"))
	if err != nil || errorLog != filepath.Join(tinyDeskWorkHome, ".xsession-errors") {
		return false
	}
	authorityPath := filepath.Join(tinyDeskSessionHome, ".Xauthority")
	authorityInfo, err := os.Lstat(authorityPath)
	if err != nil || authorityInfo.Mode()&os.ModeSymlink == 0 {
		return false
	}
	if stat, ok := authorityInfo.Sys().(*syscall.Stat_t); !ok || stat.Uid != 0 {
		return false
	}
	authorityTarget, err := os.Readlink(authorityPath)
	if err != nil || authorityTarget != filepath.Join(tinyDeskWorkHome, ".Xauthority") {
		return false
	}
	workInfo, err := os.Lstat(tinyDeskWorkHome)
	if err != nil || !workInfo.IsDir() || workInfo.Mode()&os.ModeSymlink != 0 || workInfo.Mode().Perm() != 0700 {
		return false
	}
	userUID, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil {
		return false
	}
	if stat, ok := workInfo.Sys().(*syscall.Stat_t); !ok || stat.Uid != uint32(userUID) {
		return false
	}
	profileInfo, err := os.Lstat("/usr/share/decentralabs/lab-station/app-profile.json")
	if err != nil || !profileInfo.Mode().IsRegular() || profileInfo.Mode()&os.ModeSymlink != 0 || profileInfo.Mode().Perm()&0022 != 0 {
		return false
	}
	if stat, ok := profileInfo.Sys().(*syscall.Stat_t); !ok || stat.Uid != 0 {
		return false
	}
	policy, err := os.ReadFile("/usr/share/decentralabs/lab-station/tiny-desk-rc.xml")
	if err != nil || string(policy) != tinyDeskOpenboxConfig {
		return false
	}
	ini, err := os.ReadFile("/etc/xrdp/xrdp.ini")
	if err != nil {
		return false
	}
	section := ""
	channels := false
	multimon := false
	for _, line := range strings.Split(string(ini), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if section != "globals" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "allow_channels":
			channels = strings.EqualFold(strings.TrimSpace(value), "false")
		case "allow_multimon":
			multimon = strings.EqualFold(strings.TrimSpace(value), "false")
		}
	}
	if !channels || !multimon {
		return false
	}
	sesman, err := os.ReadFile("/etc/xrdp/sesman.ini")
	if err != nil {
		return false
	}
	transformed, originalXorg, originalPath, err := transformXrdpSesmanConfig(string(sesman))
	if err != nil || transformed != string(sesman) || !xrdpSessionHasXauth(originalPath, tinyDeskSessionHome) {
		return false
	}
	idPath, err := xrdpIDExecutable()
	if err != nil || !rootOwnedXrdpDirectory(tinyDeskXauthShimDir) || !rootOwnedXrdpDirectory(filepath.Dir(tinyDeskXorgShimPath)) {
		return false
	}
	uid := uint32(userUID)
	xauthContent := renderXrdpXauthShim(uid, idPath, originalPath, filepath.Join(tinyDeskWorkHome, ".Xauthority"))
	xorgContent := renderXrdpXorgShim(uid, idPath, originalXorg, filepath.Join(tinyDeskWorkHome, ".xorgxrdp.%s.log"))
	if !rootOwnedXrdpExecutable(filepath.Join(tinyDeskXauthShimDir, "xauth"), xauthContent) || !rootOwnedXrdpExecutable(tinyDeskXorgShimPath, xorgContent) {
		return false
	}
	return a.hostRuntime().UserPasswordConfigured("labuser")
}
func serviceUnit(supervisor, unit string) string {
	if supervisor == "openrc" {
		return strings.TrimSuffix(unit, ".service")
	}
	return unit
}
func executable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0111 != 0
}
func fileExists(path string) bool { _, err := os.Stat(path); return err == nil }
func (a *Agent) rebootRequired() bool {
	if a.rebootMarker != nil {
		return a.rebootMarker()
	}
	return fileExists("/run/reboot-required") || fileExists("/var/run/reboot-required")
}
func fileText(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}
func firstValue(manager string, _ []string) string {
	if manager == "" {
		return "unknown"
	}
	return manager
}
func oneOf(value string, items ...string) bool {
	for _, item := range items {
		if value == item {
			return true
		}
	}
	return false
}
func newID() string {
	data := make([]byte, 16)
	if _, err := rand.Read(data); err != nil {
		return fmt.Sprint(time.Now().UnixNano())
	}
	return hex.EncodeToString(data)
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}
	temp := path + ".tmp"
	file, err := os.OpenFile(temp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err = file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(temp)
		return err
	}
	if err = file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(temp)
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	return os.Rename(temp, path)
}
func atomicJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return atomicWrite(path, append(data, '\n'), 0640)
}

func capabilityIssues(ready bool, message string) []string {
	if ready {
		return []string{}
	}
	return []string{message}
}
func hasLabUserRemote(sessions []map[string]any) bool {
	for _, session := range sessions {
		if strings.EqualFold(fmt.Sprint(session["user"]), "labuser") {
			return true
		}
	}
	return false
}
func architecture() string {
	return architectureFor(runtime.GOARCH)
}

func architectureFor(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	case "386":
		return "x86"
	case "arm":
		return "armv7"
	default:
		return ""
	}
}
