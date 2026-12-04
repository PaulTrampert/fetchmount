#!/bin/bash
# Shared provisioning for the desktop test VMs.
set -euxo pipefail

dnf -y install --setopt=install_weak_deps=False \
  rclone fuse3 attr python3-gobject python3-dbus python3-pyatspi \
  ydotool ImageMagick xdg-utils desktop-file-utils libnotify

# Run a command inside the logged-in graphical session of `vagrant`, by
# copying the environment of the session's shell process.
cat > /usr/local/bin/insession <<'SH'
#!/bin/bash
pid=$(pgrep -u vagrant -x gnome-shell || pgrep -u vagrant -x plasmashell | head -1)
if [ -z "$pid" ]; then echo "no graphical session running" >&2; exit 1; fi
while IFS= read -r -d '' kv; do
  case "$kv" in
    WAYLAND_DISPLAY=*|DISPLAY=*|XDG_*|DBUS_SESSION_BUS_ADDRESS=*|DESKTOP_SESSION=*|KDE_*|QT_*|GNOME_*|XAUTHORITY=*) export "$kv";;
  esac
done < /proc/$pid/environ
exec "$@"
SH
chmod +x /usr/local/bin/insession

# ydotool needs a root daemon writing to /dev/uinput; socket shared with vagrant.
mkdir -p /etc/systemd/system/ydotool.service.d
cat > /etc/systemd/system/ydotool.service.d/socket.conf <<'INI'
[Service]
ExecStart=
ExecStart=/usr/bin/ydotoold --socket-path=/run/ydotoold.sock --socket-own=1000:1000
INI
systemctl daemon-reload
systemctl enable --now ydotool.service || true
echo 'export YDOTOOL_SOCKET=/run/ydotoold.sock' > /etc/profile.d/ydotool.sh

systemctl set-default graphical.target

# The bento box's Guest Additions don't match the Fedora 43 kernel; VBoxClient
# then posts a "kernel service is not running" notification at every login.
rm -f /etc/xdg/autostart/vboxclient.desktop

# setroubleshoot's tray applet (Plasma image) leaks a pidfd per D-Bus client
# it looks up; the scenarios start hundreds (every atspi.py, traymenu.py and
# fetchmount call), so it reaches its file limit and spins at 100% CPU. Denials
# are still logged by auditd (ausearch -m AVC,USER_AVC).
rm -f /etc/xdg/autostart/sealertauto.desktop
