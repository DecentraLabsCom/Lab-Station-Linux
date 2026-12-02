// Package camera configures private, on-demand video sources for Lab Gateway.
package camera

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var cameraID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
var videoDevice = regexp.MustCompile(`^/dev/(video[0-9]+|v4l/by-(id|path)/[a-zA-Z0-9_.:+-]+)$`)
var certificateFingerprint = regexp.MustCompile(`^[a-fA-F0-9]{64}$`)
var invalidURLCharacter = regexp.MustCompile(`[\x00-\x20\x7f$#\\]`)

type Settings struct {
	ID, Device, StationIP, GatewayIP string
	Port, Width, Height, FPS, Kbps   int
}

func (s Settings) validate() error {
	if err := s.validateNetwork(); err != nil {
		return err
	}
	if !videoDevice.MatchString(s.Device) {
		return fmt.Errorf("use a /dev/videoN or /dev/v4l/by-id or by-path camera device")
	}
	if s.Width < 160 || s.Width > 1920 || s.Width%2 != 0 ||
		s.Height < 120 || s.Height > 1080 || s.Height%2 != 0 ||
		s.FPS < 1 || s.FPS > 30 || s.Kbps < 80 || s.Kbps > 3000 {
		return fmt.Errorf("invalid video profile (dimensions must be even)")
	}
	return nil
}

func (s Settings) validateNetwork() error {
	if !cameraID.MatchString(s.ID) {
		return fmt.Errorf("camera ID must have 1–48 lowercase letters, digits or hyphens and start with a letter or digit")
	}
	for _, host := range []string{s.StationIP, s.GatewayIP} {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is4() || !ip.IsPrivate() {
			return fmt.Errorf("station and Gateway addresses must be private IPv4 addresses")
		}
	}
	if s.StationIP == s.GatewayIP {
		return fmt.Errorf("station and Gateway addresses must differ")
	}
	if s.Port < 1024 || s.Port > 65535 {
		return fmt.Errorf("RTSP port must be between 1024 and 65535")
	}
	return nil
}

func newPassword() (string, error) {
	var random [24]byte
	_, err := rand.Read(random[:])
	return hex.EncodeToString(random[:]), err
}

type mediaUser struct {
	User        string       `json:"user"`
	Pass        string       `json:"pass,omitempty"`
	IPs         []string     `json:"ips"`
	Permissions []permission `json:"permissions"`
}

type permission struct {
	Action string `json:"action"`
	Path   string `json:"path"`
}

type ipSource struct {
	raw, host, scheme string
}

func parseIPSource(value string) (ipSource, error) {
	raw := strings.TrimSpace(strings.TrimPrefix(value, "\uFEFF"))
	invalid := fmt.Errorf("expected a single RTSP or RTSPS URL with a private IPv4 address and escaped credentials")
	if len(raw) > 4096 || invalidURLCharacter.MatchString(raw) {
		return ipSource{}, invalid
	}
	parsed, err := url.Parse(raw)
	if err != nil || (!strings.HasPrefix(raw, "rtsp://") && !strings.HasPrefix(raw, "rtsps://")) {
		return ipSource{}, invalid
	}
	ip, err := netip.ParseAddr(parsed.Hostname())
	if err != nil || !ip.Is4() || !ip.IsPrivate() {
		return ipSource{}, invalid
	}
	if parsed.Host != ip.String() {
		number, err := strconv.Atoi(parsed.Port())
		if err != nil || number < 1 || number > 65535 {
			return ipSource{}, invalid
		}
	}
	return ipSource{raw: raw, host: ip.String(), scheme: parsed.Scheme}, nil
}

func (s Settings) validateIPSources(low, high ipSource, fingerprint string) error {
	if low.host == "" || low.host == s.StationIP || low.host == s.GatewayIP {
		return fmt.Errorf("the camera must use a private address distinct from Station and Gateway")
	}
	if high.raw != "" && (high.host != low.host || high.raw == low.raw) {
		return fmt.Errorf("the high profile must use a different stream on the same camera address")
	}
	if fingerprint != "" && (!certificateFingerprint.MatchString(fingerprint) ||
		low.scheme != "rtsps" || (high.raw != "" && high.scheme != "rtsps")) {
		return fmt.Errorf("the SHA-256 fingerprint requires 64 hex digits and RTSPS for every profile")
	}
	return nil
}

