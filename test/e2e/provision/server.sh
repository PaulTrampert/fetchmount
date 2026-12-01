#!/bin/bash
# SFTP server holding the test remote: user `remote`, data in ~remote/data.
set -euxo pipefail

id remote &>/dev/null || useradd -m remote
install -d -o remote -g remote -m 700 /home/remote/.ssh
touch /home/remote/.ssh/authorized_keys
chown remote:remote /home/remote/.ssh/authorized_keys
chmod 600 /home/remote/.ssh/authorized_keys

# Fixture: a few named files, a large random file, a deep tree of small
# files, an empty directory, and awkward names.
sudo -u remote bash -euo pipefail <<'SH'
cd /home/remote
rm -rf data && mkdir data && cd data
printf 'Hello from the remote\n' > hello.txt
mkdir -p Documents/Plans Media Projects empty-dir
printf '# Notes\n\nline one\nline two\n' > Documents/notes.md
printf 'Plan for 2027:\n- ship cloud-fs\n' > 'Documents/Plans/2027 plan.txt'
printf 'unicode name\n' > 'Documents/Ünïcödé — file.txt'
head -c 64M /dev/urandom > Media/big.bin
for d in $(seq -w 1 20); do
  mkdir -p "Projects/p$d/src/pkg"
  for f in $(seq -w 1 25); do
    printf 'project %s file %s\n' "$d" "$f" > "Projects/p$d/src/file$f.go"
    printf 'pkg %s %s\n' "$d" "$f" > "Projects/p$d/src/pkg/util$f.go"
  done
done
cd /home/remote
(cd data && find . -type f -printf '%P\0' | sort -z | xargs -0 sha256sum) > manifest.sha256
(cd data && find . -mindepth 1 -printf '%y %s %P\n' | sort -k3) > manifest.tree
SH
systemctl enable --now sshd
