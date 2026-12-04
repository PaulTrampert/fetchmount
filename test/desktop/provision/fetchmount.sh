#!/bin/bash
# Installs fetchmount in a desktop VM and sets up a profile (PLAN.md §13.1).
# Re-run after `vagrant rsync <vm>` to install a new build:
#   vagrant ssh plasma -c 'sudo /vagrant/provision/fetchmount.sh'
# The binaries come from the host's bin/ (make build e2e-tools).
#
# The remote is SFTP to user `remote` on this VM (~remote/data), so the
# remote can be cut off without touching the desktop's own network:
# /vagrant/scenario/offline.sh blocks it with nftables.
set -euxo pipefail
# Vagrant passes on the vagrant user's session variables; as root, dconf and
# GLib would then create root-owned files in /run/user/1000.
unset XDG_RUNTIME_DIR DBUS_SESSION_BUS_ADDRESS

desktop=$(cat /etc/fetchmount-test-desktop 2>/dev/null || true)
if [ -z "$desktop" ]; then
  if rpm -q plasma-workspace >/dev/null 2>&1; then desktop=plasma; else desktop=gnome; fi
  echo "$desktop" > /etc/fetchmount-test-desktop
fi

dnf -y -q install --setopt=install_weak_deps=False fuse3 attr make openssh-server nftables \
  python3-dbus python3-pyside6 python3-pyatspi
if [ "$desktop" = gnome ]; then
  # Nemo and Caja too: the extension's core is shared (PLAN.md §10.2).
  dnf -y -q install --setopt=install_weak_deps=False nautilus-python nemo nemo-python caja python3-caja \
    gnome-shell-extension-appindicator meld
fi
if [ "$desktop" = plasma ]; then
  dnf -y -q install --setopt=install_weak_deps=False extra-cmake-modules kf6-kio-devel kf6-ki18n-devel \
    kf6-kcoreaddons-devel qt6-qtbase-devel gcc-c++ cmake kompare gwenview
fi

make -C /fetchmount install PREFIX=/usr
if [ "$desktop" = plasma ]; then
  make -C /fetchmount install-dolphin PREFIX=/usr
  # The plugins' unit tests need KF6, which only the VM has.
  QT_QPA_PLATFORM=offscreen ctest --test-dir /fetchmount/desktop/dolphin/build --output-on-failure
fi
gtk-update-icon-cache -f -q /usr/share/icons/hicolor || true

# The remote: user `remote` over SFTP on localhost.
id remote >/dev/null 2>&1 || useradd -m remote
install -d -o remote -g remote -m700 /home/remote/.ssh /home/remote/data
systemctl enable --now sshd
# The daemon keeps running when nobody is logged in.
loginctl enable-linger vagrant

sudo -u vagrant bash -euo pipefail <<'SH'
mkdir -p ~/.ssh ~/.config/fetchmount
[ -f ~/.ssh/fetchmount_key ] || ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/fetchmount_key
ssh-keyscan -H 127.0.0.1 2>/dev/null > ~/.ssh/known_hosts
# The remote, set up with fetchmount's own command (in ~/.config/fetchmount/
# remotes.conf). Any other remote there is left as it is.
srv=(host=127.0.0.1 user=remote key_file=~/.ssh/fetchmount_key shell_type=unix
  md5sum_command=md5sum sha1sum_command=sha1sum)
if fetchmount remote show srv > /dev/null 2>&1; then
  fetchmount remote edit srv "${srv[@]}"
else
  fetchmount remote add srv sftp "${srv[@]}"
fi
SH
install -m600 -o remote -g remote /home/vagrant/.ssh/fetchmount_key.pub /home/remote/.ssh/authorized_keys

/vagrant/provision/fixture.sh
# Earlier provisioning runs may have left root-owned files there already.
[ -d /run/user/1000 ] && chown -R vagrant:vagrant /run/user/1000/dconf 2>/dev/null || true

# The profile: fast polling and short timeouts, so scenarios don't wait.
sudo -u vagrant bash -euo pipefail <<'SH'
export XDG_RUNTIME_DIR=/run/user/1000 DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus
systemctl --user stop fetchmountd@work 2>/dev/null || true
rm -rf ~/.config/fetchmount/config.toml ~/.local/state/fetchmount/work
fusermount3 -u -z ~/Cloud 2>/dev/null || true
fetchmount init work --local ~/Cloud --remote srv:data --no-start
cat >> ~/.config/fetchmount/config.toml <<INI
poll_interval = "5s"
upload_delay = "1s"
probe_timeout = "3s"
hydrate_timeout = "10s"
INI
systemctl --user daemon-reload
systemctl --user enable --now fetchmountd@work
SH
