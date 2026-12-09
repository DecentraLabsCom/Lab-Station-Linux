#!/bin/sh
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
if [ ! -f /.dockerenv ]; then
    echo "setup integration test must run in a disposable Docker container" >&2
    exit 2
fi
if [ "$(id -u)" -ne 0 ]; then
    echo "setup integration test requires the disposable container to run as root" >&2
    exit 2
fi

cd "$ROOT"
FAKE_BIN=$(mktemp -d)
trap 'rm -rf "$FAKE_BIN"' EXIT HUP INT TERM
# The OpenRC adapter test runs on systemd-based images too, so create the
# service-script directory that an OpenRC host provides.
mkdir -p /run/systemd/system /etc/ssh /etc/xrdp /etc/init.d
if ! command -v xauth >/dev/null 2>&1; then
    printf '#!/bin/sh\nexit 0\n' > /usr/bin/xauth
    chmod 0755 /usr/bin/xauth
fi
printf 'Include /etc/ssh/sshd_config.d/*.conf\n' > /etc/ssh/sshd_config
printf '[Globals]\nallow_channels=true\nallow_multimon=true\n' > /etc/xrdp/xrdp.ini
printf '[Globals]\nEnableUserWindowManager=true\nUserWindowManager=startwm.sh\n\n[Security]\nXAuthorityInSystemDir=no\n\n[Xorg]\nparam=Xorg\nparam=-config\nparam=xrdp/xorg.conf\nparam=-noreset\nparam=-nolisten\nparam=tcp\nparam=-logfile\nparam=.xorgxrdp.%%s.log\n' > /etc/xrdp/sesman.ini

# Other XRDP users continue to use the site's existing default script.
printf '#!/bin/sh\nexit 0\n' > /etc/xrdp/startwm.sh
cp /etc/xrdp/startwm.sh /tmp/labstation-original-startwm.sh

cat > "$FAKE_BIN/systemctl" <<'EOF'
#!/bin/sh
printf '%s\n' "$*" >> /tmp/labstation-test-systemctl.log
for failure in "${LABSTATION_TEST_SYSTEMCTL_FAIL_EXACT_1:-}" "${LABSTATION_TEST_SYSTEMCTL_FAIL_EXACT_2:-}"; do
  if [ -n "$failure" ] && [ "$*" = "$failure" ]; then
    exit 1
  fi
done
if [ -n "${LABSTATION_TEST_SYSTEMCTL_FAIL_MATCH:-}" ] && printf '%s\n' "$*" | grep -Fq "$LABSTATION_TEST_SYSTEMCTL_FAIL_MATCH"; then
  exit 1
fi
exit "${LABSTATION_TEST_SYSTEMCTL_EXIT:-0}"
EOF

cat > "$FAKE_BIN/sshd" <<'EOF'
#!/bin/sh
case "$1" in
  -t)
    if [ "${LABSTATION_TEST_SSHD_FAIL:-0}" = 1 ]; then
      echo 'sshd: Bad configuration option: SyntheticDirective' >&2
      exit 1
    fi
    ;;
  -T)
    cat <<SETTINGS
port 22
port 2222
authenticationmethods publickey
passwordauthentication no
kbdinteractiveauthentication no
permituserrc no
permituserenvironment ${LABSTATION_TEST_SSHD_PERMIT_USER_ENVIRONMENT:-no}
forcecommand /usr/lib/decentralabs/lab-station/labstation-dispatcher
allowtcpforwarding no
allowagentforwarding no
x11forwarding no
permittty no
permittunnel no
SETTINGS
    ;;
  *) exit 2 ;;
esac
EOF

cat > "$FAKE_BIN/getent" <<'EOF'
#!/bin/sh
case "$1" in
  group) grep -q "^$2:" /etc/group ;;
  passwd) grep -q "^$2:" /etc/passwd ;;
  *) exit 2 ;;
esac
EOF

cat > "$FAKE_BIN/groupadd" <<'EOF'
#!/bin/sh
for group do :; done
gid=$(awk -F: 'BEGIN { max=3000 } $3 >= max { max=$3+1 } END { print max }' /etc/group)
printf '%s:x:%s:\n' "$group" "$gid" >> /etc/group
EOF

cat > "$FAKE_BIN/useradd" <<'EOF'
#!/bin/sh
home=/var/lib/empty
shell=/usr/sbin/nologin
name=
primary_group=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --home-dir) shift; home=$1 ;;
    --shell) shift; shell=$1 ;;
    --gid) shift; primary_group=$1 ;;
    --*) ;;
    *) name=$1 ;;
  esac
  shift
