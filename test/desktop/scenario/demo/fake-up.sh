#!/bin/bash
# In the VM: the tray against the fake daemon, fed from a fifo.
# Back to the real daemon: reset.sh, then launch.sh tray cloudfs-tray.
export XDG_RUNTIME_DIR=/run/user/1000
systemctl --user stop cloudfsd@work
for p in $(ps -eo pid,args | awk '$3 == "/usr/bin/cloudfs-tray" || $2 == "/cloudfs/bin/fakedaemon" {print $1}'); do kill $p; done
sleep 1
rm -f /tmp/fake.in; mkfifo /tmp/fake.in
mkdir -p ~/Cloud
setsid bash -c 'tail -f /tmp/fake.in | insession /cloudfs/bin/fakedaemon -profile work -root /home/vagrant/Cloud > /tmp/fake.out 2>&1' < /dev/null > /dev/null 2>&1 &
sleep 1
/vagrant/scenario/launch.sh tray cloudfs-tray -v
sleep 4
insession python3 /vagrant/scenario/traymenu.py click "Open cloud-fs…"
