#!/bin/bash
# Open a file in Nautilus the way a user would: select it in a fresh window, press Enter.
#   nautilus_open.sh <path> <screenshot-wait-secs>
insession nautilus -q >/dev/null 2>&1 || true
sleep 1
insession setsid nautilus --select "$1" >/dev/null 2>&1 < /dev/null &
sleep 3
/vagrant/spike/keys.sh enter
sleep "${2:-3}"
echo "--- opened-urls.log"; cat ~/opened-urls.log
echo "--- windows"; insession gdbus call --session -d org.gnome.Shell -o /org/gnome/Shell -m org.gnome.Shell.Eval 'global.get_window_actors().map(a=>a.meta_window.get_wm_class()+":"+a.meta_window.get_title()).join("|")' 2>/dev/null
