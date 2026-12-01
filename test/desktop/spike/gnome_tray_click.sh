#!/bin/bash
# Open the SNI menu via the panel icon, click an item, log dbusmenu traffic.
# Args: icon_x icon_y item_x item_y
insession dbus-monitor --session "interface='com.canonical.dbusmenu'" > /tmp/dbusmenu.log 2>&1 &
mon=$!; sleep 1
/vagrant/spike/click.sh "$1" "$2" >/dev/null; sleep 1.5
/vagrant/spike/click.sh "$3" "$4" >/dev/null; sleep 1.5
kill $mon
grep -E "member=(Event|EventGroup|AboutToShow|GetLayout)" /tmp/dbusmenu.log | sed 's/serial=.*member=/member=/' | sort | uniq -c
grep -A4 "member=Event" /tmp/dbusmenu.log | head -12
echo "--- tray-result:"; python3 -c 'import json,os;d=json.load(open(os.path.expanduser("~/tray-result.json")));print("menu",d.get("menu"),"activated",d.get("activated"))'
