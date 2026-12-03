#!/bin/bash
# Demo (GNOME): badges in GNOME Files, nothing downloaded by browsing,
# downloads on open and from the context menu, a remote addition appearing.
# Before: reset.sh; apps.sh ~/Cloud.
P="insession /vagrant/scenario/demo/pointer.sh"
export YDOTOOL_SOCKET=/run/ydotoold.sock
sleep 1.5
$P dclick 645 260; sleep 3.5                  # Photos: all cloud-only, no thumbnails
$P dclick 475 260; sleep 4                    # open photo-1: downloads, Image Viewer shows it
ydotool key 29:1 16:1 16:0 29:0 > /dev/null; sleep 3   # Ctrl+Q: badge ✓, thumbnail
$P rclick 985 260; sleep 2                    # context menu on photo-4 (Image Viewer preloaded 2 and 3)
$P click 1054 642; sleep 3                    # Download Now
$P move 700 560                               # out of the way
sudo -u remote magick -size 640x480 plasma: /home/remote/data/Photos/photo-7.jpg
sleep 8                                       # the next poll: photo-7 appears, cloud-only
