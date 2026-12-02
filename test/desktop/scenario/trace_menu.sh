#!/bin/bash
# Debug: stack traces of Dolphin opening a file while its context menu is built.
#   trace_menu.sh <item name>
pid=$(pgrep -x dolphin)
sudo dnf -y -q install strace >/dev/null 2>&1
YDOTOOL_SOCKET=/run/ydotoold.sock ydotool key 1:1 1:0
insession python3 /vagrant/scenario/atspi.py select dolphin "list item" "$1"
sudo rm -f /tmp/trace.txt
sudo strace -f -k -e trace=openat,statx,newfstatat -p "$pid" -o /tmp/trace.txt 2>/dev/null &
sleep 3
YDOTOOL_SOCKET=/run/ydotoold.sock ydotool key 127:1 127:0
sleep 3
sudo pkill -INT strace
sleep 1
YDOTOOL_SOCKET=/run/ydotoold.sock ydotool key 1:1 1:0
sudo wc -l /tmp/trace.txt
sudo grep -n "openat.*Cloud" /tmp/trace.txt | head