done
[ -n "$name" ] || exit 2
uid=$(awk -F: 'BEGIN { max=3000 } $3 >= max { max=$3+1 } END { print max }' /etc/passwd)
if [ -n "$primary_group" ]; then
  getent group "$primary_group" >/dev/null 2>&1 || exit 6
  gid=$(awk -F: -v name="$primary_group" '$1 == name { print $3; exit }' /etc/group)
else
  if getent group "$name" >/dev/null 2>&1; then
    echo "useradd: group '$name' already exists" >&2
    exit 9
  fi
  groupadd --system "$name"
  gid=$(awk -F: -v name="$name" '$1 == name { print $3; exit }' /etc/group)
fi
printf '%s:x:%s:%s::%s:%s\n' "$name" "$uid" "$gid" "$home" "$shell" >> /etc/passwd
mkdir -p "$home"
EOF

cat > "$FAKE_BIN/usermod" <<'EOF'
#!/bin/sh
if [ "$1" = "--home-dir" ]; then
  echo "usermod: unrecognized option '--home-dir'" >&2
  exit 2
fi
if [ "$1" = "--home" ]; then
  home=$2
  account=$3
  if [ "${LABSTATION_TEST_USERMOD_FAIL:-0}" = 1 ]; then
    echo 'usermod: Synthetic home update failure' >&2
    exit 1
  fi
  printf '%s\n' "$*" >> /tmp/labstation-test-usermod.log
  awk -F: -v account="$account" -v home="$home" 'BEGIN { OFS=":" } $1 == account { $6=home } { print }' /etc/passwd > /etc/passwd.labstation-new
  mv /etc/passwd.labstation-new /etc/passwd
  exit 0
fi
if [ "$1" = "--append" ] && [ "$2" = "--groups" ]; then
  group=$3
  account=$4
  awk -F: -v group="$group" -v account="$account" 'BEGIN { OFS=":" } $1 == group { if ($4 == "") $4=account; else if (","$4"," !~ ","account",") $4=$4","account } { print }' /etc/group > /etc/group.labstation-new
  mv /etc/group.labstation-new /etc/group
fi
exit 0
EOF

cat > "$FAKE_BIN/passwd" <<'EOF'
#!/bin/sh
exit 0
EOF

cat > "$FAKE_BIN/python3" <<'EOF'
#!/bin/sh
[ "$1" = "-m" ] && [ "$2" = "venv" ] || exit 2
if [ "${LABSTATION_TEST_PYTHON_VENV_FAIL:-0}" = 1 ]; then
  echo 'python3: Synthetic venv creation failure' >&2
  exit 1
fi
venv=$4
mkdir -p "$venv/bin"
if [ "${LABSTATION_TEST_PIP_FAIL:-0}" = 1 ]; then
  python_exit=1
else
  python_exit=0
fi
cat > "$venv/bin/python" <<PYTHON
#!/bin/sh
exit $python_exit
PYTHON
chmod 0755 "$venv/bin/python"
EOF

cat > "$FAKE_BIN/ethtool" <<'EOF'
#!/bin/sh
if [ "$1" = "--show-wol" ]; then
  if [ "${LABSTATION_TEST_ETHTOOL_SHOW_FAIL:-0}" = 1 ]; then
    echo 'ethtool: Synthetic state query failure' >&2
    exit 1
  fi
  supports=${LABSTATION_TEST_ETHTOOL_SUPPORTS:-pumbg}
  if [ -n "${LABSTATION_TEST_ETHTOOL_SUPPORTS_AFTER_CHANGE:-}" ] && [ -f /tmp/labstation-test-wol-changed ]; then
    supports=$LABSTATION_TEST_ETHTOOL_SUPPORTS_AFTER_CHANGE
  fi
  printf 'Supports Wake-on: %s\n' "$supports"
  if [ "${LABSTATION_TEST_ETHTOOL_NO_MODE:-0}" != 1 ]; then
    printf 'Wake-on: %s\n' "$(cat /tmp/labstation-test-wol-mode)"
  fi
  exit 0
