#!/bin/bash
# A clean start: fresh remote data, no local state, every file cloud-only.
#   reset.sh        (as vagrant)
set -euo pipefail
export XDG_RUNTIME_DIR=/run/user/1000
systemctl --user daemon-reload
systemctl --user stop cloudfsd@work
fusermount3 -u -z ~/Cloud 2>/dev/null || true
rm -rf ~/.local/state/cloudfs/work ~/Cloud ~/.cache/thumbnails   # thumbnails: of earlier runs' downloads
sudo /vagrant/scenario/online.sh
sudo /vagrant/provision/fixture.sh
cloudfs init work --local ~/Cloud --remote srv:data --no-check --no-start > /dev/null 2>&1 || true
systemctl --user start cloudfsd@work
for _ in $(seq 50); do
  [ "$(getfattr --only-values -n user.cloudfs.status ~/Cloud/Documents 2>/dev/null)" = dir ] && exit 0
  sleep 0.2
done
echo "mount not ready" >&2
exit 1
