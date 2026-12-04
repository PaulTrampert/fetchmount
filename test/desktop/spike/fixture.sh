#!/bin/bash
# S0 fixture: a fake "remote" served through throwaway rclone FUSE mounts.
#   ~/Cloud      fuse.rclone, files 0644 (what fetchmountd would report by default)
#   ~/CloudExec  fuse.rclone, files 0755 (exec bit on everything)
#   ~/LocalCtl   plain directory with the same content (non-FUSE control)
set -eu
R=$HOME/remote
rm -rf "$R" "$HOME/LocalCtl"; mkdir -p "$R/Docs" "$HOME/Cloud" "$HOME/CloudExec"
echo "hello from the remote" > "$R/Docs/report.txt"
echo "not downloaded yet" > "$R/Docs/stub-notes.txt"
echo "syncing" > "$R/Docs/uploading.txt"
echo "conflicted" > "$R/Docs/conflict.txt"
head -c 200000 /dev/urandom > "$R/Docs/photo.bin"
link() {  # name url icon
  cat > "$R/$1" <<INI
[Desktop Entry]
Type=Link
Name=${1%%.*}
URL=$2
Icon=$3
X-fetchmount-RemoteId=spike-${RANDOM}
INI
}
link "Quarterly Plan.gdoc.desktop"  "https://example.org/document/d/quarterly/edit" x-office-document
link "Budget.gsheet.desktop"        "https://example.org/spreadsheets/d/budget/edit" x-office-spreadsheet
cp -a "$R" "$HOME/LocalCtl"

for m in Cloud CloudExec; do fusermount3 -uz "$HOME/$m" 2>/dev/null || true; done
rclone mount "$R" "$HOME/Cloud"     --vfs-cache-mode full --dir-cache-time 1s --daemon
rclone mount "$R" "$HOME/CloudExec" --vfs-cache-mode full --dir-cache-time 1s --file-perms 0755 --daemon
sleep 1
findmnt -t fuse.rclone -o TARGET,FSTYPE,OPTIONS
ls -l "$HOME/Cloud" "$HOME/CloudExec"

# Status map read by the emblem/overlay plugins (basename -> state).
cat > "$HOME/spike-status.json" <<'JSON'
{"report.txt": "local", "stub-notes.txt": "cloud", "photo.bin": "cloud",
 "uploading.txt": "syncing", "conflict.txt": "conflict",
 "Quarterly Plan.gdoc.desktop": "online-doc", "Budget.gsheet.desktop": "online-doc",
 "Docs": "local"}
JSON

# Custom emblem icons (the ones not in the standard icon theme).
I=$HOME/.local/share/icons/hicolor/scalable/emblems; mkdir -p "$I"
cp /vagrant/spike/icons/*.svg "$I/"
gtk-update-icon-cache -f -t "$HOME/.local/share/icons/hicolor" 2>/dev/null || true
