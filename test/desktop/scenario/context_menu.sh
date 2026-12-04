#!/bin/bash
# Open Dolphin's context menu on an item and print the fetchmount actions the
# plugin offered (from its debug log: AT-SPI doesn't expose the popup):
#   context_menu.sh <item name>
# The item is selected through AT-SPI and the menu opened with the Menu key:
# on Wayland, AT-SPI coordinates are window-relative, so no pointer clicks.
set -euo pipefail
A="insession python3 /vagrant/scenario/atspi.py"
log=~/logs/dolphin.log
before=$(wc -l < "$log")
$A select dolphin "list item" "$1"
sleep 0.3
YDOTOOL_SOCKET=/run/ydotoold.sock ydotool key 127:1 127:0   # KEY_COMPOSE: the Menu key
for _ in $(seq 20); do
  tail -n +"$((before + 1))" "$log" | grep -m1 'fetchmount.dolphin: actions' && exit 0
  sleep 0.2
done
echo "no actions logged" >&2
exit 1
