#!/bin/bash
# Server holding the test remote: user `remote`, data in ~remote/data
# (created by fixture.sh, which run.sh runs before every test run), served
# over SFTP (sshd) and WebDAV (davserver, port 8080).
# For the M2 conflict tests it is also a second machine: user `vagrant`
# runs its own fetchmountd on the same data, over SFTP to localhost (peer.sh).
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
rpm -q nftables python3 fuse3 attr > /dev/null || dnf -y install --setopt=install_weak_deps=False nftables python3 fuse3 attr

id remote &>/dev/null || useradd -m remote
install -d -o remote -g remote -m 700 /home/remote/.ssh
touch /home/remote/.ssh/authorized_keys
chown remote:remote /home/remote/.ssh/authorized_keys
chmod 600 /home/remote/.ssh/authorized_keys
systemctl enable --now sshd

# WebDAV on the same data, as user `remote`. fault.sh kills it to drop the
# client's connections; systemd starts it again.
cat > /etc/systemd/system/fetchmount-dav.service <<'UNIT'
[Unit]
Description=fetchmount e2e WebDAV server
After=network-online.target

[Service]
User=remote
ExecStart=/opt/fetchmount/bin/davserver -addr :8080 -root /home/remote/data
Restart=always
RestartSec=1

[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable --now fetchmount-dav
if systemctl is-active -q firewalld; then
  firewall-cmd -q --permanent --add-port=8080/tcp
  firewall-cmd -q --reload
fi

# The second machine's daemon runs as a user service without a login.
loginctl enable-linger vagrant
