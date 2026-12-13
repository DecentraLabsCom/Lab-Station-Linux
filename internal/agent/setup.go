package agent

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"github.com/decentralabs/lab-station-linux/internal/config"
	"github.com/decentralabs/lab-station-linux/internal/host"
	"github.com/decentralabs/lab-station-linux/internal/privileged"
)

//go:embed fmu_executor_source_lock.json
var pinnedFMUExecutorSourceLockJSON []byte

var pinnedFMUExecutorSourceLock fmuExecutorSourceLock

var publicKeyPattern = regexp.MustCompile(`^ssh-ed25519 [A-Za-z0-9+/]+={0,2}( [^\r\n]{1,128})?$`)
var wakeInterfacePattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,15}$`)
var fmuCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var fmuSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var detectSetupSupervisor = host.DetectSupervisor

const sharedDirectoryMode = os.FileMode(0o770) | os.ModeSetgid

var labstationOpsHomePath = "/var/lib/labstation-ops"

func Setup(args []string) error {
	flags := flag.NewFlagSet("setup", flag.ContinueOnError)
	profile := flags.String("profile", "dedicated", "dedicated, hybrid or fmu-only")
	publicKey := flags.String("management-public-key", "", "Gateway SSH Ed25519 public key")
	noInstall := flags.Bool("no-install-deps", false, "do not install operating system packages")
	configPath := flags.String("config", "/etc/decentralabs/lab-station/station.toml", "station configuration path")
	fmuSource := flags.String("fmu-executor-source", "", "optional shared FMU Executor source directory")
	sshPort := flags.Int("ssh-port", 0, "SSH port already configured by OpenSSH; defaults to the detected listener")
	gatewayAddress := flags.String("gateway-address", "", "optional Gateway HTTPS hostname or address for automatic network configuration")
	wakeInterface := flags.String("wake-interface", "", "enable and persist Wake-on-LAN for this interface")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return errors.New("setup requires one administrative run as root")
	}
	if !oneOf(*profile, "dedicated", "hybrid", "fmu-only") {
		return errors.New("profile must be dedicated, hybrid, or fmu-only")
	}
	if *sshPort < 0 || *sshPort > 65535 {
		return errors.New("--ssh-port must be between 1 and 65535 when supplied")
	}
	if *wakeInterface != "" && !wakeInterfacePattern.MatchString(*wakeInterface) {
		return errors.New("--wake-interface must be a valid Linux interface name")
	}
	if detectSetupSupervisor() == nil {
		return errors.New("setup supports systemd and OpenRC hosts only")
	}
	configRoot := "/etc/decentralabs/lab-station"
	cleanConfigPath := filepath.Clean(*configPath)
	relativeConfig, relativeErr := filepath.Rel(configRoot, cleanConfigPath)
	if !filepath.IsAbs(*configPath) || relativeErr != nil || relativeConfig == "." || relativeConfig == ".." || strings.HasPrefix(relativeConfig, ".."+string(filepath.Separator)) || filepath.Dir(cleanConfigPath) != configRoot || !regexp.MustCompile(`^[A-Za-z0-9_./-]+$`).MatchString(cleanConfigPath) {
		return errors.New("--config must be a file directly under /etc/decentralabs/lab-station")
	}
	*configPath = cleanConfigPath
	if info, err := os.Lstat(*configPath); err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		return errors.New("station config must be a regular non-symlink file")
	}
	if !publicKeyPattern.MatchString(strings.TrimSpace(*publicKey)) {
		return errors.New("--management-public-key must be an ssh-ed25519 public key")
	}
	cfg := config.Defaults()
	cfg.Name, _ = os.Hostname()
	cfg.Profile = *profile
	cfg.ManagementPublicKey = strings.TrimSpace(*publicKey)
	if existing, err := config.Load(*configPath); err == nil {
		cfg = existing
		cfg.Profile = *profile
		cfg.ManagementPublicKey = strings.TrimSpace(*publicKey)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("invalid existing station configuration: %w", err)
	}
	if strings.TrimSpace(*gatewayAddress) != "" {
		gatewayURL, gatewayErr := config.NormalizeGatewayConfigURL(*gatewayAddress)
		if gatewayErr != nil {
			return fmt.Errorf("--gateway-address: %w", gatewayErr)
		}
		cfg.GatewayConfigURL = gatewayURL
	}
	if *fmuSource != "" {
		if !filepath.IsAbs(*fmuSource) {
			return errors.New("--fmu-executor-source must be an absolute directory")
		}
		if info, err := os.Lstat(*fmuSource); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return errors.New("FMU Executor source must be a readable, non-symlink directory")
		}
		if err := validateFMUExecutorSource(*fmuSource); err != nil {
			return err
		}
	}
	withFMU := *fmuSource != ""
	if !*noInstall {
		if err := installDependencies(cfg.Profile, withFMU, tinyDeskCloseCoordinatesConfigured(cfg)); err != nil {
			return err
		}
	}
	if err := ensureGroup("labstation"); err != nil {
		return err
	}
	if withFMU {
		if err := ensureGroup("labstation-fmu"); err != nil {
			return err
		}
	}
	if err := ensureUser("labstationd", "/usr/sbin/nologin", "/var/lib/decentralabs/lab-station", true, true, ""); err != nil {
		return err
	}
	if err := ensureUser("labstation-ops", "/bin/sh", "/var/lib/labstation-ops", true, false, ""); err != nil {
		return err
	}
	// OpenSSH rejects accounts marked with a leading !/* even when public-key
	// auth is the only permitted method. NP is an invalid password hash that
	// keeps the account eligible for the forced-key dispatcher only.
	if err := exec.Command("usermod", "--password", "NP", "labstation-ops").Run(); err != nil {
		return errors.New("unable to disable password login for the SSH management account")
	}
	if cfg.Profile != "fmu-only" {
		// Keep a newly created RDP account locked until an administrator sets its password.
		// ensureUser preserves the password state of an existing labuser account.
		if err := ensureUser("labuser", "/bin/sh", tinyDeskSessionHome, false, true, ""); err != nil {
			return err
		}
	}
	if withFMU {
		if err := ensureUser("labstation-fmu", "/usr/sbin/nologin", "/var/lib/decentralabs/fmu-executor", true, true, "labstation-fmu"); err != nil {
			return err
		}
	}
	if err := addToGroup("labstationd", "labstation"); err != nil {
		return err
	}
	if err := removeFromGroup("labstation-ops", "labstation"); err != nil {
		return err
	}
	if withFMU {
		if err := removeFromGroup("labstation-fmu", "labstation"); err != nil {
			return err
		}
		if err := addToGroup("labstation-fmu", "labstation-fmu"); err != nil {
			return err
		}
	}
	if cfg.Profile != "fmu-only" {
		if err := addToGroup("labuser", "labstation-lab"); err != nil {
			return err
		}
	}
	if err := installDirectoryLayout(cfg); err != nil {
		return err
	}
	if err := installWakePolicy(*wakeInterface); err != nil {
		return err
	}
	if err := installDispatcherWrapper(*configPath); err != nil {
		return err
	}
	if err := installAuthorizedKey(cfg.ManagementPublicKey); err != nil {
		return err
	}
	if err := installSshPolicy(); err != nil {
		return err
	}
	ports, err := configuredSshPorts()
	if err != nil || len(ports) == 0 {
		return errors.New("OpenSSH did not report an effective listener port")
	}
	selectedPort := ports[0]
	if containsPort(ports, cfg.ManagementPort) {
		selectedPort = cfg.ManagementPort
	}
	if *sshPort > 0 {
		if !containsPort(ports, *sshPort) {
			return errors.New("--ssh-port does not match an effective OpenSSH listener")
		}
		selectedPort = *sshPort
	}
	cfg.ManagementPort = selectedPort
	if err := writeConfig(*configPath, cfg); err != nil {
		return err
	}
	if cfg.Profile != "fmu-only" {
		if err := writeApplicationProfile(cfg); err != nil {
			return err
		}
	}
	if err := installHelperPolicy(); err != nil {
		return err
	}
	if cfg.Profile != "fmu-only" {
		if err := installTinyDeskSession(cfg); err != nil {
			return err
		}
	}
	if withFMU {
		if err := installFmuExecutor(*fmuSource); err != nil {
			return err
		}
	}
	if err := installSupervisor(cfg, *configPath, withFMU); err != nil {
		return err
	}
	if err := startManagementServices(cfg); err != nil {
		return err
	}
	fmt.Println("Lab Station Linux setup completed.")
	if cfg.Profile != "fmu-only" {
		fmt.Println("The installer does not generate or request a labuser password.")
		fmt.Println("As root, run 'passwd labuser' to set one before exposing Tiny Desk.")
	}
	return nil
}

// ApplyApplicationProfile refreshes the protected Tiny Desk launch profile and
// window bindings without rerunning host setup.
func ApplyApplicationProfile(configPath string) error {
	if os.Geteuid() != 0 {
		return errors.New("app apply requires one administrative run as root")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("unable to load station configuration: %w", err)
	}
	if cfg.Profile == "fmu-only" {
		return errors.New("Tiny Desk is not available for the fmu-only profile")
	}
	openboxConfigPath := "/usr/share/decentralabs/lab-station/tiny-desk-rc.xml"
	if err := os.MkdirAll(filepath.Dir(openboxConfigPath), 0755); err != nil {
		return err
	}
	if err := writeManagedConfig(openboxConfigPath, tinyDeskOpenboxConfig, 0644); err != nil {
		return err
	}
	if err := writeApplicationProfile(cfg); err != nil {
		return err
	}
	supervisor := host.DetectSupervisor()
	if supervisor == nil {
		return errors.New("service supervisor unavailable while applying Tiny Desk applications")
	}
	return supervisor.ServiceAction(serviceUnit(supervisor.Name(), "decentralabs-labstation.service"), "restart")
}

func installDependencies(profile string, withFMU, withCloseCoordinates bool) error {
	manager, _ := host.DetectPackageManager()
	if manager == "" {
		return errors.New("no supported package manager was detected; use --no-install-deps and install dependencies manually")
	}
	name, version := host.DetectDistro()
	_ = version
	packages := []string{"openssh-server", "ethtool", "sudo"}
	if withFMU {
		switch manager {
		case "apt":
			packages = append(packages, "python3", "python3-venv")
		case "dnf", "yum", "zypper", "pacman":
			packages = append(packages, "python3")
		}
	}
	if profile != "fmu-only" {
		switch manager {
		case "apt":
			if name == "debian" || name == "ubuntu" {
				packages = append(packages, "xrdp", "xorgxrdp", "xserver-xorg-core", "xauth", "openbox", "wmctrl", "zenity")
			}
		case "dnf", "yum":
			packages = append(packages, "xrdp", "xorgxrdp", "xorg-x11-server-Xorg", "xorg-x11-xauth", "openbox", "wmctrl", "zenity")
		case "zypper":
			packages = append(packages, "xrdp", "xorgxrdp", "xorg-x11-server", "xauth", "openbox", "wmctrl", "zenity")
		case "pacman":
			packages = append(packages, "xrdp", "xorg-server", "xorg-xauth", "openbox", "wmctrl", "zenity")
		}
		if withCloseCoordinates {
			packages = append(packages, "xdotool")
		}
	}
	var command string
	var args []string
	switch manager {
	case "apt":
		command = "apt-get"
		args = append([]string{"install", "-y"}, packages...)
	case "dnf", "yum":
		command = manager
		args = append([]string{"install", "-y"}, packages...)
	case "zypper":
		command = "zypper"
		args = append([]string{"--non-interactive", "install", "--no-recommends"}, packages...)
	case "pacman":
		command = "pacman"
		args = append([]string{"-S", "--noconfirm", "--needed"}, packages...)
	}
	cmd := exec.Command(command, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("package dependency installation failed; rerun with --no-install-deps after resolving packages: %w", err)
	}
	return nil
}

func installFmuExecutor(source string) error {
	if err := validateFMUExecutorSource(source); err != nil {
		return err
	}
	root := "/opt/decentralabs/fmu-executor"
	if err := copyExecutorTree(filepath.Join(source, "app"), filepath.Join(root, "app")); err != nil {
		return err
	}
	requirements, err := os.ReadFile(filepath.Join(source, "requirements.txt"))
	if err != nil {
		return err
	}
	if err := atomicWrite(filepath.Join(root, "requirements.txt"), requirements, 0644); err != nil {
		return err
	}
	version, err := os.ReadFile(filepath.Join(source, "VERSION"))
	if err != nil {
		return err
	}
	if err := atomicWrite(filepath.Join(root, "VERSION"), version, 0644); err != nil {
		return err
	}
	lock, err := os.ReadFile(filepath.Join(source, "SOURCE.lock.json"))
	if err != nil {
		return fmt.Errorf("FMU Executor source lock could not be read: %w", err)
	}
	if err := atomicWrite(filepath.Join(root, "SOURCE.lock.json"), lock, 0644); err != nil {
		return err
	}
	for _, path := range []string{root, filepath.Join(root, "app")} {
		if err := os.Chown(path, 0, 0); err != nil {
			return err
		}
		if err := os.Chmod(path, 0755); err != nil {
			return err
		}
	}
	venv := filepath.Join(root, ".venv")
	create := exec.Command("python3", "-m", "venv", "--clear", venv)
	create.Stdout = os.Stdout
	create.Stderr = os.Stderr
	if err := create.Run(); err != nil {
		return fmt.Errorf("FMU Executor virtual environment could not be created: %w", err)
	}
	pip := exec.Command(filepath.Join(venv, "bin", "python"), "-m", "pip", "install", "--disable-pip-version-check", "--no-input", "-r", filepath.Join(root, "requirements.txt"))
	pip.Stdout = os.Stdout
	pip.Stderr = os.Stderr
	if err := pip.Run(); err != nil {
		return fmt.Errorf("FMU Executor dependencies could not be installed; configure a reachable package mirror and retry: %w", err)
	}
	state := "/var/lib/decentralabs/fmu-executor/fmu-data"
	if err := os.MkdirAll(state, 0o770); err != nil {
		return err
	}
	uid, _ := lookupUser("labstation-fmu")
	fmuGID := lookupGroup("labstation-fmu")
	if err := os.Chown("/var/lib/decentralabs/fmu-executor", uid, fmuGID); err != nil {
		return err
	}
	if err := os.Chown(state, uid, fmuGID); err != nil {
		return err
	}
	if err := os.Chmod("/var/lib/decentralabs/fmu-executor", 0750); err != nil {
		return err
	}
	if err := os.Chmod(state, 0750); err != nil {
		return err
	}
	return nil
}

func validateFMUExecutorSource(source string) error {
	lock := pinnedFMUExecutorSourceLock
	return validateFMUExecutorSourceWithPins(
		source,
		strings.TrimSpace(lock.Version),
		strings.TrimSpace(lock.Commit),
		strings.TrimSpace(lock.SourceTree.SHA256),
		strings.TrimSpace(lock.RuntimePayload.SHA256),
	)
}

type fmuExecutorSourceLock struct {
	SchemaVersion    int    `json:"schemaVersion"`
	Repository       string `json:"repository"`
	Version          string `json:"version"`
	RuntimeDownloads bool   `json:"runtimeDownloads"`
	Commit           string `json:"commit"`
	SourceTree       struct {
		Format string `json:"format"`
		SHA256 string `json:"sha256"`
	} `json:"sourceTree"`
	RuntimePayload struct {
		Format string `json:"format"`
		SHA256 string `json:"sha256"`
	} `json:"runtimePayload"`
	ContainerImage struct {
		Repository string `json:"repository"`
		Reference  string `json:"reference"`
		Digest     string `json:"digest"`
	} `json:"containerImage"`
}

func init() {
	if err := json.Unmarshal(pinnedFMUExecutorSourceLockJSON, &pinnedFMUExecutorSourceLock); err != nil {
		panic(fmt.Errorf("embedded FMU Executor source lock is invalid: %w", err))
	}
}

func validateFMUExecutorSourceWithPins(source, versionPin, commitPin, sourceTreePin, runtimePayloadPin string) error {
	info, err := os.Lstat(source)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("FMU Executor source must be a readable, non-symlink directory")
	}
	allowedEntries := map[string]bool{"app": true, "requirements.txt": true, "VERSION": true, "SOURCE.lock.json": true}
	entries, err := os.ReadDir(source)
	if err != nil {
		return fmt.Errorf("FMU Executor source directory could not be read: %w", err)
	}
	for _, entry := range entries {
		if !allowedEntries[entry.Name()] {
			return fmt.Errorf("FMU Executor source contains unexpected top-level entry %q", entry.Name())
		}
	}
	appDirectory := filepath.Join(source, "app")
	appInfo, appErr := os.Lstat(appDirectory)
	if appErr != nil || !appInfo.IsDir() || appInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("FMU Executor source app directory must be a regular, non-symlink directory")
	}
	for _, relative := range []string{"app/main.py", "requirements.txt", "VERSION"} {
		path := filepath.Join(source, relative)
		fileInfo, statErr := os.Lstat(path)
		if statErr != nil || !fileInfo.Mode().IsRegular() || fileInfo.Mode()&os.ModeSymlink != 0 {
			return errors.New("FMU Executor source must contain regular, non-symlink app/main.py, requirements.txt, and VERSION files")
		}
	}
	version, err := os.ReadFile(filepath.Join(source, "VERSION"))
	if err != nil {
		return fmt.Errorf("FMU Executor version could not be read: %w", err)
	}
	got := strings.TrimSpace(string(version))
	if got == "" {
		return errors.New("shared FMU Executor version is empty")
	}
	if versionPin == "" || got != versionPin {
		return fmt.Errorf("shared FMU Executor version %q does not match the pinned station version %q", got, versionPin)
	}
	if !fmuCommitPattern.MatchString(commitPin) || !fmuSHA256Pattern.MatchString(sourceTreePin) || !fmuSHA256Pattern.MatchString(runtimePayloadPin) {
		return errors.New("station FMU Executor source pins are invalid")
	}
	lockPath := filepath.Join(source, "SOURCE.lock.json")
	lockInfo, err := os.Lstat(lockPath)
	if err != nil || !lockInfo.Mode().IsRegular() || lockInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("FMU Executor source must contain a regular, non-symlink SOURCE.lock.json")
	}
	lockBytes, err := os.ReadFile(lockPath)
	if err != nil {
		return fmt.Errorf("FMU Executor source lock could not be read: %w", err)
	}
	var lock fmuExecutorSourceLock
	if err := json.Unmarshal(lockBytes, &lock); err != nil {
		return fmt.Errorf("FMU Executor source lock is invalid: %w", err)
	}
	imageReference := fmt.Sprintf("%s:%s@%s", lock.ContainerImage.Repository, lock.Version, lock.ContainerImage.Digest)
	if lock.SchemaVersion != 1 || lock.Repository != "DecentraLabsCom/FMU-Executor" ||
		lock.RuntimeDownloads || lock.Version != versionPin || lock.Commit != commitPin ||
		lock.SourceTree.Format != "git-ls-tree-manifest-v1" || lock.SourceTree.SHA256 != sourceTreePin ||
		lock.RuntimePayload.Format != "sha256-path-manifest-v1" || lock.RuntimePayload.SHA256 != runtimePayloadPin ||
		lock.ContainerImage.Repository != "ghcr.io/decentralabscom/fmu-executor" ||
		!strings.HasPrefix(lock.ContainerImage.Digest, "sha256:") ||
		!fmuSHA256Pattern.MatchString(strings.TrimPrefix(lock.ContainerImage.Digest, "sha256:")) ||
		lock.ContainerImage.Reference != imageReference {
		return errors.New("FMU Executor source lock does not match the station's pinned release")
	}
	runtimePayloadDigest, err := fmuExecutorRuntimePayloadDigest(source)
	if err != nil {
		return err
	}
	if runtimePayloadPin == "" || runtimePayloadDigest != runtimePayloadPin {
		return errors.New("FMU Executor runtime payload does not match the pinned source contents")
	}
	return nil
}

func fmuExecutorRuntimePayloadDigest(source string) (string, error) {
	paths := []string{"VERSION", "requirements.txt"}
	err := filepath.WalkDir(filepath.Join(source, "app"), func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("FMU Executor runtime payload must not contain symbolic links")
		}
		if entry.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return errors.New("FMU Executor runtime payload may contain only regular files and directories")
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(relative))
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("FMU Executor runtime payload could not be enumerated: %w", err)
	}
	sort.Strings(paths)
	lines := make([]string, 0, len(paths))
	for _, relative := range paths {
		contents, err := os.ReadFile(filepath.Join(source, filepath.FromSlash(relative)))
		if err != nil {
			return "", fmt.Errorf("FMU Executor runtime payload file %s could not be read: %w", relative, err)
		}
		fileDigest := sha256.Sum256(contents)
		lines = append(lines, relative+"\t"+hex.EncodeToString(fileDigest[:]))
	}
	manifest := sha256.Sum256([]byte(strings.Join(lines, "\n") + "\n"))
	return hex.EncodeToString(manifest[:]), nil
}

func copyExecutorTree(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New("FMU Executor source must not contain symbolic links")
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := destination
		if relative != "." {
			target = filepath.Join(destination, relative)
		}
		if entry.IsDir() {
			if err := os.MkdirAll(target, 0755); err != nil {
				return err
			}
			return os.Chown(target, 0, 0)
		}
		if !info.Mode().IsRegular() {
			return errors.New("FMU Executor source may contain only regular files and directories")
		}
		input, err := os.Open(path)
		if err != nil {
			return err
		}
		data, readErr := io.ReadAll(input)
		closeErr := input.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if err := atomicWrite(target, data, 0644); err != nil {
			return err
		}
		return os.Chown(target, 0, 0)
	})
}

func ensureGroup(name string) error {
	if exec.Command("getent", "group", name).Run() == nil {
		return nil
	}
	return exec.Command("groupadd", "--system", name).Run()
}
func ensureUser(name, shell, home string, system, lockPassword bool, primaryGroup string) error {
	created := exec.Command("id", "-u", name).Run() != nil
	if created {
		args := []string{"--create-home", "--home-dir", home, "--shell", shell}
		if name == "labuser" {
			args = []string{"--no-create-home", "--home-dir", home, "--shell", shell}
		}
		if system {
			args = append([]string{"--system"}, args...)
		}
		if primaryGroup != "" {
			args = append(args, "--gid", primaryGroup)
		}
		args = append(args, name)
		if err := exec.Command("useradd", args...).Run(); err != nil {
			return fmt.Errorf("unable to create account %s: %w", name, err)
		}
	}
	if lockPassword && (created || name != "labuser") {
		if err := exec.Command("passwd", "--lock", name).Run(); err != nil {
			return fmt.Errorf("unable to lock password for account %s: %w", name, err)
		}
	}
	return nil
}
func addToGroup(user, group string) error {
	if exec.Command("getent", "group", group).Run() != nil {
		if err := exec.Command("groupadd", "--system", group).Run(); err != nil {
			return err
		}
	}
	return exec.Command("usermod", "--append", "--groups", group, user).Run()
}

func removeFromGroup(user, group string) error {
	output, err := exec.Command("id", "-nG", user).Output()
	if err != nil {
		return err
	}
	for _, current := range strings.Fields(string(output)) {
		if current == group {
			return exec.Command("gpasswd", "--delete", user, group).Run()
		}
	}
	return nil
}

func writeConfig(path string, cfg config.Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}
	if err := os.Chown(filepath.Dir(path), 0, lookupGroup("labstation")); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Dir(path), 0750); err != nil {
		return err
	}
	args := make([]string, len(cfg.Application.Args))
	for i, value := range cfg.Application.Args {
		args[i] = strconv.Quote(value)
	}
	applicationCoordinates := closeCoordinatesSetting(cfg.Application.CloseCoordinates)
	content := fmt.Sprintf(
		"[station]\nname = %s\nprofile = %s\nversion = %s\nstate_dir = %s\nconfig_dir = %s\nlog_dir = %s\nmanagement_user = %s\nmanagement_port = %d\nmanagement_public_key = %s\ngateway_config_url = %s\ntransport = %s\nsupervisor = %s\nguard_grace_seconds = %d\nallow_local_session_eviction = %t\n\n[application]\nid = %s\ncommand = %s\nargs = [%s]\nuser = %s\n%sclose_timeout_seconds = %d\n",
		strconv.Quote(cfg.Name), strconv.Quote(cfg.Profile), strconv.Quote(cfg.Version), strconv.Quote(cfg.StateDir), strconv.Quote(cfg.ConfigDir), strconv.Quote(cfg.LogDir), strconv.Quote(cfg.ManagementUser), cfg.ManagementPort, strconv.Quote(cfg.ManagementPublicKey), strconv.Quote(cfg.GatewayConfigURL), strconv.Quote(cfg.Transport), strconv.Quote(cfg.Supervisor), cfg.GuardGraceSeconds, cfg.AllowLocalSessionEviction, strconv.Quote(cfg.Application.ID), strconv.Quote(cfg.Application.Command), strings.Join(args, ", "), strconv.Quote(cfg.Application.User), applicationCoordinates, cfg.Application.CloseTimeoutSeconds)
	if len(cfg.Applications) > 0 {
		content += "\n"
		for _, application := range cfg.Applications {
			applicationArgs := make([]string, len(application.Args))
			for index, value := range application.Args {
				applicationArgs[index] = strconv.Quote(value)
			}
			content += fmt.Sprintf("[[application.apps]]\nid = %s\ncommand = %s\nargs = [%s]\n%s\n", strconv.Quote(application.ID), strconv.Quote(application.Command), strings.Join(applicationArgs, ", "), closeCoordinatesSetting(application.CloseCoordinates))
		}
	}
	if err := atomicWrite(path, []byte(content), 0640); err != nil {
		return err
	}
	return os.Chown(path, 0, lookupGroup("labstation"))
}

func closeCoordinatesSetting(coordinates []int) string {
	if len(coordinates) == 0 {
		return ""
	}
	values := make([]string, len(coordinates))
	for index, coordinate := range coordinates {
		values[index] = strconv.Itoa(coordinate)
	}
	return fmt.Sprintf("close_coordinates = [%s]\n", strings.Join(values, ", "))
}

func writeApplicationProfile(cfg config.Config) error {
	if cfg.Profile == "fmu-only" {
		return nil
	}
	profile := struct {
		StateDir     string                     `json:"stateDir"`
		Application  config.Application         `json:"application"`
		Applications []config.ApplicationLaunch `json:"applications,omitempty"`
	}{StateDir: cfg.StateDir, Application: cfg.Application, Applications: cfg.Applications}
	data, err := json.Marshal(profile)
	if err != nil {
		return err
	}
	path := "/usr/share/decentralabs/lab-station/app-profile.json"
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return writeManagedConfig(path, string(append(data, '\n')), 0644)
}

func installDirectoryLayout(cfg config.Config) error {
	if err := ensureLogParentAccess(); err != nil {
		return err
	}
	shared := []string{cfg.StateDir, filepath.Join(cfg.StateDir, "commands"), filepath.Join(cfg.StateDir, "commands", "inbox"), filepath.Join(cfg.StateDir, "commands", "processing"), filepath.Join(cfg.StateDir, "commands", "processed"), filepath.Join(cfg.StateDir, "commands", "results"), cfg.LogDir}
	for _, path := range shared {
		if err := os.MkdirAll(path, 0o770); err != nil {
			return err
		}
		if err := os.Chown(path, 0, lookupGroup("labstation")); err != nil {
			return err
		}
		if err := os.Chmod(path, sharedDirectoryMode); err != nil {
			return err
		}
	}
	if err := ensureStationLogFile(cfg.LogDir); err != nil {
		return err
	}
	events := filepath.Join(cfg.StateDir, "session-guard-events.jsonl")
	if _, err := os.Stat(events); os.IsNotExist(err) {
		if err := atomicWrite(events, []byte{}, 0660); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := os.Chown(events, 0, lookupGroup("labstation")); err != nil {
		return err
	}
	if err := os.Chmod(events, 0660); err != nil {
		return err
	}
	for _, path := range []string{"/etc/decentralabs/lab-station"} {
		if err := os.MkdirAll(path, 0750); err != nil {
			return err
		}
		if err := os.Chown(path, 0, lookupGroup("labstation")); err != nil {
			return err
		}
		if err := os.Chmod(path, 0750); err != nil {
			return err
		}
	}
	for _, path := range []string{"/etc/decentralabs/lab-station/ssh", "/etc/decentralabs/lab-station/secrets"} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
		if err := os.Chown(path, 0, 0); err != nil {
			return err
		}
		if err := os.Chmod(path, 0700); err != nil {
			return err
		}
	}
	if err := os.MkdirAll("/usr/lib/decentralabs/lab-station", 0755); err != nil {
		return err
	}
	if err := os.Chown("/usr/lib/decentralabs/lab-station", 0, 0); err != nil {
		return err
	}
	if err := os.Chmod("/usr/lib/decentralabs/lab-station", 0755); err != nil {
		return err
	}
	if err := os.MkdirAll("/usr/share/decentralabs/lab-station", 0755); err != nil {
		return err
	}
	if err := os.Chown("/usr/share/decentralabs/lab-station", 0, 0); err != nil {
		return err
	}
	if err := os.Chmod("/usr/share/decentralabs/lab-station", 0755); err != nil {
		return err
	}
	return nil
}

func ensureLogParentAccess() error {
	const path = "/var/log/decentralabs"
	if err := os.MkdirAll(path, 0755); err != nil {
		return fmt.Errorf("unable to prepare Lab Station log parent: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("Lab Station log parent must be a real directory")
	}
	if err := os.Chown(path, 0, lookupGroup("labstation")); err != nil {
		return fmt.Errorf("unable to set Lab Station log parent group: %w", err)
	}
	if err := os.Chmod(path, 0710); err != nil {
		return fmt.Errorf("unable to allow Lab Station log directory traversal: %w", err)
	}
	return nil
}

func installAuthorizedKey(key string) error {
	if !publicKeyPattern.MatchString(key) {
		return errors.New("invalid management public key")
	}
	sshDir := filepath.Join(labstationOpsHomePath, ".ssh")
	if err := os.MkdirAll(sshDir, 0700); err != nil {
		return err
	}
	source, err := readSSHSource()
	if err != nil {
		return err
	}
	options := `restrict,command="/usr/lib/decentralabs/lab-station/labstation-dispatcher"`
	if source != "" {
		options += `,from="` + source + `"`
	}
	line := options + " " + key + "\n"
	if err := atomicWrite(filepath.Join(sshDir, "authorized_keys"), []byte(line), 0600); err != nil {
		return err
	}
	uid, gid := lookupUser("labstation-ops")
	_ = os.Chown(sshDir, uid, gid)
	_ = os.Chown(filepath.Join(sshDir, "authorized_keys"), uid, gid)
	return nil
}

func ensureStationLogFile(logDir string) error {
	path := filepath.Join(logDir, stationLogFilename)
	daemon, err := lookupUserIDs("labstationd")
	if err != nil {
		return err
	}
	group := lookupGroup("labstation")
	if group == 0 {
		return errors.New("labstation group is unavailable for the station log")
	}
	uid, err := systemIDAsInt(daemon.uid)
	if err != nil {
		return fmt.Errorf("station log uid is invalid: %w", err)
	}
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_APPEND|syscall.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0640)
	if err != nil {
		return fmt.Errorf("unable to prepare station log: %w", err)
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = syscall.Close(fd)
		return errors.New("unable to wrap prepared station log")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("unable to inspect prepared station log: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("station log path must be a regular file")
	}
	if err := file.Chown(uid, group); err != nil {
		return fmt.Errorf("unable to set station log ownership: %w", err)
	}
	if err := file.Chmod(0640); err != nil {
		return fmt.Errorf("unable to set station log permissions: %w", err)
	}
	return nil
}

func installDispatcherWrapper(configPath string) error {
	if !filepath.IsAbs(configPath) || strings.ContainsAny(configPath, "\r\n\x00") {
		return errors.New("station config path must be an absolute path without control characters")
	}
	quoted := strings.ReplaceAll(configPath, "'", "'\\''")
	content := "#!/bin/sh\nexport LABSTATION_CONFIG='" + quoted + "'\nexec /usr/bin/sudo -n --preserve-env=LABSTATION_CONFIG --user=labstationd -- /usr/lib/decentralabs/lab-station/labstation-dispatcher-bin\n"
	path := "/usr/lib/decentralabs/lab-station/labstation-dispatcher"
	if err := atomicWrite(path, []byte(content), 0755); err != nil {
		return err
	}
	return os.Chmod(path, 0755)
}

func installSshPolicy() error {
	if _, err := exec.LookPath("sshd"); err != nil {
		return errors.New("OpenSSH server executable sshd was not found")
	}
	path := "/etc/ssh/sshd_config"
	block := "# BEGIN DecentraLabs Lab Station policy\nMatch User labstation-ops\n    AuthenticationMethods publickey\n    PasswordAuthentication no\n    KbdInteractiveAuthentication no\n    PermitUserRC no\n    ForceCommand /usr/lib/decentralabs/lab-station/labstation-dispatcher\n    AllowTcpForwarding no\n    AllowAgentForwarding no\n    X11Forwarding no\n    PermitTTY no\n    PermitTunnel no\n# END DecentraLabs Lab Station policy\n"
	original, err := os.ReadFile(path)
	if err != nil {
		return errors.New("OpenSSH main configuration is unavailable")
	}
	backup := path + ".decentralabs-lab-station.bak"
	marker := path + ".decentralabs-lab-station.sha256"
	modified := false
	if previous, readErr := os.ReadFile(marker); readErr == nil {
		digest := sha256.Sum256(original)
		if strings.TrimSpace(string(previous)) != hex.EncodeToString(digest[:]) {
			return errors.New("sshd_config changed after Lab Station configured it; review the file and backup before retrying setup")
		}
	} else if !os.IsNotExist(readErr) {
		return readErr
	} else {
		if strings.Contains(string(original), "# BEGIN DecentraLabs Lab Station policy") {
			return errors.New("sshd_config contains an untracked Lab Station policy; review it before retrying setup")
		}
		if _, statErr := os.Stat(backup); os.IsNotExist(statErr) {
			info, infoErr := os.Stat(path)
			if infoErr != nil {
				return infoErr
			}
			if err := atomicWrite(backup, original, info.Mode().Perm()); err != nil {
				return err
			}
			_ = os.Chown(backup, 0, 0)
		} else if statErr != nil {
			return statErr
		}
		updated := append([]byte(nil), original...)
		if len(updated) > 0 && updated[len(updated)-1] != '\n' {
			updated = append(updated, '\n')
		}
		updated = append(updated, []byte("\n"+block)...)
		info, infoErr := os.Stat(path)
		if infoErr != nil {
			return infoErr
		}
		if err := atomicWrite(path, updated, info.Mode().Perm()); err != nil {
			return err
		}
		if err := os.Chown(path, 0, 0); err != nil {
			return err
		}
		modified = true
		digest := sha256.Sum256(updated)
		if err := atomicWrite(marker, []byte(hex.EncodeToString(digest[:])+"\n"), 0600); err != nil {
			_ = atomicWrite(path, original, info.Mode().Perm())
			return err
		}
	}
	rollback := func() {
		if !modified {
			return
		}
		backupData, backupErr := os.ReadFile(backup)
		if backupErr != nil {
			return
		}
		info, infoErr := os.Stat(backup)
		if infoErr == nil {
			_ = atomicWrite(path, backupData, info.Mode().Perm())
			_ = os.Remove(marker)
		}
	}
	validationOutput, err := exec.Command("sshd", "-t").CombinedOutput()
	if err != nil {
		rollback()
		diagnostic := strings.TrimSpace(string(validationOutput))
		if diagnostic != "" {
			return fmt.Errorf("OpenSSH rejected the Lab Station user policy: %s: %w", diagnostic, err)
		}
		return fmt.Errorf("OpenSSH rejected the Lab Station user policy: %w", err)
	}
	out, err := exec.Command("sshd", "-T", "-C", "user=labstation-ops,host=localhost,addr=127.0.0.1").Output()
	if err != nil {
		rollback()
		return errors.New("OpenSSH effective configuration could not be inspected")
	}
	settings := strings.ToLower(string(out))
	for _, required := range []string{"authenticationmethods publickey", "passwordauthentication no", "kbdinteractiveauthentication no", "permituserrc no", "permituserenvironment no", "forcecommand /usr/lib/decentralabs/lab-station/labstation-dispatcher", "allowtcpforwarding no", "allowagentforwarding no", "x11forwarding no", "permittty no", "permittunnel no"} {
		if !strings.Contains(settings, required) {
			rollback()
			return errors.New("OpenSSH did not apply the restricted Station management policy")
		}
	}
	return nil
}

func configuredSshPorts() ([]int, error) {
	out, err := exec.Command("sshd", "-T").Output()
	if err != nil {
		return nil, err
	}
	ports := []int{}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "port" {
			continue
		}
		port, err := strconv.Atoi(fields[1])
		if err != nil || port < 1 || port > 65535 {
			continue
		}
		if !containsPort(ports, port) {
			ports = append(ports, port)
		}
	}
	return ports, nil
}
func containsPort(ports []int, wanted int) bool {
	for _, port := range ports {
		if port == wanted {
			return true
		}
	}
	return false
}

func installHelperPolicy() error {
	helperWrapper := "#!/bin/sh\nexec /usr/lib/decentralabs/lab-station/labstation-helper-bin\n"
	if err := atomicWrite("/usr/lib/decentralabs/lab-station/labstation-helper", []byte(helperWrapper), 0755); err != nil {
		return err
	}
	if err := os.Chown("/usr/lib/decentralabs/lab-station/labstation-helper", 0, 0); err != nil {
		return err
	}
	path := "/etc/sudoers.d/decentralabs-lab-station"
	content := helperSudoersPolicy()
	if err := atomicWrite(path, []byte(content), 0440); err != nil {
		return err
	}
	_ = os.Chown(path, 0, 0)
	_ = os.Chmod(path, 0440)
	visudo, err := exec.LookPath("visudo")
	if err != nil {
		_ = os.Remove(path)
		return errors.New("visudo is required to validate helper permissions")
	}
	if err := exec.Command(visudo, "-cf", path).Run(); err != nil {
		_ = os.Remove(path)
		return errors.New("sudoers policy failed visudo validation")
	}
	return nil
}

func helperSudoersPolicy() string {
	return "Defaults:labstation-ops env_keep += \"LABSTATION_CONFIG\"\n" +
		"labstation-ops ALL=(labstationd) NOPASSWD: /usr/lib/decentralabs/lab-station/labstation-dispatcher-bin \"\"\n" +
		"labstationd ALL=(root) NOPASSWD: /usr/lib/decentralabs/lab-station/labstation-helper \"\"\n" +
		"labuser ALL=(root) NOPASSWD: /usr/lib/decentralabs/lab-station/labstation-helper \"\"\n"
}

const wakeInterfaceConfigPath = "/etc/decentralabs/lab-station/wake-interfaces"
const wakeOriginalConfigPath = "/etc/decentralabs/lab-station/wake-original"
const wakeApplyScriptPath = "/usr/lib/decentralabs/lab-station/labstation-wol"

func installWakePolicy(requested string) error {
	if requested != "" {
		if !wakeInterfacePattern.MatchString(requested) {
			return errors.New("invalid Wake-on-LAN interface name")
		}
		if existing, err := os.ReadFile(wakeInterfaceConfigPath); err == nil && string(existing) != requested+"\n" {
			return errors.New("Wake-on-LAN interface changed since setup; review the managed config before retrying")
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		if _, err := os.Stat(wakeOriginalConfigPath); os.IsNotExist(err) {
			mode, supported, readErr := currentWakeMode(requested)
			if readErr != nil {
				return readErr
			}
			if !supported {
				return errors.New("selected interface does not support Wake-on-LAN magic packets")
			}
			if err := writeManagedConfig(wakeOriginalConfigPath, requested+" "+mode+"\n", 0600); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if err := writeManagedConfig(wakeInterfaceConfigPath, requested+"\n", 0600); err != nil {
			return err
		}
	}
	info, err := os.Lstat(wakeInterfaceConfigPath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("Wake-on-LAN interface config must be a regular non-symlink file")
	}
	raw, err := os.ReadFile(wakeInterfaceConfigPath)
	if err != nil {
		return err
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 1 || !wakeInterfacePattern.MatchString(fields[0]) {
		return errors.New("Wake-on-LAN config must contain exactly one valid interface name")
	}
	iface := fields[0]
	if err := writeManagedConfig(wakeInterfaceConfigPath, string(raw), 0600); err != nil {
		return err
	}
	if _, err := os.Stat(wakeOriginalConfigPath); os.IsNotExist(err) {
		mode, supported, readErr := currentWakeMode(iface)
		if readErr != nil {
			return readErr
		}
		if !supported {
			return errors.New("configured interface does not support Wake-on-LAN magic packets")
		}
		if err := writeManagedConfig(wakeOriginalConfigPath, iface+" "+mode+"\n", 0600); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	original, err := os.ReadFile(wakeOriginalConfigPath)
	if err != nil {
		return err
	}
	if err := writeManagedConfig(wakeOriginalConfigPath, string(original), 0600); err != nil {
		return err
	}
	originalFields := strings.Fields(string(original))
	if len(originalFields) != 2 || originalFields[0] != iface || !regexp.MustCompile(`^[a-z]+$`).MatchString(originalFields[1]) {
		return errors.New("Wake-on-LAN restore state is invalid; review it before retrying setup")
	}
	mode, supported, err := currentWakeMode(iface)
	if err != nil {
		return err
	}
	if !supported {
		return errors.New("configured interface no longer supports Wake-on-LAN magic packets")
	}
	if mode != "g" {
		if err := exec.Command("ethtool", "--change", iface, "wol", "g").Run(); err != nil {
			return fmt.Errorf("Wake-on-LAN could not be enabled on %s: %w", iface, err)
		}
		mode, supported, err = currentWakeMode(iface)
		if err != nil || !supported || mode != "g" {
			return errors.New("Wake-on-LAN did not remain enabled on the configured interface")
		}
	}
	script := "#!/bin/sh\nset -eu\nwhile IFS= read -r iface; do\n    [ -n \"$iface\" ] || continue\n    case \"$iface\" in *[!A-Za-z0-9_.:-]*|'') echo 'invalid configured network interface' >&2; exit 2 ;; esac\n    ethtool --change \"$iface\" wol g\ndone < /etc/decentralabs/lab-station/wake-interfaces\n"
	return writeManagedConfig(wakeApplyScriptPath, script, 0755)
}

func currentWakeMode(iface string) (string, bool, error) {
	if !wakeInterfacePattern.MatchString(iface) {
		return "", false, errors.New("invalid Wake-on-LAN interface name")
	}
	out, err := exec.Command("ethtool", "--show-wol", iface).CombinedOutput()
	if err != nil {
		return "", false, fmt.Errorf("Wake-on-LAN state for %s could not be inspected", iface)
	}
	mode := ""
	supported := false
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Supports Wake-on:") {
			supported = strings.Contains(strings.TrimSpace(strings.TrimPrefix(line, "Supports Wake-on:")), "g")
		}
		if strings.HasPrefix(line, "Wake-on:") {
			values := strings.Fields(line)
			if len(values) > 1 {
				mode = values[1]
			}
		}
	}
	if mode == "" {
		return "", supported, errors.New("Wake-on-LAN driver did not report its current mode")
	}
	return mode, supported, nil
}

func installWakeSupervisor() error {
	if !fileExists(wakeInterfaceConfigPath) {
		return nil
	}
	if sup := host.DetectSupervisor(); sup != nil && sup.Name() == "systemd" {
		unit := "[Unit]\nDescription=DecentraLabs Lab Station Wake-on-LAN persistence\nAfter=network.target\n\n[Service]\nType=oneshot\nExecStart=" + wakeApplyScriptPath + "\nRemainAfterExit=yes\n\n[Install]\nWantedBy=multi-user.target\n"
		return writeManagedConfig("/etc/systemd/system/decentralabs-labstation-wol.service", unit, 0644)
	}
	if sup := host.DetectSupervisor(); sup != nil && sup.Name() == "openrc" {
		script := "#!/sbin/openrc-run\ndescription=\"DecentraLabs Lab Station Wake-on-LAN persistence\"\ndepend() { need net; }\nstart() { ebegin \"Applying Lab Station Wake-on-LAN\"; " + wakeApplyScriptPath + "; eend $?; }\nstop() { return 0; }\n"
		return writeManagedConfig("/etc/init.d/decentralabs-labstation-wol", script, 0755)
	}
	return errors.New("Wake-on-LAN persistence requires systemd or OpenRC")
}

func installTinyDeskSession(cfg config.Config) error {
	if cfg.Application.Command != "" && !strings.HasPrefix(filepath.Clean(cfg.Application.Command), "/opt/lab/apps/") {
		return errors.New("Tiny Desk application command must be under /opt/lab/apps")
	}
	if len(cfg.Applications) > 0 && cfg.Application.Command != "" {
		return errors.New("configure either application.command or application.apps, not both")
	}
	if err := config.ValidateApplicationLaunches(cfg.Applications); err != nil {
		return err
	}
	sesman, err := os.ReadFile(xrdpSesmanPath)
	if err != nil {
		return errors.New("sesman.ini is unavailable; install xrdp before enabling Tiny Desk")
	}
	if err := validateXrdpUserWindowManager(string(sesman)); err != nil {
		return err
	}
	if err := configureTinyDeskRdp(); err != nil {
		return err
	}
	openboxConfigPath := "/usr/share/decentralabs/lab-station/tiny-desk-rc.xml"
	if err := writeManagedConfig(openboxConfigPath, tinyDeskOpenboxConfig, 0644); err != nil {
		return err
	}
	if err := ensureManagedDirectory("/var/lib/decentralabs/lab-station", 0, 0, 0755); err != nil {
		return err
	}
	if err := ensureManagedDirectory(tinyDeskSessionHome, 0, 0, 0755); err != nil {
		return err
	}
	if entries, err := os.ReadDir(tinyDeskSessionHome); err != nil {
		return err
	} else {
		for _, entry := range entries {
			if !oneOf(entry.Name(), ".xsession", ".xsession.sha256", ".xsession-errors", ".Xauthority", tinyDeskUserWindowManager, tinyDeskUserWindowManager+".sha256") {
				return fmt.Errorf("unexpected file in protected Tiny Desk home: %s", entry.Name())
			}
		}
	}
	account, err := user.Lookup("labuser")
	if err != nil {
		return fmt.Errorf("unable to resolve labuser account: %w", err)
	}
	if account.HomeDir != tinyDeskSessionHome {
		output, err := exec.Command("usermod", "--home", tinyDeskSessionHome, "labuser").CombinedOutput()
		if err != nil {
			diagnostic := strings.TrimSpace(string(output))
			if diagnostic != "" {
				return fmt.Errorf("unable to set the protected Tiny Desk session home: %s: %w", diagnostic, err)
			}
			return fmt.Errorf("unable to set the protected Tiny Desk session home: %w", err)
		}
	}
	userIDs, err := lookupUserIDs("labuser")
	if err != nil {
		return err
	}
	workHome := tinyDeskWorkHome
	for _, directory := range tinyDeskWorkDirectories() {
		if err := ensureManagedDirectory(directory, userIDs.uid, userIDs.gid, 0700); err != nil {
			return err
		}
	}
	if err := writeManagedConfig(filepath.Join(tinyDeskSessionHome, ".xsession"), tinyDeskXsession, 0755); err != nil {
		return err
	}
	if err := writeManagedConfig(filepath.Join(tinyDeskSessionHome, tinyDeskUserWindowManager), tinyDeskStartWM, 0755); err != nil {
		return err
	}
	errorLog := filepath.Join(tinyDeskSessionHome, ".xsession-errors")
	if existing, err := os.Lstat(errorLog); err == nil {
		if existing.Mode()&os.ModeSymlink == 0 {
			return errors.New("Tiny Desk session log path is not the managed workspace symlink")
		}
		current, err := os.Readlink(errorLog)
		if err != nil || current != filepath.Join(workHome, ".xsession-errors") {
			return errors.New("Tiny Desk session log path was changed outside Lab Station")
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if err := os.Symlink(filepath.Join(workHome, ".xsession-errors"), errorLog); err != nil {
		return err
	}
	if err := os.Lchown(errorLog, 0, 0); err != nil {
		return err
	}
	authorityLink := filepath.Join(tinyDeskSessionHome, ".Xauthority")
	authorityTarget := filepath.Join(workHome, ".Xauthority")
	if existing, err := os.Lstat(authorityLink); err == nil {
		if existing.Mode()&os.ModeSymlink == 0 {
			return errors.New("Tiny Desk Xauthority path is not the managed workspace symlink")
		}
		current, err := os.Readlink(authorityLink)
		if err != nil || current != authorityTarget {
			return errors.New("Tiny Desk Xauthority path was changed outside Lab Station")
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if err := os.Symlink(authorityTarget, authorityLink); err != nil {
		return err
	}
	if err := os.Lchown(authorityLink, 0, 0); err != nil {
		return err
	}
	if err := configureTinyDeskSesman(); err != nil {
		return err
	}
	return nil
}

const (
	tinyDeskSessionHome       = "/var/lib/decentralabs/lab-station/tiny-desk-session"
	tinyDeskWorkHome          = "/var/lib/decentralabs/lab-station/tiny-desk-home"
	tinyDeskUserWindowManager = "startwm.sh"
	xrdpSesmanPath            = "/etc/xrdp/sesman.ini"
)

func tinyDeskWorkDirectories() []string {
	directories := []string{tinyDeskWorkHome}
	for _, name := range []string{".ssh", ".cache", "tmp", ".config", ".local", ".local/share", ".local/state"} {
		directories = append(directories, filepath.Join(tinyDeskWorkHome, name))
	}
	return directories
}

// Only labuser's protected login home contains this script. The writable
// runtime home is never used to look up shell profiles or Xsession hooks.
const tinyDeskStartWM = `#!/bin/sh
set -eu
umask 077
export HOME=` + tinyDeskWorkHome + `
export TMPDIR="$HOME/tmp"
export XDG_CACHE_HOME="$HOME/.cache"
export XDG_CONFIG_HOME="$HOME/.config"
export XDG_DATA_HOME="$HOME/.local/share"
export XDG_STATE_HOME="$HOME/.local/state"
export XAUTHORITY="${XAUTHORITY:-$HOME/.Xauthority}"
cd "$HOME"
exec >> "$HOME/.xsession-errors" 2>&1
printf '%s tiny-desk stage=session-start display=%s session=%s\n' "$(date -u '+%Y-%m-%dT%H:%M:%S.%NZ')" "${DISPLAY:-unknown}" "${XDG_SESSION_ID:-unknown}"
exec ` + tinyDeskSessionHome + `/.xsession
`

const tinyDeskXsession = `#!/bin/sh
set -eu
/usr/bin/openbox --config-file /usr/share/decentralabs/lab-station/tiny-desk-rc.xml &
printf '%s tiny-desk stage=openbox-start display=%s session=%s pid=%s\n' "$(date -u '+%Y-%m-%dT%H:%M:%S.%NZ')" "${DISPLAY:-unknown}" "${XDG_SESSION_ID:-unknown}" "$!"
exec /usr/bin/labstationctl app launch
`

type accountIDs struct{ uid, gid uint32 }

func systemIDAsInt(id uint32) (int, error) {
	if id > math.MaxInt32 {
		return 0, errors.New("system ID exceeds the supported range")
	}
	return int(id), nil
}

func ensureManagedDirectory(path string, uid, gid uint32, mode os.FileMode) error {
	if uid > math.MaxInt32 || gid > math.MaxInt32 {
		return errors.New("managed directory owner is too large")
	}
	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return errors.New("managed directory must be an absolute path")
	}
	const openDirectory = syscall.O_RDONLY | syscall.O_CLOEXEC | syscall.O_DIRECTORY | syscall.O_NOFOLLOW
	root := string(filepath.Separator)
	fd, err := syscall.Open(root, openDirectory, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }()
	for _, part := range strings.Split(strings.TrimPrefix(clean, root), root) {
		if part == "" {
			continue
		}
		next, err := syscall.Openat(fd, part, openDirectory, 0)
		if errors.Is(err, syscall.ENOENT) {
			if err := syscall.Mkdirat(fd, part, 0755); err != nil && !errors.Is(err, syscall.EEXIST) {
				return err
			}
			next, err = syscall.Openat(fd, part, openDirectory, 0)
		}
		if err != nil {
			return fmt.Errorf("managed path component %s in %s is not a plain directory: %w", part, clean, err)
		}
		_ = syscall.Close(fd)
		fd = next
	}
	if err := syscall.Fchown(fd, int(uid), int(gid)); err != nil {
		return err
	}
	return syscall.Fchmod(fd, uint32(mode.Perm()))
}

func lookupUserIDs(name string) (accountIDs, error) {
	uidOutput, err := exec.Command("id", "-u", name).Output()
	if err != nil {
		return accountIDs{}, fmt.Errorf("unable to resolve %s uid: %w", name, err)
	}
	gidOutput, err := exec.Command("id", "-g", name).Output()
	if err != nil {
		return accountIDs{}, fmt.Errorf("unable to resolve %s gid: %w", name, err)
	}
	uid, uidErr := strconv.ParseUint(strings.TrimSpace(string(uidOutput)), 10, 32)
	gid, gidErr := strconv.ParseUint(strings.TrimSpace(string(gidOutput)), 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 {
		return accountIDs{}, fmt.Errorf("%s uid or gid is invalid", name)
	}
	return accountIDs{uid: uint32(uid), gid: uint32(gid)}, nil
}

// The dedicated rc.xml exposes only window switching and closing shortcuts.
// Openbox's default configuration exposes a root menu and desktop shortcuts.
const tinyDeskOpenboxConfig = `<?xml version="1.0" encoding="UTF-8"?>
<openbox_config xmlns="http://openbox.org/3.4/rc">
  <desktops>
    <number>1</number>
    <firstdesk>1</firstdesk>
  </desktops>
  <keyboard>
    <keybind key="A-Tab">
      <action name="NextWindow"/>
    </keybind>
    <keybind key="A-S-Tab">
      <action name="PreviousWindow"/>
    </keybind>
    <keybind key="A-F4">
      <action name="Close"/>
    </keybind>
  </keyboard>
  <mouse/>
  <applications>
    <application class="*">
      <decor>no</decor>
    </application>
  </applications>
