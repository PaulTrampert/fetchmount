#!/bin/bash
# Demo (GNOME): a conflict arises (changed here while offline and on the
# remote); the notification, badges and the copy show it, and it's
# resolved from the tray (AppIndicator extension).
# Before: reset.sh; cat ~/Cloud/Shared/plan.txt; apps.sh ~/Cloud/Shared.
S=/vagrant/scenario
P="insession $S/demo/pointer.sh"
sudo $S/offline.sh; fetchmount refresh > /dev/null 2>&1
sleep 1.5
echo "my change" >> ~/Cloud/Shared/plan.txt
sudo -u remote sh -c 'echo "their change" >> /home/remote/data/Shared/plan.txt'
sleep 2
sudo $S/online.sh; fetchmount refresh > /dev/null 2>&1
sleep 5                                       # notification, conflict badges, the copy
$P click 1152 15; sleep 2                     # the tray menu
$P click 1133 230; sleep 3                    # Resolve Conflicts (1)…
$P click 901 359; sleep 3                     # Keep Both
$P click 951 206; sleep 2.5                   # close the window
