package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/decentralabs/lab-station-linux/internal/agent"
	"github.com/decentralabs/lab-station-linux/internal/camera"
	"github.com/decentralabs/lab-station-linux/internal/config"
)

func main() {
	os.Exit(runCLI(os.Args[1:]))
}

func runCLI(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	command := args[0]
	if command == "setup" {
		if err := agent.Setup(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		return 0
	}
	if command == "app" && len(args) > 1 {
		switch args[1] {
		case "launch":
			started := time.Now()
			logTinyDeskStage("app-launch-start", started, "")
			profile, err := loadApplicationProfile("/usr/share/decentralabs/lab-station/app-profile.json")
			if err != nil {
				logTinyDeskStage("app-profile-failed", started, "")
				fmt.Fprintln(os.Stderr, err)
				return 2
			}
			logTinyDeskStage("app-profile-loaded", started, "")
			if err := launchApplication(profile); err != nil {
				logTinyDeskStage("app-launch-failed", started, "")
				fmt.Fprintln(os.Stderr, err)
				return 2
			}
			logTinyDeskStage("app-launch-exit", started, "")
			return 0
		case "apply":
			cfgPath := os.Getenv("LABSTATION_CONFIG")
			if cfgPath == "" {
				cfgPath = "/etc/decentralabs/lab-station/station.toml"
			}
			if err := agent.ApplyApplicationProfile(cfgPath); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 2
			}
			fmt.Println("Tiny Desk application profile updated")
			return 0
		}
	}
	cfgPath := os.Getenv("LABSTATION_CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/decentralabs/lab-station/station.toml"
	}
	cfg, err := load(cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "unable to load station configuration")
		return 2
	}
	if command == "camera" {
		if err := camera.Run(args[1:], cfg.Profile, cfg.GatewayConfigURL); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		return 0
	}
	instance := agent.New(cfg)
	switch command {
	case "network":
		if err := agent.ConfigureNetwork(cfg, args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		return 0
	case "tiny-desk":
		if len(args) != 2 || args[1] != "check" {
			fmt.Fprintln(os.Stderr, "usage: labstationctl tiny-desk check")
			return 2
		}
		if err := instance.CheckTinyDesk(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		fmt.Println("Tiny Desk host prerequisites passed. Confirm startup and reconnect through Guacamole.")
		return 0
	case "config-check":
		fmt.Println("station configuration valid")
		return 0
	case "heartbeat":
		data, e := json.Marshal(instance.Status())
		if e != nil {
			return 2
		}
		fmt.Println(string(data))
		return 0
	case "queue":
		if len(args) > 1 && args[1] == "submit" {
			if err := submitQueue(cfg, args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 2
			}
			return 0
		}
	}
	operatorArgs := []string{}
	if len(args) > 1 {
		operatorArgs = args[1:]
	}
	result := instance.ExecuteOperator(context.Background(), "", command, operatorArgs)
	if result.Stdout != "" {
		fmt.Println(result.Stdout)
	}
	if result.Stderr != "" {
		fmt.Fprintln(os.Stderr, result.Stderr)
	}
	if result.ExitCode > 0 {
		return result.ExitCode
	}
	return 0
}

func load(path string) (config.Config, error) {
	cfg, err := config.Load(path)
	if os.IsNotExist(err) {
		fallback := config.Defaults()
		fallback.Name, _ = os.Hostname()
		return fallback, nil
	}
	return cfg, err
}

type applicationProfile struct {
	StateDir     string                     `json:"stateDir"`
	Application  config.Application         `json:"application"`
	Applications []config.ApplicationLaunch `json:"applications,omitempty"`
}

func loadApplicationProfile(path string) (applicationProfile, error) {
	return loadApplicationProfileOwnedBy(path, 0)
}

func loadApplicationProfileOwnedBy(path string, expectedUID uint32) (applicationProfile, error) {
	var profile applicationProfile
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0022 != 0 {
		return profile, errors.New("application profile is not a protected regular file")
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != expectedUID {
		return profile, fmt.Errorf("application profile must be owned by uid %d", expectedUID)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return profile, errors.New("application profile path is invalid")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return profile, err
	}
	if err := json.Unmarshal(data, &profile); err != nil {
		return profile, err
	}
	if !filepath.IsAbs(profile.StateDir) || filepath.Clean(profile.StateDir) != profile.StateDir || !strings.HasPrefix(profile.StateDir, "/var/lib/decentralabs/lab-station/") {
		return profile, errors.New("application profile state directory is invalid")
	}
	return profile, nil
}

func launchApplication(profile applicationProfile) error {
	return launchApplicationAt(profile, "/opt/lab/apps")
}

func launchApplicationAt(profile applicationProfile, applicationsRoot string) error {
	// Provider-managed RDP may launch Tiny Desk without a reservation lease.
	// Dispatcher leases continue to authorize prepare-session and release-session.
	applications := profile.Applications
	legacyApplication := len(applications) == 0
	if legacyApplication {
		if profile.Application.Command == "" {
			return errors.New("no application is configured")
		}
		if err := config.ValidateCloseCoordinates(profile.Application.CloseCoordinates); err != nil {
			return err
		}
		applications = []config.ApplicationLaunch{{ID: profile.Application.ID, Command: profile.Application.Command, Args: profile.Application.Args, CloseCoordinates: profile.Application.CloseCoordinates}}
	}
	if !legacyApplication {
		if err := config.ValidateApplicationLaunches(applications); err != nil {
			return err
		}
	}
	root, err := filepath.EvalSymlinks(applicationsRoot)
	if err != nil {
		return fmt.Errorf("application catalog is unavailable")
	}
	type launch struct {
		id               string
		command          string
		args             []string
		closeCoordinates []int
	}
	launches := make([]launch, 0, len(applications))
	for _, application := range applications {
		command := application.Command
		if command == "" || !filepath.IsAbs(command) || !strings.HasPrefix(filepath.Clean(command), "/opt/lab/apps/") {
			return fmt.Errorf("application command must be inside /opt/lab/apps")
		}
		logicalRelative, relErr := filepath.Rel("/opt/lab/apps", filepath.Clean(command))
		if relErr != nil || logicalRelative == "." || logicalRelative == ".." || strings.HasPrefix(logicalRelative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("application command must be inside /opt/lab/apps")
		}
		resolved, resolveErr := filepath.EvalSymlinks(filepath.Join(root, logicalRelative))
		if resolveErr != nil {
			return fmt.Errorf("application %s is unavailable", application.ID)
		}
		relative, relErr := filepath.Rel(root, resolved)
		if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("application symlink escapes /opt/lab/apps")
		}
		base := strings.ToLower(filepath.Base(resolved))
		if base == "sh" || base == "bash" || base == "dash" || base == "zsh" || base == "fish" || base == "env" {
			return fmt.Errorf("shell launchers are not permitted as an application")
		}
		info, statErr := os.Stat(resolved)
		if statErr != nil || info.IsDir() || info.Mode()&0111 == 0 {
			return fmt.Errorf("application %s is not executable", application.ID)
		}
		launches = append(launches, launch{id: application.ID, command: resolved, args: application.Args, closeCoordinates: application.CloseCoordinates})
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGUSR1)
	defer signal.Stop(signals)
	children := make([]*exec.Cmd, 0, len(launches))
	probes := make([]tinyDeskWindowProbe, 0, len(launches))
	for _, item := range launches {
		started := time.Now()
		child := exec.Command(item.command, item.args...)
		child.Env = applicationLaunchEnvironment()
		child.Stdin = os.Stdin
		child.Stdout = os.Stdout
		child.Stderr = os.Stderr
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := child.Start(); err != nil {
			logTinyDeskStage("application-start-failed", started, fmt.Sprintf("application=%q", item.id))
			processGroupIDs := make([]int, 0, len(children))
			for _, started := range children {
				processGroupIDs = append(processGroupIDs, started.Process.Pid)
				go func(started *exec.Cmd) { _ = started.Wait() }(started)
			}
			closeApplicationProcessGroups(processGroupIDs, applicationCloseTimeout(profile.Application.CloseTimeoutSeconds), launches[0].closeCoordinates)
			return err
		}
		children = append(children, child)
		probes = append(probes, tinyDeskWindowProbe{id: item.id, pid: child.Process.Pid, started: started})
		logTinyDeskStage("application-process-started", started, fmt.Sprintf("application=%q pid=%d", item.id, child.Process.Pid))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if os.Getenv("DISPLAY") != "" {
		go observeTinyDeskWindows(ctx, append([]tinyDeskWindowProbe(nil), probes...))
	}
	type waitResult struct {
		child *exec.Cmd
		err   error
	}
	results := make(chan waitResult, len(children))
	for index, child := range children {
		probe := probes[index]
		go func(child *exec.Cmd) {
			err := child.Wait()
			logTinyDeskStage("application-process-exit", probe.started, fmt.Sprintf("application=%q pid=%d exit_code=%d", probe.id, probe.pid, child.ProcessState.ExitCode()))
			results <- waitResult{child: child, err: err}
		}(child)
	}
	remaining := len(children)
	var firstErr error
	for remaining > 0 {
		select {
		case result := <-results:
			remaining--
			go terminateProcessGroup(result.child.Process.Pid, applicationCloseTimeout(profile.Application.CloseTimeoutSeconds))
			if result.err != nil && firstErr == nil {
				firstErr = result.err
			}
		case <-signals:
			processGroupIDs := make([]int, 0, len(children))
			for _, child := range children {
				processGroupIDs = append(processGroupIDs, child.Process.Pid)
			}
			closeApplicationProcessGroups(processGroupIDs, applicationCloseTimeout(profile.Application.CloseTimeoutSeconds), launches[0].closeCoordinates)
			reapDeadline := time.Now().Add(250 * time.Millisecond)
			for remaining > 0 && time.Now().Before(reapDeadline) {
				select {
				case <-results:
					remaining--
				case <-time.After(time.Until(reapDeadline)):
					remaining = 0
				}
			}
			return nil
		}
	}
	err = firstErr
	return err
}

func applicationLaunchEnvironment() []string {
	env := []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8", "HOME=" + os.Getenv("HOME"), "DISPLAY=" + os.Getenv("DISPLAY"), "XAUTHORITY=" + os.Getenv("XAUTHORITY")}
	for _, key := range []string{"TMPDIR", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR"} {
		if value := os.Getenv(key); value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func applicationCloseTimeout(seconds int) time.Duration {
	if seconds < 1 || seconds > 10 {
		return 10 * time.Second
	}
	return time.Duration(seconds) * time.Second
}

func terminateProcessGroup(pid int, grace time.Duration) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if syscall.Kill(-pid, 0) != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func submitQueue(cfg config.Config, args []string) error {
	flags := flag.NewFlagSet("queue submit", flag.ContinueOnError)
	id := flags.String("id", "", "operation id")
	command := flags.String("command", "", "allowlisted command")
	schemaVersion := flags.Int("schema-version", 1, "dispatcher schema version (1 or 2)")
	kind := flags.String("kind", "reservation", "lease kind for protocol 2")
	labID := flags.String("lab-id", "", "lab identifier for a reservation lease")
	reservationKey := flags.String("reservation-key", "", "reservation identifier for a reservation lease")
	leaseID := flags.String("lease-id", "", "lease identifier")
	generation := flags.Uint64("generation", 0, "active lease generation (release only)")
	issuedAt := flags.String("issued-at", "", "UTC request issue time")
	executeBefore := flags.String("execute-before", "", "UTC dispatcher execution deadline")
	notBefore := flags.String("not-before", "", "UTC lease admission start")
	expiresAt := flags.String("expires-at", "", "UTC lease expiry")
	if err := flags.Parse(args); err != nil {
		return err
	}
	cmdArgs := flags.Args()
	if !agent.ValidOperationID(*id) {
		return fmt.Errorf("queue operation id is invalid")
	}
	if err := agent.ValidateCommand(*command, cmdArgs); err != nil {
		return err
	}
	if *schemaVersion != 1 && *schemaVersion != 2 {
		return fmt.Errorf("queue schema version must be 1 or 2")
	}
	request := agent.Request{SchemaVersion: *schemaVersion, ID: *id, Operation: "execute", Command: *command, Args: cmdArgs}
	if *schemaVersion == 2 {
		if *command != "prepare-session" && *command != "release-session" {
			return fmt.Errorf("queue schema version 2 is reserved for lease lifecycle operations")
		}
		request.IssuedAt = *issuedAt
		request.ExecuteBefore = *executeBefore
		request.Context = &agent.LeaseContext{Kind: *kind, LabID: *labID, ReservationKey: *reservationKey, LeaseID: *leaseID, Generation: *generation, NotBefore: *notBefore, ExpiresAt: *expiresAt}
		if err := agent.ValidateLeaseRequest(request, time.Now().UTC()); err != nil {
			return fmt.Errorf("queue lease request is invalid: %w", err)
		}
	}
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	inbox := filepath.Join(cfg.StateDir, "commands", "inbox")
	if err = os.MkdirAll(inbox, 0750); err != nil {
		return err
	}
	temp := filepath.Join(inbox, *id+".tmp")
	final := filepath.Join(inbox, *id+".json")
	file, err := os.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	if _, err = file.Write(append(data, '\n')); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Link(temp, final); err != nil {
		return err
	}
	return os.Remove(temp)
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: labstationctl <status-json|identity|heartbeat|local-mode|prepare-session|release-session|power|setup|config-check|app apply|tiny-desk check|network|camera>")
}