</openbox_config>
`

func writeManagedConfig(path, content string, mode os.FileMode) error {
	expected := []byte(content)
	digest := sha256.Sum256(expected)
	digestText := hex.EncodeToString(digest[:])
	marker := path + ".sha256"
	if info, err := os.Lstat(path); err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		return fmt.Errorf("%s must be a regular non-symlink file", path)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if info, err := os.Lstat(marker); err == nil && (!info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		return fmt.Errorf("%s ownership marker must be a regular non-symlink file", marker)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	markerInfo, markerStatErr := os.Lstat(marker)
	if markerStatErr == nil && (!markerInfo.Mode().IsRegular() || markerInfo.Mode()&os.ModeSymlink != 0) {
		return fmt.Errorf("%s ownership marker must be a regular non-symlink file", marker)
	} else if markerStatErr != nil && !os.IsNotExist(markerStatErr) {
		return markerStatErr
	}
	if markerStatErr == nil {
		if stat, ok := markerInfo.Sys().(*syscall.Stat_t); !ok || stat.Uid != 0 || markerInfo.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("%s ownership marker must be root-owned and private", marker)
		}
	}
	previous, markerErr := os.ReadFile(marker)
	if markerErr != nil && !os.IsNotExist(markerErr) {
		return markerErr
	}
	existingInfo, existingStatErr := os.Lstat(path)
	if existingStatErr == nil && (!existingInfo.Mode().IsRegular() || existingInfo.Mode()&os.ModeSymlink != 0) {
		return fmt.Errorf("%s must be a regular non-symlink file", path)
	} else if existingStatErr != nil && !os.IsNotExist(existingStatErr) {
		return existingStatErr
	}
	existing, existingErr := os.ReadFile(path)
	if existingErr != nil && !os.IsNotExist(existingErr) {
		return existingErr
	}
	if markerErr == nil {
		if existingErr != nil || strings.TrimSpace(string(previous)) == "" {
			return fmt.Errorf("%s ownership marker has no matching managed file", path)
		}
		currentDigest := sha256.Sum256(existing)
		if strings.TrimSpace(string(previous)) != hex.EncodeToString(currentDigest[:]) {
			return fmt.Errorf("%s was changed outside Lab Station; review it before retrying setup", path)
		}
	} else if existingErr == nil && string(existing) != string(expected) {
		return fmt.Errorf("%s already exists outside Lab Station; review it before retrying setup", path)
	}
	if existingErr != nil || string(existing) != string(expected) {
		if err := atomicWrite(path, expected, mode); err != nil {
			return err
		}
	}
	if err := os.Chown(path, 0, 0); err != nil {
		return err
	}
	if err := os.Chmod(path, mode); err != nil {
		return err
	}
	if err := atomicWrite(marker, []byte(digestText+"\n"), 0600); err != nil {
		return err
	}
	if err := os.Chown(marker, 0, 0); err != nil {
		return err
	}
	return os.Chmod(marker, 0600)
}

// xrdp is a host-wide listener. Tiny Desk disables channel redirection so the
// laboratory login cannot mount client drives or forward devices into a lab.
func configureTinyDeskRdp() error {
	path := "/etc/xrdp/xrdp.ini"
	original, err := os.ReadFile(path)
	if err != nil {
		return errors.New("xrdp.ini is unavailable; install xrdp before enabling a graphical profile")
	}
	backup := path + ".decentralabs-lab-station.bak"
	if _, err := os.Stat(backup); os.IsNotExist(err) {
		if err := atomicWrite(backup, original, 0600); err != nil {
			return err
		}
		_ = os.Chown(backup, 0, 0)
	} else if err != nil {
		return err
	}
	marker := path + ".decentralabs-lab-station.sha256"
	if previous, readErr := os.ReadFile(marker); readErr == nil {
		digest := sha256.Sum256(original)
		if strings.TrimSpace(string(previous)) != hex.EncodeToString(digest[:]) {
			return errors.New("xrdp.ini changed after Lab Station configured it; review the file and backup before retrying setup")
		}
	} else if !os.IsNotExist(readErr) {
		return readErr
	}
	lines := strings.Split(string(original), "\n")
	section := ""
	seenChannels := false
	seenMultimon := false
	foundGlobals := false
	output := make([]string, 0, len(lines)+3)
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			if strings.EqualFold(section, "Globals") {
				if !seenChannels {
					output = append(output, "allow_channels=false")
				}
				if !seenMultimon {
					output = append(output, "allow_multimon=false")
				}
			}
			section = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if strings.EqualFold(section, "Globals") {
				foundGlobals = true
			}
			output = append(output, line)
			continue
		}
		if strings.EqualFold(section, "Globals") && !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, ";") {
			key, _, ok := strings.Cut(trimmed, "=")
			if ok {
				switch strings.ToLower(strings.TrimSpace(key)) {
				case "allow_channels":
					line = "allow_channels=false"
					seenChannels = true
				case "allow_multimon":
					line = "allow_multimon=false"
					seenMultimon = true
				}
			}
		}
		output = append(output, line)
	}
	if !foundGlobals {
		return errors.New("xrdp.ini has no [Globals] section; refusing to enable an unisolated Tiny Desk listener")
	}
	if strings.EqualFold(section, "Globals") {
		if !seenChannels {
			output = append(output, "allow_channels=false")
		}
		if !seenMultimon {
			output = append(output, "allow_multimon=false")
		}
	}
	updated := []byte(strings.Join(output, "\n"))
	if err := atomicWrite(path, updated, 0644); err != nil {
		return err
	}
	if err := os.Chown(path, 0, 0); err != nil {
		return err
	}
	digest := sha256.Sum256(updated)
	return atomicWrite(marker, []byte(hex.EncodeToString(digest[:])+"\n"), 0600)
}

// configureTinyDeskSesman keeps labuser's Xauthority and Xorg log writable
// while preserving the original XRDP commands for other accounts.
func configureTinyDeskSesman() error {
	path := xrdpSesmanPath
	original, err := os.ReadFile(path)
	if err != nil {
		return errors.New("sesman.ini is unavailable; install xrdp before enabling Tiny Desk")
	}
	backup := path + ".decentralabs-lab-station.bak"
	if _, err := os.Stat(backup); os.IsNotExist(err) {
		if err := atomicWrite(backup, original, 0600); err != nil {
			return err
		}
		if err := os.Chown(backup, 0, 0); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	marker := path + ".decentralabs-lab-station.sha256"
	if previous, readErr := os.ReadFile(marker); readErr == nil {
		digest := sha256.Sum256(original)
		if strings.TrimSpace(string(previous)) != hex.EncodeToString(digest[:]) {
			return errors.New("sesman.ini changed after Lab Station configured it; review the file and backup before retrying setup")
		}
		// Reapply the current managed changes to the saved host configuration.
		// Installations which had a Station-imposed disconnect timer recover
		// the operator's original host-wide policy during setup.
		info, statErr := os.Lstat(backup)
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
			return errors.New("sesman.ini backup must be a private root-owned regular file")
		}
		original, err = os.ReadFile(backup)
		if err != nil {
			return err
		}
	} else if !os.IsNotExist(readErr) {
		return readErr
	}
	if err := validateXrdpUserWindowManager(string(original)); err != nil {
		return err
	}
	updatedText, originalXorg, originalPath, err := transformXrdpSesmanConfig(string(original))
	if err != nil {
		return err
	}
	if !xrdpSessionHasXauth(originalPath, tinyDeskSessionHome) {
		return errors.New("xauth is unavailable on the original XRDP session PATH")
	}
	ids, err := lookupUserIDs("labuser")
	if err != nil {
		return err
	}
	idPath, err := xrdpIDExecutable()
	if err != nil {
		return err
	}
	if err := ensureManagedDirectory(tinyDeskXauthShimDir, 0, 0, 0755); err != nil {
		return err
	}
	xauthShim := renderXrdpXauthShim(ids.uid, idPath, originalPath, filepath.Join(tinyDeskWorkHome, ".Xauthority"))
	if err := writeManagedConfig(filepath.Join(tinyDeskXauthShimDir, "xauth"), xauthShim, 0755); err != nil {
		return err
	}
	xorgShim := renderXrdpXorgShim(ids.uid, idPath, originalXorg, filepath.Join(tinyDeskWorkHome, ".xorgxrdp.%s.log"))
	if err := writeManagedConfig(tinyDeskXorgShimPath, xorgShim, 0755); err != nil {
		return err
	}
	updated := []byte(updatedText)
	if err := atomicWrite(path, updated, 0644); err != nil {
		return err
	}
	if err := os.Chown(path, 0, 0); err != nil {
		return err
	}
	digest := sha256.Sum256(updated)
	return atomicWrite(marker, []byte(hex.EncodeToString(digest[:])+"\n"), 0600)
}

func installSupervisor(cfg config.Config, configPath string, withFMU bool) error {
	if sup := host.DetectSupervisor(); sup != nil && sup.Name() == "systemd" {
		unit := `[Unit]
