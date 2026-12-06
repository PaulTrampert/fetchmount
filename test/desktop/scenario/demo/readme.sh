#!/bin/bash
# Demo for the README: files start cloud-only, opening one downloads it,
# Download Now and Free Up Space from the context menu, and a file added
# on the remote appearing.
#   readme.sh setup   after reset.sh: the demo's folder on the remote, then
#                     apps.sh ~/Cloud/Welcome
#   readme.sh         the demo itself, while record.sh records
# Only file types Dolphin knows by name and makes no thumbnail of: it reads
# the start of other files (archive.bin, PDFs, videos) just to show them,
# which downloads them and spoils the "nothing is fetched by browsing" point.
set -euo pipefail
d=/home/remote/data/Welcome
if [ "${1:-}" = setup ]; then
  sudo -u remote mkdir -p "$d"
  sudo -u remote tee "$d/Welcome.txt" > /dev/null << 'EOF'
Hello there!

Until a moment ago this file lived only in the cloud.
Opening it brought it to this computer, and it stays here now:
it works offline, and changes you make sync back.

Have a lovely day :)
EOF
  sudo -u remote tee "$d/Pancakes.md" > /dev/null << 'EOF'
# Pancakes

- 1 cup flour
- 1 cup milk
- 1 egg
- a pinch of salt
EOF
  sudo -u remote tee "$d/Reading list.csv" > /dev/null << 'EOF'
title,author
The Hobbit,J. R. R. Tolkien
A Wizard of Earthsea,Ursula K. Le Guin
EOF
  sudo -u remote sh -c "head -c 40000000 /dev/urandom > '$d/Photos backup.tar.gz'"
  sleep 7 # the next poll (5 s in the test profile)
  exit 0
fi
P="insession /vagrant/scenario/demo/pointer.sh"
export YDOTOOL_SOCKET=/run/ydotoold.sock
sleep 2                                       # everything cloud-only
$P dclick ${WELCOME_XY:?}; sleep 4            # open Welcome.txt: downloads, KWrite shows it
ydotool key 29:1 16:1 16:0 29:0 > /dev/null; sleep 2.5   # Ctrl+Q: badge ✓
$P rclick ${BACKUP_XY:?}; sleep 1.5           # context menu on the backup
$P click ${DOWNLOAD_XY:?}; sleep 4            # Download Now
$P rclick $WELCOME_XY; sleep 1.5              # context menu on Welcome.txt
$P click ${FREE_XY:?}; sleep 3                # Free Up Space: cloud-only again
$P move 700 560                               # out of the way
sudo -u remote tee "$d/Thank you.txt" > /dev/null <<< 'Thanks for trying fetchmount!'
sleep 8                                       # the next poll: it appears, cloud-only
