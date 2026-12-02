#!/bin/bash
# (Re)creates the test remote's data in ~remote/data, plus the manifests
# the client checks against. run.sh pipes this to the server before every
# run, since the tests change the data.
#
# Work/ is where the write tests make their changes, and Shared/ where the
# remote-change and conflict tests do (M2); both are left out of the
# manifests, so the checks of the rest of the tree are unaffected.
set -euo pipefail

sudo -u remote bash -euo pipefail <<'SH'
cd /home/remote
rm -rf data && mkdir data && cd data
printf 'Hello from the remote\n' > hello.txt
mkdir -p Documents/Plans Media Projects empty-dir Work Shared
printf '# Notes\n\nline one\nline two\n' > Documents/notes.md
printf 'Plan for 2027:\n- ship cloud-fs\n' > 'Documents/Plans/2027 plan.txt'
printf 'unicode name\n' > 'Documents/Ünïcödé — file.txt'
head -c 64M /dev/urandom > Media/big.bin
head -c 32M /dev/urandom > Media/big2.bin
for d in $(seq -w 1 20); do
  mkdir -p "Projects/p$d/src/pkg"
  for f in $(seq -w 1 25); do
    printf 'project %s file %s\n' "$d" "$f" > "Projects/p$d/src/file$f.go"
    printf 'pkg %s %s\n' "$d" "$f" > "Projects/p$d/src/pkg/util$f.go"
  done
done
for f in append-me vim-me rename-me delete-me overwrite-offline gedit-me; do
  printf 'original %s\n' "$f" > "Work/$f.txt"
done
for f in changed deleted stub-gone renamed stub-changed doc plan keep; do
  printf 'original %s\n' "$f" > "Shared/$f.txt"
done
cd /home/remote
(cd data && find . \( -path ./Work -o -path ./Shared \) -prune -o -type f -printf '%P\0' | sort -z | xargs -0 sha256sum) > manifest.sha256
(cd data && find . -mindepth 1 \( -path ./Work -o -path ./Shared \) -prune -o -printf '%y %s %P\n' | sort -k3) > manifest.tree
SH