fi
if [ "$1" = "--change" ] && [ "$3" = "wol" ] && [ "$4" = "g" ]; then
  if [ "${LABSTATION_TEST_ETHTOOL_CHANGE_FAIL:-0}" = 1 ]; then
    echo 'ethtool: Synthetic change failure' >&2
    exit 1
  fi
  if [ "${LABSTATION_TEST_ETHTOOL_CHANGE_PERSIST:-1}" = 1 ]; then
    printf 'g\n' > /tmp/labstation-test-wol-mode
  fi
  : > /tmp/labstation-test-wol-changed
  exit 0
fi
exit 2
EOF

cat > "$FAKE_BIN/rc-service" <<'EOF'
#!/bin/sh
printf 'rc-service %s\n' "$*" >> /tmp/labstation-test-openrc.log
for failure in "${LABSTATION_TEST_OPENRC_FAIL_EXACT_1:-}" "${LABSTATION_TEST_OPENRC_FAIL_EXACT_2:-}"; do
  if [ -n "$failure" ] && [ "$*" = "$failure" ]; then
    exit 1
  fi
done
exit 0
EOF

cat > "$FAKE_BIN/rc-update" <<'EOF'
#!/bin/sh
printf 'rc-update %s\n' "$*" >> /tmp/labstation-test-openrc.log
for failure in "${LABSTATION_TEST_OPENRC_FAIL_EXACT_1:-}" "${LABSTATION_TEST_OPENRC_FAIL_EXACT_2:-}"; do
  if [ -n "$failure" ] && [ "$*" = "$failure" ]; then
    exit 1
  fi
done
exit 0
EOF

