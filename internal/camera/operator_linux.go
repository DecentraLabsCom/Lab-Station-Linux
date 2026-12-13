package camera

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var configRoot = "/etc/decentralabs/lab-station/cameras"
var unitRoot = "/etc/systemd/system"
var systemdRuntimeDir = "/run/systemd/system"
var requireCameraAdministrator = func() bool { return os.Geteuid() == 0 }
var lookupLabstationGroup = user.LookupGroup
var cameraServiceGroupID = cameraGroupID
var chownCameraPath = func(path string, gid int) error { return os.Chown(path, 0, gid) }
var runSystemctl = runSystemctlCommand
var systemctlBinary = "/usr/bin/systemctl"
var cameraStartupTimeout = 5 * time.Second
var cameraStartupPollInterval = 150 * time.Millisecond

const unitPrefix = "decentralabs-labstation-camera-"

var sourceEntry = regexp.MustCompile(`^  cam-([a-z0-9][a-z0-9-]{0,47})-(low|high):$`)
var sourceValue = regexp.MustCompile(`^    source: rtsp://[^\s]+$`)

type cameraCatalogEntry struct {
	ID       string   `json:"id"`
	Profiles []string `json:"profiles"`
}

// ReadPublishedSource exposes only the Station-generated export to the
// authenticated Gateway management transport. It never logs or persists the
// source credentials.
func ReadPublishedSource(args []string, profile string) (string, error) {
	if profile == "fmu-only" {
		return "", errors.New("camera sources are unavailable on this Station profile")
	}
	if len(args) == 1 && args[0] == "catalog" {
		entries, err := cameraCatalog()
		if err != nil {
			return "", err
		}
		encoded, err := json.Marshal(map[string]any{"cameras": entries})
		if err != nil {
			return "", errors.New("camera inventory is invalid")
		}
		return string(encoded), nil
	}
	if len(args) == 2 && args[0] == "export" && cameraID.MatchString(args[1]) {
		return readGatewaySource(args[1])
	}
	return "", errors.New("camera source read command is not allowlisted")
}

func cameraCatalog() ([]cameraCatalogEntry, error) {
	root, err := os.Lstat(configRoot)
	if os.IsNotExist(err) {
		return []cameraCatalogEntry{}, nil
	}
	if err != nil || !root.IsDir() || root.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("camera inventory is unavailable")
	}
	directories, err := os.ReadDir(configRoot)
	if err != nil {
		return nil, errors.New("camera inventory is unavailable")
	}
	entries := make([]cameraCatalogEntry, 0, len(directories))
	for _, entry := range directories {
		if !cameraID.MatchString(entry.Name()) || !entry.IsDir() {
			continue
		}
		raw, err := readGatewaySource(entry.Name())
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimRight(raw, "\r\n"), "\n")
		profiles := make(map[string]bool, 2)
		valid := len(lines) > 0 && len(lines)%2 == 0
		for i := 0; valid && i < len(lines); i += 2 {
			match := sourceEntry.FindStringSubmatch(lines[i])
			if match == nil || match[1] != entry.Name() || !sourceValue.MatchString(lines[i+1]) || profiles[match[2]] {
				valid = false
				break
			}
			profiles[match[2]] = true
		}
		if !valid || !profiles["low"] {
			continue
		}
		item := cameraCatalogEntry{ID: entry.Name(), Profiles: []string{"low"}}
		if profiles["high"] {
			item.Profiles = append(item.Profiles, "high")
		}
		entries = append(entries, item)
		if len(entries) > 64 {
			return nil, errors.New("camera inventory exceeds the supported limit")
		}
	}
	return entries, nil
}

func readGatewaySource(id string) (string, error) {
	root, err := os.Lstat(configRoot)
	if err != nil || !root.IsDir() || root.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("camera source is unavailable")
	}
	dir := filepath.Join(configRoot, id)
	directory, err := os.Lstat(dir)
	if err != nil || !directory.IsDir() || directory.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("camera source is unavailable")
	}
	path := filepath.Join(dir, "gateway-source.yml")
	file, err := os.Lstat(path)
	if err != nil || !file.Mode().IsRegular() || file.Mode()&os.ModeSymlink != 0 || file.Size() > 16384 {
		return "", errors.New("camera source is unavailable")
	}
	content, err := os.ReadFile(path)
	if err != nil || len(content) == 0 || len(content) > 16384 {
		return "", errors.New("camera source is unavailable")
	}
	return string(content), nil
}

