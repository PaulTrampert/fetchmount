#!/bin/bash
# (Re)start the apps under test in the graphical session: the tray and the
# desktop's file manager (Dolphin, or GNOME Files):
#   apps.sh [folder]
# Kept in a file: `pkill -f` inside `vagrant ssh -c '…'` matches the remote
# shell's own command line and kills it (S0 report).
desktop=$(cat /etc/cloudfs-test-desktop)
pkill -f 'cloudfs_tray|cloudfs-tray' || true
if [ "$desktop" = plasma ]; then
  fm=dolphin
  pkill -x dolphin || true
else
  fm=nautilus
  insession nautilus -q 2>/dev/null || true
  pkill -x nautilus || true
fi
sleep 1
rm -f ~/logs/nautilus-ext.log
/vagrant/scenario/launch.sh tray cloudfs-tray -v
if [ "$fm" = dolphin ]; then
  QT_LOGGING_RULES="cloudfs.dolphin.debug=true" /vagrant/scenario/launch.sh dolphin dolphin --new-window "${1:-$HOME/Cloud}"
else
  # The extension logs to its own file (cloudfs_fm).
  CLOUDFS_FM_LOG=$HOME/logs/nautilus-ext.log /vagrant/scenario/launch.sh nautilus nautilus --new-window "${1:-$HOME/Cloud}"
fi
for _ in $(seq 50); do
  pgrep -x $fm > /dev/null && pgrep -f cloudfs-tray > /dev/null && exit 0
  sleep 0.2
done
echo "apps did not start" >&2
exit 1
