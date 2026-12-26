#!/bin/bash
# Installs fetchmount in a desktop VM and sets up a profile (PLAN.md §13.1).
# Re-run after `vagrant rsync <vm>` to install a new build:
#   vagrant ssh plasma -c 'sudo /vagrant/provision/fetchmount.sh'
# By default it installs the host's build: bin/ (make build e2e-tools) and
# `make install`, the quickest way to try a change. With FETCHMOUNT_INSTALL=rpm
# it installs the rpms in dist/rpm/ instead (`make rpm`, on Fedora 43), the
# way users do:
#   FETCHMOUNT_INSTALL=rpm vagrant provision plasma --provision-with fetchmount
#   vagrant ssh plasma -c 'sudo FETCHMOUNT_INSTALL=rpm /vagrant/provision/fetchmount.sh'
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

install=${FETCHMOUNT_INSTALL:-make}
# What the scenarios use besides fetchmount: the remote, offline.sh, AT-SPI,
# and the apps opened from the file manager; sqlite for fake_link.sh.
dnf -y -q install --setopt=install_weak_deps=False attr openssh-server nftables python3-pyatspi sqlite
if [ "$desktop" = gnome ]; then
  # Nemo and Caja too: the extension's core is shared (PLAN.md §10.2).
  dnf -y -q install --setopt=install_weak_deps=False nemo caja meld
else
  # The last two make Dolphin's PDF previews (#174): the KDE group brings
  # them too, but only as long as it lists them.
  dnf -y -q install --setopt=install_weak_deps=False kompare gwenview \
    kdegraphics-thumbnailers ghostscript
fi

case $install in
rpm)
  # As a user would: the packages for this desktop, with their dependencies
  # and weak dependencies (the AppIndicator extension on GNOME) pulled in by
  # dnf (README, "Fedora").
  rpms=(/fetchmount/dist/rpm/fetchmount-[0-9]*.fc43.x86_64.rpm /fetchmount/dist/rpm/fetchmount-tray-*.rpm)
  if [ "$desktop" = gnome ]; then
    rpms+=(/fetchmount/dist/rpm/fetchmount-{nautilus,nemo,caja}-*.rpm)
  else
    rpms+=(/fetchmount/dist/rpm/fetchmount-dolphin-*.rpm)
  fi
  # reinstall too: the same version, rebuilt, is installed again.
  dnf -y -q install "${rpms[@]}"
  dnf -y -q reinstall "${rpms[@]}" 2> /dev/null || true
  ;;
make)
  # What the install targets below need (scripts/deps.txt). No Go: bin/
  # is the host's build.
  if [ "$desktop" = gnome ]; then
    /fetchmount/scripts/install-deps.sh --yes install-cli install-tray install-tray-gnome \
      install-nautilus install-nemo install-caja
  else
    /fetchmount/scripts/install-deps.sh --yes install-cli install-tray install-dolphin
  fi
  # The copy here has no .git: the tray, the extensions and the plugins are
  # stamped with the host build's version and commit, as bin/ was built
  # (fetchmount components).
  stamp=(VERSION="$(/fetchmount/bin/fetchmount --version)"
    COMMIT="$(/fetchmount/bin/fetchmountd --build-info | sed -n 's/.*"commit":"\([0-9a-f]*\)".*/\1/p')")
  make -C /fetchmount install PREFIX=/usr "${stamp[@]}"
  if [ "$desktop" = plasma ]; then
    make -C /fetchmount install-dolphin PREFIX=/usr "${stamp[@]}"
    # The plugins' unit tests need KF6, which only the VM has.
    QT_QPA_PLATFORM=offscreen ctest --test-dir /fetchmount/desktop/dolphin/build --output-on-failure
  fi
  gtk-update-icon-cache -f -q /usr/share/icons/hicolor || true
  ;;
*)
  echo "FETCHMOUNT_INSTALL is make or rpm, not $install" >&2
  exit 1
  ;;
esac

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
