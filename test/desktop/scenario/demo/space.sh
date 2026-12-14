#!/bin/bash
# The app window's What's Using Space view (#131), for screenshots and a
# recording. As vagrant in a desktop VM, after reset.sh:
#   space.sh setup    more data on the remote; some of it downloaded, some
#                     always kept; then the tray (apps.sh)
#   space.sh open     the app window, then the work folder's space view,
#                     with two folders opened
#   space.sh menu     the context menu of Documents
#   space.sh free     Free Up Space on Documents (the menu must be open)
#   space.sh all      unchecks "Only on this device"
#   space.sh demo     after open, for record.sh: Always Keep on Music, Free
#                     Up Space on Documents, then everything listed
set -euo pipefail
S=/vagrant/scenario
A="insession python3 $S/atspi.py"
T="insession python3 $S/traymenu.py"
APP=fetchmount-tray
export XDG_RUNTIME_DIR=/run/user/1000 YDOTOOL_SOCKET=/run/ydotoold.sock
d=/home/remote/data
key() { ydotool key "$1:1" "$1:0" > /dev/null; sleep 0.4; }
HOME_KEY=102 RIGHT=106 DOWN=108 ENTER=28 MENU=127

case "${1:-}" in
setup)
  sudo -u remote mkdir -p "$d/Videos" "$d/Music/Album"
  # Sparse on the remote: never downloaded here, they only take cloud space.
  sudo -u remote truncate -s 700M "$d/Videos/holiday.mp4"
  sudo -u remote truncate -s 450M "$d/Videos/birthday.mp4"
  for i in 1 2 3 4 5 6 7 8; do
    sudo -u remote sh -c "head -c 9000000 /dev/urandom > '$d/Music/Album/track-$i.flac'"
  done
  sudo -u remote sh -c "head -c 60000000 /dev/urandom > '$d/Documents/scans.zip'"
  fetchmount refresh work > /dev/null
  c=~/Cloud
  fetchmount hydrate $c/Documents $c/Music/Album/track-{1,2,3}.flac $c/Photos/photo-{1,2,3}.jpg > /dev/null
  # Projects whole, and one photo: Photos is then partly kept.
  fetchmount pin $c/Projects $c/Photos/photo-1.jpg > /dev/null
  for _ in $(seq 100); do
    [ "$(getfattr --only-values -n user.fetchmount.status $c/Projects/website/style.css 2> /dev/null)" = pinned ] && break
    sleep 0.2
  done
  # A use of each, at different times, for Last Used.
  cat $c/Music/Album/track-1.flac > /dev/null
  $S/apps.sh > /dev/null
  ;;
open)
  insession $S/demo/pointer.sh move 1200 700   # no hover highlight on a row
  if [ "$(cat /etc/fetchmount-test-desktop)" = plasma ]; then
    $T activate
  else
    $T click "Open fetchmount…"   # GNOME: a click only opens the menu
  fi
  $A wait $APP button "Add Folder…"
  $A do $APP button "What's Using Space…"
  $A wait $APP "table cell" Documents
  sleep 1
  # The keyboard opens folders (Qt's only accessible action on a row,
  # Toggle, selects it). Rows: Cloud, Documents, Music, Photos, Projects;
  # Music opens on one folder, Album.
  key $HOME_KEY; key $DOWN; key $DOWN; key $RIGHT; sleep 0.6   # Music
  key $DOWN; key $DOWN; key $RIGHT; sleep 0.6                  # Photos
  key $HOME_KEY; key $DOWN                                     # Documents
  ;;
menu)
  key $MENU   # on the current row (open leaves it on Documents)
  ;;
free)
  key $DOWN; key $DOWN; key $ENTER   # Always Keep, then Free Up Space
  ;;
all)
  $A do $APP "check box" "Only on this device"
  ;;
demo)
  sleep 2
  key $DOWN; sleep 1                       # Music
  key $MENU; sleep 1.5
  key $DOWN; sleep 0.8; key $ENTER         # Always Keep: its tracks download
  sleep 5
  # Music, now the largest, moved up: Cloud, Music, Album, Documents.
  key $HOME_KEY; key $DOWN; key $DOWN; key $DOWN; sleep 1   # Documents
  key $MENU; sleep 1.5
  key $DOWN; key $DOWN; sleep 0.8; key $ENTER   # Free Up Space: it leaves the list
  sleep 4
  $A do $APP "check box" "Only on this device"  # back, as cloud-only
  sleep 4
  ;;
*)
  echo "usage: space.sh setup|open|menu|free|all|demo" >&2
  exit 2
  ;;
esac