func Run(args []string, profile string, configuredGatewayAddress ...string) error {
	gatewayAddress := ""
	if len(configuredGatewayAddress) > 0 {
		gatewayAddress = configuredGatewayAddress[0]
	}
	if len(args) == 1 && args[0] == "devices" {
		for _, pattern := range []string{"/dev/v4l/by-id/*", "/dev/v4l/by-path/*", "/dev/video[0-9]*"} {
			paths, _ := filepath.Glob(pattern)
			for _, path := range paths {
				fmt.Println(path)
			}
		}
		return nil
	}
	if args == nil {
		return errors.New("camera action is required")
	}
	if len(args) == 1 && args[0] == "catalog" || len(args) == 2 && args[0] == "export" {
		result, err := ReadPublishedSource(args, profile)
		if err == nil {
			fmt.Print(result)
		}
		return err
	}
	if len(args) < 2 || !cameraID.MatchString(args[1]) {
		return errors.New("usage: labstationctl camera devices | <configure|configure-ip|status|start|stop|remove> <id> [flags]")
	}
	action, id := args[0], args[1]
	configuring := action == "configure" || action == "configure-ip"
	if !configuring && len(args) != 2 {
		return errors.New("only configure and configure-ip accept flags")
	}
	if !requireCameraAdministrator() {
		return errors.New("camera management requires a local administrator")
	}
	dir := filepath.Join(configRoot, id)
	unit := unitPrefix + id + ".service"
	if configuring {
		if profile == "fmu-only" {
			return errors.New("cameras require a physical Lab Station profile")
		}
		return configure(action, id, dir, unit, args[2:], gatewayAddress)
	}
	if _, err := os.Stat(filepath.Join(dir, "mediamtx.yml")); err != nil {
		return errors.New("camera is not configured")
	}
	switch action {
	case "status":
		fmt.Printf("Gateway source configuration: %s\n", filepath.Join(dir, "gateway-source.yml"))
		return systemctl("status", "--no-pager", "--lines=0", unit)
	case "start":
		return systemctl("enable", "--now", unit)
	case "stop":
		return systemctl("disable", "--now", unit)
	case "remove":
		unitPath := filepath.Join(unitRoot, unit)
		if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
			if err := systemctl("disable", "--now", unit); err != nil {
				return err
			}
			if err := os.Remove(unitPath); err != nil {
				return err
			}
		}
		if err := systemctl("daemon-reload"); err != nil {
			return err
		}
		return removeFiles(dir)
	default:
		return errors.New("unknown camera action")
	}
}

