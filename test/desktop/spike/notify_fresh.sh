#!/bin/bash
# Kill any running probe, close old notifications, send a fresh probe notification.
pkill -f "python3 /vagrant/spike/notify_probe.py" || true
for i in $(seq 1 20); do
  insession gdbus call --session -d org.freedesktop.Notifications -o /org/freedesktop/Notifications \
    -m org.freedesktop.Notifications.CloseNotification "$i" >/dev/null 2>&1 || true
done
sleep 1; rm -f ~/notify-result.json
insession setsid python3 /vagrant/spike/notify_probe.py "${1:-120}" > ~/notify.out 2>&1 < /dev/null &
sleep 2; grep '"id"' ~/notify-result.json