func (s Settings) render(publisher, reader string) ([]byte, []byte, error) {
	path := "cam-" + s.ID + "-low"
	// MediaMTX starts this process for the first authenticated reader and ends it
	// when the last reader leaves. The local publisher has no read permission.
	command := fmt.Sprintf("/usr/bin/ffmpeg -nostdin -hide_banner -loglevel warning -f v4l2 -i %s"+
		" -an -filter_threads 1 -vf \"scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2,fps=%d\""+
		" -c:v libx264 -threads 2 -profile:v baseline -pix_fmt yuv420p -preset ultrafast -tune zerolatency"+
		" -g %d -b:v %dk -maxrate %dk -bufsize %dk -rtsp_transport tcp -f rtsp rtsp://capture:%s@127.0.0.1:%d/%s",
		s.Device, s.Width, s.Height, s.Width, s.Height, s.FPS, 2*s.FPS, s.Kbps, s.Kbps, s.Kbps,
		publisher, s.Port, path)
	return s.renderRelay("0.0.0.0", reader, []string{path}, []mediaUser{
		{"capture", publisher, []string{"127.0.0.1"}, []permission{{"publish", path}}},
	}, map[string]any{path: map[string]any{
		"runOnDemand": command, "runOnDemandStartTimeout": "4s", "runOnDemandCloseAfter": "2s",
		"overridePublisher": false,
	}})
}

func (s Settings) renderIP(low, high ipSource, fingerprint, reader string) ([]byte, []byte, error) {
	routes := []string{"cam-" + s.ID + "-low"}
	if high.raw != "" {
		routes = append(routes, "cam-"+s.ID+"-high")
	}
	paths := make(map[string]any, len(routes))
	sources := []ipSource{low, high}
	for i, path := range routes {
		paths[path] = map[string]any{
			"source": sources[i].raw, "sourceFingerprint": strings.ToLower(fingerprint),
			"sourceOnDemand": true, "sourceOnDemandStartTimeout": "4s", "sourceOnDemandCloseAfter": "2s",
			"rtspTransport": "tcp",
		}
	}
	return s.renderRelay(s.StationIP, reader, routes, nil, paths)
}

func (s Settings) renderRelay(bindIP, reader string, routes []string, users []mediaUser, paths map[string]any) ([]byte, []byte, error) {
	permissions := make([]permission, 0, len(routes))
	var snippet strings.Builder
	for _, path := range routes {
		permissions = append(permissions, permission{"read", path})
		fmt.Fprintf(&snippet, "  %s:\n    source: rtsp://gateway:%s@%s:%d/%s\n", path, reader, s.StationIP, s.Port, path)
	}
	config := map[string]any{
		"logLevel": "info",
		"rtsp":     true, "rtspAddress": fmt.Sprintf("%s:%d", bindIP, s.Port), "rtspTransports": []string{"tcp"},
		"rtmp": false, "hls": false, "srt": false, "moq": false, "webrtc": false,
		"authInternalUsers": append(users, mediaUser{"gateway", reader, []string{s.GatewayIP}, permissions}),
		"paths":             paths,
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return data, []byte(snippet.String()), nil
}

func (s Settings) renderUnit(dir, cameraIP string) string {
	// PID 1 grants the dynamic user access to the config and bind mounts
	// the executable from the protected camera directory into this unit.
	network := "localhost " + s.GatewayIP + "/32"
	device := "SupplementaryGroups=video\nDeviceAllow=char-video4linux rw\n"
	if cameraIP != "" {
		// The Station IP is needed for the local listener check. MediaMTX
		// still authenticates reads only from the Gateway's IP.
		network += " " + s.StationIP + "/32 " + cameraIP + "/32"
		device = ""
	}
	return fmt.Sprintf(`[Unit]
Description=DecentraLabs camera %s
Wants=network-online.target
After=network-online.target
[Service]
Type=exec
DynamicUser=yes
LoadCredential=mediamtx.yml:%s/mediamtx.yml
BindReadOnlyPaths=%s/mediamtx:/run/labstation-mediamtx
ExecStart=/run/labstation-mediamtx ${CREDENTIALS_DIRECTORY}/mediamtx.yml
Restart=on-failure
RestartSec=3s
IPAddressDeny=any
IPAddressAllow=%s
DevicePolicy=closed
%sNoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
[Install]
WantedBy=multi-user.target
`, s.ID, dir, dir, network, device)
}
