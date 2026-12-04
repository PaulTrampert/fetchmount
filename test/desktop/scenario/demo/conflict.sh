#!/bin/bash
# Demo: a conflict arises (changed here while offline and on the remote),
# the notification and badges show it, and it's resolved from the tray.
# Before: reset.sh; cat ~/Cloud/Shared/plan.txt; apps.sh ~/Cloud/Shared.
S=/vagrant/scenario
P="insession $S/demo/pointer.sh"
sudo $S/offline.sh; fetchmount refresh > /dev/null 2>&1
sleep 1.5
echo "my change" >> ~/Cloud/Shared/plan.txt
sudo -u remote sh -c 'echo "their change" >> /home/remote/data/Shared/plan.txt'
sleep 2
sudo $S/online.sh; fetchmount refresh > /dev/null 2>&1
sleep 5                                       # notification, conflict badge, the copy
$P click 981 769; sleep 3                     # the tray icon: the conflict window
$P click 893 312; sleep 3                     # Keep Both
$P click 945 167; sleep 2.5                   # close the window