Description=DecentraLabs Lab Station daemon
After=network.target decentralabs-labstation-helper.service
Wants=decentralabs-labstation-helper.service

[Service]
Type=simple
User=labstationd
Group=labstation
Environment=LABSTATION_CONFIG=` + configPath + `
ExecStart=/usr/bin/labstationd
Restart=on-failure
RestartSec=5
PrivateTmp=true
ProtectSystem=strict
ProtectHome=read-only
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
LockPersonality=true
MemoryDenyWriteExecute=true
ReadWritePaths=/var/lib/decentralabs/lab-station/data /var/log/decentralabs/lab-station /etc/decentralabs/lab-station/secrets

[Install]
WantedBy=multi-user.target
`
		readWritePaths := []string{cfg.StateDir, cfg.LogDir, "/etc/decentralabs/lab-station/secrets"}
		if cfg.Profile != "fmu-only" {
			readWritePaths = append(readWritePaths, tinyDeskWorkHome)
		}
		if withFMU || fileExists("/opt/decentralabs/fmu-executor/app/main.py") {
			readWritePaths = append(readWritePaths, "/var/lib/decentralabs/fmu-executor/fmu-data")
		}
		unit = strings.ReplaceAll(unit, "ReadWritePaths=/var/lib/decentralabs/lab-station/data /var/log/decentralabs/lab-station /etc/decentralabs/lab-station/secrets", "ReadWritePaths="+strings.Join(readWritePaths, " "))
		helperReadWritePaths := []string{"/etc/decentralabs/lab-station/secrets"}
		if cfg.Profile != "fmu-only" {
			helperReadWritePaths = append(helperReadWritePaths, tinyDeskWorkHome)
		}
		if withFMU || fileExists("/opt/decentralabs/fmu-executor/app/main.py") {
			helperReadWritePaths = append(helperReadWritePaths, "/var/lib/decentralabs/fmu-executor/fmu-data")
		}
		helperUnit := `[Unit]
