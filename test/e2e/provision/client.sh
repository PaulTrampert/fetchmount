#!/bin/bash
# Client: runs fetchmountd as user `vagrant` against the server, over SFTP
# (remote `srv`) or WebDAV (remote `dav`).
set -euxo pipefail

# The internal network's profile has a gateway nobody answers on, at a
# lower metric than NAT's: as the default route it cuts the VM off from the
# mirrors. Deleting the route doesn't last (NetworkManager puts it back when
# the interface comes up again, as the nonet phase makes it), so the profile
# is told never to provide one. Vagrant writes that profile with a /tmp
# SELinux label, which stops NetworkManager saving it until relabelled.
restorecon /etc/NetworkManager/system-connections/*.nmconnection
nmcli con mod enp0s8 ipv4.never-default yes
nmcli con up enp0s8 > /dev/null

# rclone (the program) plays the other client in cloud.sh.
dnf -y install --setopt=install_weak_deps=False fuse3 vim-enhanced xdg-utils file attr python3 rclone

# Binaries come from the host's bin/ (rsynced to /opt/fetchmount/bin).
ln -sf /opt/fetchmount/bin/fetchmountd /usr/local/bin/fetchmountd
ln -sf /opt/fetchmount/bin/fetchmount /usr/local/bin/fetchmount
sed 's|/usr/bin/fetchmountd|/usr/local/bin/fetchmountd|' /opt/fetchmount/packaging/systemd/fetchmountd@.service > /etc/systemd/user/fetchmountd@.service

# User services keep running without a login session.
loginctl enable-linger vagrant

sudo -u vagrant bash -euo pipefail <<'SH'
mkdir -p ~/.ssh ~/.config/rclone ~/.local/share/applications
[ -f ~/.ssh/e2e_key ] || ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/e2e_key
# The remotes under test (srv, dav) are set up by scenario.sh with
# `fetchmount remote add`. ~/.config/rclone/rclone.conf is only for remotes set
# up by hand for cloud.sh (real clouds, with OAuth tokens in them): it is
# never written here.
# A stand-in "application" for xdg-open: records what it was asked to open.
cat > ~/.local/share/applications/e2e-viewer.desktop <<INI
[Desktop Entry]
Type=Application
Name=E2E Viewer
Exec=/e2e/viewer.sh %f
MimeType=text/plain;text/markdown;
NoDisplay=true
INI
xdg-mime default e2e-viewer.desktop text/plain text/markdown
SH
