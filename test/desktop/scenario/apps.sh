#!/bin/bash
# (Re)start the apps under test in the graphical session: the tray and the
# desktop's file manager (Dolphin, or GNOME Files):
#   apps.sh [folder]
# Kept in a file: `pkill -f` inside `vagrant ssh -c '…'` matches the remote
# shell's own command line and kills it (S0 report).
desktop=$(cat /etc/fetchmount-test-desktop)
pkill -f 'fetchmount_tray|fetchmount-tray' || true
# Viewers a failed run may have left open (a stray Enter in the file
# manager): Loupe reads the photos next to the one it shows.
pkill -x loupe || true
pkill -x gwenview || true
if [ "$desktop" = plasma ]; then
  fm=dolphin
  pkill -x dolphin || true
else
  fm=nautilus
  insession nautilus -q 2>/dev/null || true
  pkill -x nautilus || true
fi
# Session processes on glib2 2.86 (Fedora 43) leak a pidfd per D-Bus or
# AT-SPI client they see (seen in xdg-desktop-portal-gtk, ibus-extension-gtk3
# and setroubleshoot's seapplet) and spin at 100% CPU once they reach their
# file limit; the scenarios start hundreds of clients. Restart any that is
# well on its way (portal: on demand; ibus: `ibus restart` brings it back).
for pid in $(pgrep -u "$USER"); do
  n=$(ls -l /proc/$pid/fd 2> /dev/null | grep -c pidfd)
  ((n > 200)) || continue
  name=$(cat /proc/$pid/comm 2> /dev/null)
  echo "apps.sh: $name ($pid) holds $n pidfds" >&2
  case $name in
  xdg-desktop-por*) systemctl --user restart "$(systemctl --user list-units --plain --no-legend 'xdg-desktop-portal-gtk*' | awk '{print $1; exit}')" ;;
  ibus-extension*) kill "$pid"; insession ibus restart > /dev/null 2>&1 || true ;;
  seapplet) kill "$pid" ;;
  # Anything else (gnome-shell leaks too) is part of the session: only
  # reported. Log out and in, or `sudo systemctl restart gdm`, to clear it.
  *) echo "apps.sh: not restarting $name: it is part of the session" >&2 ;;
  esac
done
sleep 1
rm -f ~/logs/nautilus-ext.log
/vagrant/scenario/launch.sh tray fetchmount-tray -v
if [ "$fm" = dolphin ]; then
  QT_LOGGING_RULES="fetchmount.dolphin.debug=true" /vagrant/scenario/launch.sh dolphin dolphin --new-window "${1:-$HOME/Cloud}"
else
  # The extension logs to its own file (fetchmount_fm).
  FETCHMOUNT_FM_LOG=$HOME/logs/nautilus-ext.log /vagrant/scenario/launch.sh nautilus nautilus --new-window "${1:-$HOME/Cloud}"
fi
for _ in $(seq 50); do
  pgrep -x $fm > /dev/null && pgrep -f fetchmount-tray > /dev/null && exit 0
  sleep 0.2
done
echo "apps did not start" >&2
exit 1
