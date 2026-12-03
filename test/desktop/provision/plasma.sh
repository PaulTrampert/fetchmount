#!/bin/bash
set -euxo pipefail

# Firefox: OneDrive and Google Drive sign in through a browser (M6), and
# the KDE group brings none; without one, links open in KWrite.
dnf -y install @kde-desktop-environment dolphin konsole python3-pyside6 firefox \
  cmake gcc-c++ extra-cmake-modules kf6-kio-devel kf6-kcoreaddons-devel qt6-qtbase-devel

# Autologin into the Plasma Wayland session (SDDM).
mkdir -p /etc/sddm.conf.d
cat > /etc/sddm.conf.d/autologin.conf <<'INI'
[Autologin]
User=vagrant
Session=plasma
INI

# No screen lock, no welcome app; accessibility on.
sudo -u vagrant mkdir -p /home/vagrant/.config
sudo -u vagrant tee /home/vagrant/.config/kscreenlockerrc >/dev/null <<'INI'
[Daemon]
Autolock=false
LockOnResume=false
Timeout=0
INI
sudo -u vagrant tee /home/vagrant/.config/plasma-welcomerc >/dev/null <<'INI'
[General]
LastSeenVersion=99.0.0
ShowUpdatePage=false
INI
sudo -u vagrant tee /home/vagrant/.config/powerdevilrc >/dev/null <<'INI'
[AC][Display]
TurnOffDisplayWhenIdle=false
DimDisplayWhenIdle=false
INI

if systemctl list-unit-files plasmalogin.service >/dev/null 2>&1; then
  systemctl disable gdm 2>/dev/null || true
fi
systemctl enable sddm
systemctl isolate graphical.target || true
