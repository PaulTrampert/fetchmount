#!/bin/bash
# A clean start: fresh remote data, no local state, every file cloud-only.
#   reset.sh        (as vagrant)
set -euo pipefail
export XDG_RUNTIME_DIR=/run/user/1000
systemctl --user daemon-reload
systemctl --user stop fetchmountd@work
fusermount3 -u -z ~/Cloud 2>/dev/null || true
rm -rf ~/.local/state/fetchmount/work ~/Cloud ~/.cache/thumbnails   # thumbnails: of earlier runs' downloads
# The daemon lists the mount there at start (#127); plasma.sh checks it does.
rm -f ~/.config/network_mounts
sudo /vagrant/scenario/online.sh
sudo /vagrant/provision/fixture.sh
fetchmount init work --local ~/Cloud --remote srv:data --no-check --no-start > /dev/null 2>&1 || true
systemctl --user start fetchmountd@work
for _ in $(seq 50); do
  [ "$(getfattr --only-values -n user.fetchmount.status ~/Cloud/Documents 2>/dev/null)" = dir ] && exit 0
  sleep 0.2
done
echo "mount not ready" >&2
exit 1