Description=DecentraLabs Lab Station privileged helper
After=local-fs.target
Before=decentralabs-labstation.service

[Service]
Type=simple
User=root
Group=labstation
ExecStart=/usr/lib/decentralabs/lab-station/labstation-helper-bin --serve
Restart=on-failure
RestartSec=2
RuntimeDirectory=` + privileged.SocketRuntimeDirectoryName + `
RuntimeDirectoryMode=0750
UMask=0007
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=read-only
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
LockPersonality=true
MemoryDenyWriteExecute=true
ReadWritePaths=/etc/decentralabs/lab-station/secrets

[Install]
WantedBy=multi-user.target
`
		helperUnit = strings.ReplaceAll(helperUnit, "ReadWritePaths=/etc/decentralabs/lab-station/secrets", "ReadWritePaths="+strings.Join(helperReadWritePaths, " "))
		fmu := `[Unit]
Description=DecentraLabs FMU Executor
After=network.target

[Service]
Type=simple
User=labstation-fmu
Group=labstation-fmu
EnvironmentFile=-/etc/decentralabs/lab-station/secrets/fmu-internal-token.env
Environment=FMU_ROOT=/var/lib/decentralabs/fmu-executor/fmu-data
Environment=FMU_MAX_SIMULATION_STEPS=600000
Environment=FMU_MAX_SIMULATION_PARAMETERS=256
Environment=FMU_MAX_OUTPUT_SUBSCRIPTION_HZ=1000
Environment=FMU_MAX_INPUT_SCHEDULE_EVENTS=120000
Environment=FMU_MAX_INPUT_SCHEDULE_BYTES=16777216
WorkingDirectory=/opt/decentralabs/fmu-executor
ExecStart=/opt/decentralabs/fmu-executor/.venv/bin/python -m app
Restart=on-failure
RestartSec=5
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=/var/lib/decentralabs/fmu-executor /opt/decentralabs/fmu-executor/fmu-data

