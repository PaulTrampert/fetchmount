#!/bin/bash
# In the VM: the tray against the fake daemon, fed from a fifo.
# Back to the real daemon: reset.sh, then launch.sh tray fetchmount-tray.
export XDG_RUNTIME_DIR=/run/user/1000
systemctl --user stop fetchmountd@work
for p in $(ps -eo pid,args | awk '$3 == "/usr/bin/fetchmount-tray" || $2 == "/fetchmount/bin/fakedaemon" {print $1}'); do kill $p; done
sleep 1
rm -f /tmp/fake.in; mkfifo /tmp/fake.in
mkdir -p ~/Cloud
setsid bash -c 'tail -f /tmp/fake.in | insession /fetchmount/bin/fakedaemon -profile work -root /home/vagrant/Cloud > /tmp/fake.out 2>&1' < /dev/null > /dev/null 2>&1 &
sleep 1
/vagrant/scenario/launch.sh tray fetchmount-tray -v
sleep 4
insession python3 /vagrant/scenario/traymenu.py click "Open fetchmount…"
