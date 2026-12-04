#!/bin/bash
# Demo (M7b): the app's row while the service throttles, and while the
# account is full, with Sync Now trying again. Against the fake daemon
# (fake-up.sh: test/desktop/fakedaemon, commands on /tmp/fake.in).
F() { echo "$*" > /tmp/fake.in; }
P="insession /vagrant/scenario/demo/pointer.sh"
$P reset; $P move 700 600
F connectivity online; F full 0; F errors 0; F pending 0; sleep 2.5
F pending 4; F syncing 1; F connectivity throttled; sleep 4    # slowed down, not offline
F syncing 0; F pending 0; F connectivity online; sleep 2.5
F pending 2; F full 1; F errors 1; sleep 3.5                     # storage full
$P move 750 337; sleep 1; $P click 750 337; sleep 1               # Sync Now (space was freed)
F full 0; F errors 0; F pending 0; sleep 3
