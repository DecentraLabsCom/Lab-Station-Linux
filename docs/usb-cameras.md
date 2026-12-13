# Cameras for physical laboratories

Lab Station can serve USB cameras and relay IP cameras over private RTSP.
Lab Gateway pulls the profiles and delivers video to the reserved user's
browser. The camera service starts with the station and opens sources on
demand. Camera management requires systemd 247 or newer.

## USB camera

Use a physical Lab Station with a Video4Linux device.
Install FFmpeg with libx264 at `/usr/bin/ffmpeg` and put the trusted standalone
MediaMTX 1.21.4 binary for your architecture at `/usr/local/bin/mediamtx`.
The camera service uses a dynamic account in the `video` group. The chosen
device must be readable by that group.

```sh
labstationctl camera devices
sudo labstationctl camera configure workbench \
  --device=/dev/v4l/by-id/usb-CAMERA-video-index0 \
  --gateway-address=https://lab.example.edu
sudo labstationctl camera status workbench
```

Choose the device from the listing. Prefer its persistent `by-id` or
`by-path` entry. When setup saved
`--gateway-address`, the command reads the camera source from Gateway's trusted
HTTPS network document. If no address was saved, an interactive command asks
for it. If Gateway reports NAT, cannot reach the document, or has no fixed
camera-relay macvlan address, the command asks for the source address that the
Station actually sees. The command also uses the Station IP observed by Gateway
if it is assigned locally. For manual non-interactive setup, supply both
`--gateway-ip` and `--station-ip`. Use `--station-ip` to select another private
address for RTSP. Keep RTSP on the private lab
network or a VPN. If the station blocks inbound traffic by default, permit the
configured TCP port only from that Gateway address.

The generated `gateway-source.yml` contains the Gateway read credential. Keep
the Station mapped to the lab in Operations and establish its configured
WinRM HTTPS or SSH management connection. In **Lab Manager → Cameras**, select
the lab, choose the Station camera and click **Import and assign**. Lab Manager
transfers the source over the remote management channel and registers it in the
Gateway relay without sending the credential to the browser. Choose a unique
camera ID across the Gateway and a different `--port=8555` for another camera
on the same station.

The managed source delivers H.264 at 640 × 360, 10 fps and up to 350 kbit/s by
default. Set `--width`, `--height`, `--fps` and `--kbps` during configuration.
Use `sudo labstationctl camera stop <id>` to stop the service and disable its
startup, `start <id>` to restore startup, or `remove <id>` to remove the service
and credentials. To update the copied MediaMTX binary or change the device or
profile, remove and configure the camera again, then use **Import and assign**
to refresh the Gateway source.

Verify actual playback from a test reservation and check that folding the panel
releases the device after the idle delays. If playback fails, inspect
`sudo journalctl -u decentralabs-labstation-camera-workbench.service` for device
or encoder errors. Close any application preview that has exclusive use of
the camera.

## IP camera on the station's private network

The station must have a route to the camera's RTSP port through its private
camera network. The Gateway reads the station address reachable from the
Gateway network. The two connections are handled by MediaMTX on the station
and do not require the station to route traffic between the networks.

Save the low profile URL on one line in a protected UTF-8 file. Use the
camera's private IPv4 address and percent-encode special characters in any
credentials. If the camera offers a second profile, save the high profile
URL in another protected file. Set H.264, 8-bit 4:2:0 and no B-frames, and
select the desired resolutions, FPS and bitrates on the camera.

```sh
sudo labstationctl camera configure-ip bench-ip \
  --source-file=/root/camera-low.url --high-source-file=/root/camera-high.url \
  --station-ip=192.168.10.32 --gateway-ip=192.168.10.10 --port=8555
```

Omit `--high-source-file` for one profile. For a self-signed RTSPS certificate,
you can supply its verified SHA-256 fingerprint as 64 hexadecimal digits via
`--source-fingerprint`. This mode requires MediaMTX and forwards the camera
profiles without re-encoding. Its service listens on the selected Station IP and
permits reads only from the Gateway source IP with its read credential.

Use the same `camera status`, `start`, `stop` and `remove` commands as for USB.
In **Lab Manager → Cameras**, select the lab and click **Import and assign**
beside `bench-ip`. Lab Manager registers the exported station endpoint and
reader credential in the Gateway relay. The original camera URLs stay in
protected files on the station.

- [Lab Gateway camera workflow](https://github.com/DecentraLabsCom/Lab-Gateway/blob/main/docs/workflows/physical-lab-cameras.md)
- [FFmpeg Video4Linux devices](https://ffmpeg.org/ffmpeg-devices.html#video4linux2_002c-v4l2)
