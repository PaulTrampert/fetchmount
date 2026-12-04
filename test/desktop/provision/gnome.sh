#!/bin/bash
set -euxo pipefail
# Vagrant passes on the vagrant user's session variables; as root, dconf and
# GLib would then create root-owned files in /run/user/1000.
unset XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS

dnf -y install @workstation-product-environment nautilus-python \
  gnome-shell-extension-appindicator python3-pyside6 gnome-extensions-app

# Autologin, Wayland.
cat > /etc/gdm/custom.conf <<'INI'
[daemon]
AutomaticLoginEnable=True
AutomaticLogin=vagrant
WaylandEnable=true
INI

# Skip initial setup / tour; no screen lock or blanking; accessibility on (AT-SPI).
sudo -u vagrant mkdir -p /home/vagrant/.config
sudo -u vagrant touch /home/vagrant/.config/gnome-initial-setup-done
mkdir -p /etc/dconf/db/local.d /etc/dconf/profile
printf 'user-db:user\nsystem-db:local\n' > /etc/dconf/profile/user
cat > /etc/dconf/db/local.d/00-fetchmount-test <<'INI'
[org/gnome/desktop/session]
idle-delay=uint32 0
[org/gnome/desktop/screensaver]
lock-enabled=false
[org/gnome/desktop/interface]
toolkit-accessibility=true
enable-hot-corners=false
[org/gnome/desktop/peripherals/mouse]
accel-profile='flat'
[org/gnome/shell]
welcome-dialog-last-shown-version='999'
[org/gnome/desktop/notifications]
show-banners=true
[org/gnome/software]
allow-updates=false
download-updates=false
download-updates-notify=false
INI
dconf update

# A software cursor: VirtualBox screenshots (shot.sh, record.sh) don't
# capture the hardware one. gnome-shell runs under the systemd user
# manager, which reads environment.d (not /etc/environment).
mkdir -p /etc/environment.d
echo MUTTER_DEBUG_DISABLE_HW_CURSORS=1 > /etc/environment.d/90-fetchmount-test.conf

systemctl enable gdm
systemctl isolate graphical.target || true
