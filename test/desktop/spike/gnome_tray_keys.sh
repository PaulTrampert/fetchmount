#!/bin/bash
# Open the SNI menu via the panel icon, pick item N with the keyboard, log dbusmenu traffic.
# Args: icon_x icon_y N
insession dbus-monitor --session "interface='com.canonical.dbusmenu'" > /tmp/dbusmenu.log 2>&1 &
mon=$!; sleep 1
/vagrant/spike/click.sh "$1" "$2" >/dev/null; sleep 1.5
for i in $(seq 1 "$3"); do /vagrant/spike/keys.sh key 108:1 108:0; sleep 0.3; done   # Down
/vagrant/spike/keys.sh enter; sleep 1.5
kill $mon
grep -A2 "member=Event" /tmp/dbusmenu.log | grep string | sort | uniq -c
echo "--- tray-result:"; python3 -c 'import json,os;d=json.load(open(os.path.expanduser("~/tray-result.json")));print("menu",d.get("menu"),"activated",d.get("activated"))'