func configure(action, id, dir, unit string, args []string, configuredGatewayAddress string) error {
	settings := Settings{ID: id}
	flags := flag.NewFlagSet("camera "+action, flag.ContinueOnError)
	flags.StringVar(&settings.StationIP, "station-ip", "", "private IPv4 of the station")
	flags.StringVar(&settings.GatewayIP, "gateway-ip", "", "private source IPv4 the station sees for the Gateway")
	gatewayAddress := flags.String("gateway-address", "", "HTTPS Gateway hostname or address for automatic source discovery")
	mediaMTX := flags.String("mediamtx", "/usr/local/bin/mediamtx", "path to the standalone MediaMTX binary")
	flags.IntVar(&settings.Port, "port", 8554, "private RTSP port unique to this camera")
	ipMode := action == "configure-ip"
	var sourceFile, highSourceFile, fingerprint string
	if ipMode {
		flags.StringVar(&sourceFile, "source-file", "", "file containing the private RTSP URL of the low profile")
		flags.StringVar(&highSourceFile, "high-source-file", "", "file containing the optional high profile URL")
		flags.StringVar(&fingerprint, "source-fingerprint", "", "SHA-256 certificate fingerprint for RTSPS sources")
	} else {
		flags.StringVar(&settings.Device, "device", "", "Video4Linux device (prefer a /dev/v4l/by-id path)")
		flags.IntVar(&settings.Width, "width", 640, "encoded width")
		flags.IntVar(&settings.Height, "height", 360, "encoded height")
		flags.IntVar(&settings.FPS, "fps", 10, "encoded frames per second")
		flags.IntVar(&settings.Kbps, "kbps", 350, "encoded bitrate limit in kbit/s")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected camera configuration arguments")
	}
	if strings.TrimSpace(*gatewayAddress) == "" {
		*gatewayAddress = configuredGatewayAddress
	}
	if err := configureCameraAddresses(&settings, *gatewayAddress); err != nil {
		return err
	}
	var cameraIP string
	var low, high ipSource
	listenIP := "0.0.0.0"
	checkIP := "127.0.0.1"
	if ipMode {
		if err := settings.validateNetwork(); err != nil {
			return err
		}
		var err error
		if low, err = loadIPSource(sourceFile); err != nil {
			return fmt.Errorf("low camera profile: %w", err)
		}
		if highSourceFile != "" {
			if high, err = loadIPSource(highSourceFile); err != nil {
				return fmt.Errorf("high camera profile: %w", err)
			}
		}
		if err := settings.validateIPSources(low, high, fingerprint); err != nil {
			return err
		}
		cameraIP = low.host
		listenIP, checkIP = settings.StationIP, settings.StationIP
	} else {
		if err := settings.validate(); err != nil {
			return err
		}
		device, err := os.Stat(settings.Device)
		if err != nil || device.Mode()&os.ModeCharDevice == 0 {
			return errors.New("video device is unavailable or is not a character device")
		}
		ffmpeg, err := os.Stat("/usr/bin/ffmpeg")
		if err != nil || !ffmpeg.Mode().IsRegular() || ffmpeg.Mode().Perm()&0111 == 0 {
			return errors.New("install FFmpeg with libx264 at /usr/bin/ffmpeg")
		}
	}
	localAddress, err := net.Listen("tcp4", net.JoinHostPort(settings.StationIP, "0"))
	if err != nil {
		return errors.New("station address is not assigned to a local interface")
	}
	_ = localAddress.Close()
	if _, err := os.Stat(systemdRuntimeDir); err != nil {
		return errors.New("camera management requires systemd")
	}
	port := fmt.Sprint(settings.Port)
	listener, err := net.Listen("tcp4", net.JoinHostPort(listenIP, port))
	if err != nil {
		return fmt.Errorf("RTSP port %s is unavailable: %w", port, err)
	}
	_ = listener.Close()
	if !filepath.IsAbs(*mediaMTX) {
		return errors.New("pass the absolute path of a trusted MediaMTX binary")
	}
	source, err := os.Open(*mediaMTX)
	if err != nil {
		return fmt.Errorf("open MediaMTX binary: %w", err)
	}
	defer source.Close()
	if info, err := source.Stat(); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return errors.New("MediaMTX must be a regular executable")
	}
	if err := os.MkdirAll(configRoot, 0750); err != nil {
		return err
	}
	if err := setCameraReadPermissions(configRoot, 0750); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0750); err != nil {
		return fmt.Errorf("create camera configuration (use camera remove before reconfiguring): %w", err)
	}
	if err := setCameraReadPermissions(dir, 0750); err != nil {
		_ = os.Remove(dir)
		return err
	}
	published := false
	unitPath := filepath.Join(unitRoot, unit)
	unitCreated := false
	defer func() {
		if !published {
			if unitCreated {
				_ = systemctl("disable", "--now", unit)
				_ = os.Remove(unitPath)
				_ = systemctl("daemon-reload")
			}
			_ = removeFiles(dir)
		}
	}()
	binary := filepath.Join(dir, "mediamtx")
	if err := copyExecutable(binary, source); err != nil {
		return err
	}
	reader, err := newPassword()
	if err != nil {
		return err
	}
	var serviceConfig, gatewayConfig []byte
	if ipMode {
		serviceConfig, gatewayConfig, err = settings.renderIP(low, high, fingerprint, reader)
	} else {
		publisher, passwordErr := newPassword()
		if passwordErr != nil {
			return passwordErr
		}
		serviceConfig, gatewayConfig, err = settings.render(publisher, reader)
	}
	if err != nil {
		return err
	}
	for name, content := range map[string][]byte{"mediamtx.yml": serviceConfig, "gateway-source.yml": gatewayConfig} {
		mode := os.FileMode(0600)
		if name == "gateway-source.yml" {
			mode = 0640
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, mode); err != nil {
			return err
		}
		if err := chownCameraPath(path, cameraServiceGroupID()); err != nil {
			return errors.New("could not protect the camera source file for Lab Station service access")
		}
		if err := os.Chmod(path, mode); err != nil {
			return errors.New("could not protect the camera source file for Lab Station service access")
		}
	}
	// Credentials are delivered to the dynamic service user. The copied
	// executable is read-only and exposed outside the protected config folder
	// through systemd's service-specific mount.
	file, err := os.OpenFile(unitPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	unitCreated = true
	_, writeErr := file.WriteString(settings.renderUnit(dir, cameraIP))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if err := systemctl("daemon-reload"); err != nil {
		return err
	}
	if err := systemctl("enable", "--now", unit); err != nil {
		return err
	}
	if err := waitForListener(unit, checkIP, port); err != nil {
		return err
	}
	published = true
	fmt.Printf("Camera configured. Merge %s under paths in the Gateway relay configuration.\n",
		filepath.Join(dir, "gateway-source.yml"))
	return nil
}

