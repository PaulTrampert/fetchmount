#!/bin/bash
# Start the tray probe in the session; print its result after it settles.
pkill -f "python3 /vagrant/spike/tray_probe.py" || true
rm -f ~/tray-result.json
insession setsid python3 /vagrant/spike/tray_probe.py "${1:-600}" > ~/tray.out 2>&1 < /dev/null &
sleep 4; cat ~/tray-result.json 2>/dev/null || cat ~/tray.out