[Install]
WantedBy=multi-user.target
`
		if err := atomicWrite("/etc/systemd/system/decentralabs-labstation.service", []byte(unit), 0644); err != nil {
			return err
		}
		if err := atomicWrite("/etc/systemd/system/decentralabs-labstation-helper.service", []byte(helperUnit), 0644); err != nil {
			return err
		}
		if withFMU {
			if err := atomicWrite("/etc/systemd/system/decentralabs-labstation-fmu.service", []byte(fmu), 0644); err != nil {
				return err
			}
		}
		if err := installWakeSupervisor(); err != nil {
			return err
		}
		return exec.Command("systemctl", "daemon-reload").Run()
	}
	if sup := host.DetectSupervisor(); sup != nil && sup.Name() == "openrc" {
		script := "#!/sbin/openrc-run\nexport LABSTATION_CONFIG='" + configPath + "'\ncommand=/usr/bin/labstationd\ncommand_args=\"\"\ncommand_user=labstationd:labstation\ncommand_background=true\npidfile=/run/${RC_SVCNAME}.pid\noutput_log=" + cfg.LogDir + "/labstation.log\nerror_log=" + cfg.LogDir + "/labstation.log\n"
		if err := os.WriteFile("/etc/init.d/decentralabs-labstation", []byte(script), 0755); err != nil {
			return err
		}
		if err := os.Chmod("/etc/init.d/decentralabs-labstation", 0755); err != nil {
			return err
		}
		if withFMU {
			fmuScript := "#!/sbin/openrc-run\ncommand=/opt/decentralabs/fmu-executor/.venv/bin/python\ncommand_args=\"-m app\"\ncommand_user=labstation-fmu:labstation-fmu\ncommand_background=true\npidfile=/run/${RC_SVCNAME}.pid\noutput_log=/var/log/decentralabs/lab-station/fmu-executor.log\nerror_log=/var/log/decentralabs/lab-station/fmu-executor.log\nstart_pre() { [ -r /etc/decentralabs/lab-station/secrets/fmu-internal-token.env ] || return 1; . /etc/decentralabs/lab-station/secrets/fmu-internal-token.env; export FMU_INTERNAL_TOKEN_B64; export FMU_ROOT=/var/lib/decentralabs/fmu-executor/fmu-data; export FMU_MAX_SIMULATION_STEPS=600000; export FMU_MAX_SIMULATION_PARAMETERS=256; export FMU_MAX_OUTPUT_SUBSCRIPTION_HZ=1000; export FMU_MAX_INPUT_SCHEDULE_EVENTS=120000; export FMU_MAX_INPUT_SCHEDULE_BYTES=16777216; }\n"
			if err := os.WriteFile("/etc/init.d/decentralabs-labstation-fmu", []byte(fmuScript), 0755); err != nil {
				return err
			}
			if err := os.Chmod("/etc/init.d/decentralabs-labstation-fmu", 0755); err != nil {
				return err
			}
		}
		return installWakeSupervisor()
	}
	return errors.New("no supported service supervisor was detected")
}

func startManagementServices(cfg config.Config) error {
	sup := host.DetectSupervisor()
	if sup == nil {
		return errors.New("service supervisor unavailable after setup")
	}
	if sup.Name() == "systemd" {
		sshStarted := false
		for _, unit := range []string{"ssh.service", "sshd.service"} {
			if exec.Command("systemctl", "enable", "--now", unit).Run() == nil {
				sshStarted = true
				break
			}
		}
		if !sshStarted {
			return errors.New("SSH server could not be enabled")
		}
		for _, unit := range []string{"ssh.service", "sshd.service"} {
			if exec.Command("systemctl", "reload", unit).Run() == nil {
				break
			}
		}
		if fileExists(wakeInterfaceConfigPath) {
			if err := exec.Command("systemctl", "enable", "--now", "decentralabs-labstation-wol.service").Run(); err != nil {
				return errors.New("Wake-on-LAN persistence service could not be enabled")
			}
		}
		if err := exec.Command("systemctl", "enable", "--now", "decentralabs-labstation-helper.service").Run(); err != nil {
			return fmt.Errorf("privileged helper service could not be enabled: %w", err)
		}
		if err := exec.Command("systemctl", "enable", "--now", "decentralabs-labstation.service").Run(); err != nil {
			return fmt.Errorf("labstationd could not be enabled: %w", err)
		}
		if cfg.Profile != "fmu-only" {
			started := false
			for _, unit := range []string{"xrdp.service", "xrdp"} {
				if exec.Command("systemctl", "enable", "--now", unit).Run() == nil {
					started = true
					break
				}
			}
			if !started {
				return errors.New("xrdp service could not be enabled")
			}
			if err := exec.Command("systemctl", "restart", "xrdp-sesman.service").Run(); err != nil {
				return fmt.Errorf("xrdp-sesman could not reload the Tiny Desk configuration: %w", err)
			}
			restarted := false
			for _, unit := range []string{"xrdp.service", "xrdp"} {
				if exec.Command("systemctl", "restart", unit).Run() == nil {
					restarted = true
					break
				}
			}
			if !restarted {
				return errors.New("xrdp service did not accept the Tiny Desk security configuration")
			}
		}
		return nil
	}
	if sup.Name() == "openrc" {
		if err := exec.Command("rc-update", "add", "sshd", "default").Run(); err != nil {
			return err
		}
		if err := exec.Command("rc-service", "sshd", "start").Run(); err != nil {
			return err
		}
		if err := exec.Command("rc-service", "sshd", "restart").Run(); err != nil {
			return err
		}
		if fileExists(wakeInterfaceConfigPath) {
			if err := exec.Command("rc-update", "add", "decentralabs-labstation-wol", "default").Run(); err != nil {
				return err
			}
			if err := exec.Command("rc-service", "decentralabs-labstation-wol", "start").Run(); err != nil {
				return errors.New("Wake-on-LAN persistence service could not be started")
			}
		}
		if err := exec.Command("rc-update", "add", "decentralabs-labstation", "default").Run(); err != nil {
			return err
		}
		if err := exec.Command("rc-service", "decentralabs-labstation", "start").Run(); err != nil {
			return err
		}
		if cfg.Profile != "fmu-only" {
			if err := exec.Command("rc-update", "add", "xrdp", "default").Run(); err != nil {
				return err
			}
			if exec.Command("rc-service", "-e", "xrdp-sesman").Run() == nil {
				if err := exec.Command("rc-service", "xrdp-sesman", "restart").Run(); err != nil {
					return fmt.Errorf("xrdp-sesman could not reload the Tiny Desk configuration: %w", err)
				}
			}
			if exec.Command("rc-service", "xrdp", "start").Run() != nil {
				if err := exec.Command("rc-service", "xrdp", "restart").Run(); err != nil {
					return err
				}
			} else if err := exec.Command("rc-service", "xrdp", "restart").Run(); err != nil {
				return err
			}
		}
	}
	return nil
}

func lookupGroup(name string) int {
	value, err := user.LookupGroup(name)
	if err != nil {
		return 0
	}
	id, err := strconv.Atoi(value.Gid)
	if err != nil {
		return 0
	}
	return id
}
func lookupUser(name string) (int, int) {
	value, err := user.Lookup(name)
	if err != nil {
		return 0, 0
	}
	uid, _ := strconv.Atoi(value.Uid)
	gid, _ := strconv.Atoi(value.Gid)
	return uid, gid
}
