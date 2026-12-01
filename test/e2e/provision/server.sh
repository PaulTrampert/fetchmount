#!/bin/bash
# SFTP server holding the test remote: user `remote`, data in ~remote/data
# (created by fixture.sh, which run.sh runs before every test run).
set -euxo pipefail

rpm -q nftables python3 > /dev/null || dnf -y install --setopt=install_weak_deps=False nftables python3

id remote &>/dev/null || useradd -m remote
install -d -o remote -g remote -m 700 /home/remote/.ssh
touch /home/remote/.ssh/authorized_keys
chown remote:remote /home/remote/.ssh/authorized_keys
chmod 600 /home/remote/.ssh/authorized_keys
systemctl enable --now sshd