chmod 0755 "$FAKE_BIN"/*
export PATH="$FAKE_BIN:$PATH"
rm -f /tmp/labstation-test-systemctl.log
rm -f /tmp/labstation-test-openrc.log
rm -f /tmp/labstation-test-usermod.log
printf 'd\n' > /tmp/labstation-test-wol-mode

export LABSTATION_SETUP_E2E=1
if [ -n "${LABSTATION_SETUP_TEST_BINARY:-}" ]; then
    "$LABSTATION_SETUP_TEST_BINARY" -test.run '^TestSetupEndToEnd$'
else
	SETUP_COVERAGE_PROFILE=${LABSTATION_SETUP_COVERAGE_PROFILE:-/tmp/labstation-setup.cover}
	go test -coverprofile="$SETUP_COVERAGE_PROFILE" ./internal/agent
	COVERAGE_REPORT=$(go tool cover -func="$SETUP_COVERAGE_PROFILE")
    printf '%s\n' "$COVERAGE_REPORT" | grep -E '^github.com/decentralabs/lab-station-linux/internal/agent/|^total:'
    AGENT_COVERAGE=$(printf '%s\n' "$COVERAGE_REPORT" | awk '$1 == "total:" { gsub("%", "", $3); print $3 }')
    COVERAGE_MINIMUM=${LABSTATION_COVERAGE_MINIMUM:-80.0}
    if ! awk -v coverage="$AGENT_COVERAGE" -v minimum="$COVERAGE_MINIMUM" 'BEGIN { exit !(coverage >= minimum) }'; then
        echo "Lab Station agent coverage is below the ${COVERAGE_MINIMUM}% installer test gate: ${AGENT_COVERAGE:-unavailable}%" >&2
        exit 1
    fi
fi

CONFIG=/etc/decentralabs/lab-station/e2e.toml
KEYS=/var/lib/labstation-ops/.ssh/authorized_keys
test -f "$CONFIG"
grep -q '^profile = "hybrid"$' "$CONFIG"
grep -q '^management_port = 2222$' "$CONFIG"
test "$(stat -c '%a' "$CONFIG")" = 640
grep -q '^restrict,command="/usr/lib/decentralabs/lab-station/labstation-dispatcher" ssh-ed25519 ' "$KEYS"
grep -q '^PermitRootLogin no$' /etc/ssh/sshd_config
SSHD_MARKER=/etc/ssh/sshd_config.decentralabs-lab-station.sha256
test -f "$SSHD_MARKER"
test "$(stat -c '%a' "$SSHD_MARKER")" = 600
test "$(sha256sum /etc/ssh/sshd_config | cut -d ' ' -f 1)" = "$(cat "$SSHD_MARKER")"
test -f /usr/lib/decentralabs/lab-station/labstation-dispatcher
grep -q "LABSTATION_CONFIG='/etc/decentralabs/lab-station/e2e-no-fmu.toml'" /usr/lib/decentralabs/lab-station/labstation-dispatcher
grep -q 'sudo -n --preserve-env=LABSTATION_CONFIG --user=labstationd' /usr/lib/decentralabs/lab-station/labstation-dispatcher
test "$(stat -c '%a' /etc/sudoers.d/decentralabs-lab-station)" = 440
grep -q '^labstationd ALL=(root) NOPASSWD:' /etc/sudoers.d/decentralabs-lab-station
grep -q '^labuser ALL=(root) NOPASSWD:' /etc/sudoers.d/decentralabs-lab-station
for account in labstation-ops labstation-fmu; do
    if id -nG "$account" | tr ' ' '\n' | grep -qx labstation; then
        echo "$account must not belong to the labstation group" >&2
        exit 1
    fi
done
id -nG labstation-fmu | tr ' ' '\n' | grep -qx labstation-fmu
test -d /var/lib/decentralabs/lab-station/data/commands/inbox
test "$(stat -c '%a' /var/lib/decentralabs/lab-station/data)" = 2770
cmp /etc/xrdp/startwm.sh /tmp/labstation-original-startwm.sh
test "$(stat -c '%u:%g:%a' /var/lib/decentralabs/lab-station/tiny-desk-session/startwm.sh)" = '0:0:755'
test -f /var/lib/decentralabs/lab-station/tiny-desk-session/.xsession
test "$(stat -c '%u:%g:%a' /var/lib/decentralabs/lab-station/tiny-desk-session)" = '0:0:755'
test "$(stat -c '%u:%g:%a' /var/lib/decentralabs/lab-station/tiny-desk-session/.xsession)" = '0:0:755'
test "$(readlink /var/lib/decentralabs/lab-station/tiny-desk-session/.xsession-errors)" = '/var/lib/decentralabs/lab-station/tiny-desk-home/.xsession-errors'
test "$(readlink /var/lib/decentralabs/lab-station/tiny-desk-session/.Xauthority)" = '/var/lib/decentralabs/lab-station/tiny-desk-home/.Xauthority'
LABUSER_UID=$(awk -F: '$1 == "labuser" { print $3 }' /etc/passwd)
test "$(stat -c '%u:%a' /var/lib/decentralabs/lab-station/tiny-desk-home)" = "$LABUSER_UID:700"
for dir in .ssh .cache tmp .config .local .local/share .local/state; do
    test "$(stat -c '%u:%a' "/var/lib/decentralabs/lab-station/tiny-desk-home/$dir")" = "$LABUSER_UID:700"
done
test "$(awk -F: '$1 == "labuser" { print $6 }' /etc/passwd)" = '/var/lib/decentralabs/lab-station/tiny-desk-session'
test "$(stat -c '%a' /usr/share/decentralabs/lab-station/app-profile.json)" = 644
test "$(stat -c '%a' /usr/share/decentralabs/lab-station/tiny-desk-rc.xml)" = 644
grep -q '^allow_channels=false$' /etc/xrdp/xrdp.ini
grep -q '^allow_multimon=false$' /etc/xrdp/xrdp.ini
test -f /etc/xrdp/xrdp.ini.decentralabs-lab-station.bak
grep -q '^param=/usr/lib/decentralabs/lab-station/xrdp-xorg$' /etc/xrdp/sesman.ini
grep -q '^PATH=/usr/lib/decentralabs/lab-station/xrdp-auth-bin:' /etc/xrdp/sesman.ini
test -x /usr/lib/decentralabs/lab-station/xrdp-auth-bin/xauth
test -x /usr/lib/decentralabs/lab-station/xrdp-xorg
test -f /etc/xrdp/sesman.ini.decentralabs-lab-station.bak
test -f /opt/decentralabs/fmu-executor/app/main.py
test -f /etc/systemd/system/decentralabs-labstation-fmu.service
test "$(stat -c '%a' /var/lib/decentralabs/fmu-executor/fmu-data)" = 750
test "$(cat /tmp/labstation-test-wol-mode)" = g
test -f /etc/systemd/system/decentralabs-labstation-wol.service
grep -q 'daemon-reload' /tmp/labstation-test-systemctl.log
grep -q 'enable --now ssh.service' /tmp/labstation-test-systemctl.log
grep -q 'enable --now decentralabs-labstation.service' /tmp/labstation-test-systemctl.log
grep -q 'enable --now xrdp.service' /tmp/labstation-test-systemctl.log
grep -q '^labuser:' /etc/passwd

echo "Linux setup end-to-end checks passed in the disposable container."
