#!/bin/bash
# Client: runs cloudfsd as user `vagrant` against the server, over SFTP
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
# Our two remotes replace any earlier copies of them; every other remote
# (real clouds set up by hand for cloud.sh, with OAuth tokens in them) is
# kept as it is, and no copy of the file is ever readable by anyone else.
umask 077
conf=~/.config/rclone/rclone.conf
touch "\$conf"
chmod 600 "\$conf"
awk '/^\[/ { skip = (\$0 == "[srv]" || \$0 == "[dav]") } !skip' "\$conf" > "\$conf.new"
cat >> "\$conf.new" <<INI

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
mv "\$conf.new" "\$conf"
umask 022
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
