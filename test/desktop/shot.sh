#!/bin/bash
# Host-side screenshot of a test VM:  ./shot.sh fedora-gnome 01-stubs
set -eu
vm=$1 name=$2
out="$(dirname "$0")/artifacts/$vm"
mkdir -p "$out"
VBoxManage controlvm "$(cat "$(dirname "$0")/.vagrant/machines/$vm/virtualbox/id")" screenshotpng "$out/$name.png"
echo "$out/$name.png"
