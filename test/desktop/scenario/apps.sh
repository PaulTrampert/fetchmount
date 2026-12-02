#!/bin/bash
# (Re)start the apps under test in the graphical session:
#   apps.sh [dolphin-dir]
# Kept in a file: `pkill -f` inside `vagrant ssh -c '…'` matches the remote
# shell's own command line and kills it (S0 report).
pkill -f 'cloudfs_tray|cloudfs-tray' || true
pkill -x dolphin || true
sleep 1
/vagrant/scenario/launch.sh tray cloudfs-tray -v
QT_LOGGING_RULES="cloudfs.dolphin.debug=true" /vagrant/scenario/launch.sh dolphin dolphin --new-window "${1:-$HOME/Cloud}"
for _ in $(seq 50); do
  pgrep -x dolphin > /dev/null && pgrep -f cloudfs-tray > /dev/null && exit 0
  sleep 0.2
done
echo "apps did not start" >&2
exit 1
