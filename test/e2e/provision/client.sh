#!/bin/bash
# Client: runs cloudfsd as user `vagrant` against the server, over SFTP
# (remote `srv`) or WebDAV (remote `dav`).
set -euxo pipefail

# The internal network's profile has a gateway nobody answers on; with a
# lower metric than NAT's, it would cut the VM off from the mirrors (as on
# the server, provision/server.sh).
ip route del default via 192.168.77.1 2> /dev/null || true

dnf -y install --setopt=install_weak_deps=False fuse3 vim-enhanced xdg-utils file attr python3

# Binaries come from the host's bin/ (rsynced to /opt/cloudfs/bin).
ln -sf /opt/cloudfs/bin/cloudfsd /usr/local/bin/cloudfsd
ln -sf /opt/cloudfs/bin/cloudfs /usr/local/bin/cloudfs
sed 's|/usr/bin/cloudfsd|/usr/local/bin/cloudfsd|' /opt/cloudfs/packaging/systemd/cloudfsd@.service > /etc/systemd/user/cloudfsd@.service

# User services keep running without a login session.
loginctl enable-linger vagrant

sudo -u vagrant bash -euo pipefail <<SH
mkdir -p ~/.ssh ~/.config/rclone ~/.local/share/applications
[ -f ~/.ssh/e2e_key ] || ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/e2e_key
cat > ~/.config/rclone/rclone.conf <<INI
[srv]
type = sftp
host = ${SERVER_IP}
user = remote
key_file = ~/.ssh/e2e_key
shell_type = unix
md5sum_command = md5sum
sha1sum_command = sha1sum

[dav]
type = webdav
url = http://${SERVER_IP}:8080
vendor = other
INI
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
