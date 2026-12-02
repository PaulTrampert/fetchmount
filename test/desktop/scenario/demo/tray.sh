#!/bin/bash
# Demo: the tray menu pauses and resumes syncing; a change made while
# paused waits (pending-upload badge) and uploads on resume.
# Before: reset.sh; apps.sh ~/Cloud/Shared.
P="insession /vagrant/scenario/demo/pointer.sh"
sleep 1.5
$P rclick 981 769; sleep 2                   # the tray menu
$P click 1048 701; sleep 2                    # Pause Syncing: the icon shows paused
$P move 700 450
echo "- a new idea" >> ~/Cloud/Shared/ideas.txt; sleep 4   # stays pending-upload
$P rclick 981 769; sleep 2.5                 # paused: the menu says what waits
$P click 1055 667; sleep 3                    # Resume Syncing: it uploads
$P move 700 450; sleep 1.5