func cameraGroupID() int {
	group, err := lookupLabstationGroup("labstation")
	if err != nil {
		return -1
	}
	groupID, err := strconv.Atoi(group.Gid)
	if err != nil {
		return -1
	}
	return groupID
}

func setCameraReadPermissions(path string, mode os.FileMode) error {
	groupID := cameraServiceGroupID()
	if groupID < 0 {
		return errors.New("Lab Station service group is unavailable")
	}
	if err := chownCameraPath(path, groupID); err != nil {
		return errors.New("could not grant camera source access to the Lab Station service")
	}
	if err := os.Chmod(path, mode); err != nil {
		return errors.New("could not restrict camera source permissions")
	}
	return nil
}

func loadIPSource(path string) (ipSource, error) {
	info, err := os.Stat(path)
	if path == "" || err != nil || !info.Mode().IsRegular() || info.Size() > 8192 {
		return ipSource{}, errors.New("provide a readable RTSP URL file (up to 8 KiB)")
	}
	file, err := os.Open(path)
	if err != nil {
		return ipSource{}, errors.New("unable to open RTSP URL file")
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, 8193))
	if err != nil || len(content) > 8192 {
		return ipSource{}, errors.New("unable to read RTSP URL file")
	}
	return parseIPSource(string(content))
}

func copyExecutable(path string, source io.Reader) error {
	target, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0755)
	if err != nil {
		return err
	}
	_, err = io.Copy(target, source)
	return errors.Join(err, target.Close())
}

func removeFiles(dir string) error {
	for _, name := range []string{"mediamtx.yml", "gateway-source.yml", "mediamtx"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return os.Remove(dir)
}

func systemctl(args ...string) error {
	return runSystemctl(args...)
}

func runSystemctlCommand(args ...string) error {
	cmd := exec.Command(systemctlBinary, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
	}
	return nil
}

func waitForListener(unit, host, port string) error {
	deadline := time.Now().Add(cameraStartupTimeout)
	for time.Now().Before(deadline) {
		if conn, err := net.DialTimeout("tcp4", net.JoinHostPort(host, port), 150*time.Millisecond); err == nil {
			_ = conn.Close()
			return systemctl("is-active", "--quiet", unit)
		}
		time.Sleep(cameraStartupPollInterval)
	}
	return fmt.Errorf("camera RTSP listener did not start; inspect journalctl -u %s", unit)
}
