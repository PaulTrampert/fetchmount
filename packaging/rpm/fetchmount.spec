# fetchmount's rpms (#28), split the way `make install` is (#26). Built by
# `make rpm`, in place from the checkout (packaging/rpm/build.sh), which
# passes fm_version and fm_build_version. There is no source tarball: the build downloads the Go
# modules, and Fedora's Go packaging rules (unbundled modules) aren't a
# target (PLAN.md M8). Go itself isn't a BuildRequires either: go.mod asks
# for a newer one than Fedora ships, so the `go` on PATH is used.

# The Go binaries are stripped (make build), so a debuginfo package would
# have only the Dolphin plugins and fetchmount-places. None is built, and they
# are stripped below.
%global debug_package %{nil}

Name:           fetchmount
Version:        %{fm_version}
Release:        1%{?dist}
Summary:        On-demand sync of rclone remotes into a local folder
# fetchmount is MIT. The binaries link in rclone and other Go modules:
# README.md, "Licence" (checked against the modules linked in, 2026-12-04).
License:        MIT AND BSD-2-Clause AND BSD-3-Clause AND Apache-2.0 AND ISC AND MPL-2.0 AND LGPL-3.0-only AND CC0-1.0
URL:            https://github.com/PaulTrampert/fetchmount

BuildRequires:  make
BuildRequires:  systemd-rpm-macros
BuildRequires:  cmake
BuildRequires:  gcc-c++
BuildRequires:  extra-cmake-modules
BuildRequires:  qt6-qtbase-devel
BuildRequires:  kf6-kio-devel
BuildRequires:  kf6-kbookmarks-devel
BuildRequires:  kf6-kcoreaddons-devel
BuildRequires:  kf6-ki18n-devel

Requires:       fuse3
Requires:       systemd
Requires:       hicolor-icon-theme
Requires:       shared-mime-info
Recommends:     fetchmount-tray = %{version}-%{release}
# `fetchmount open-link` opens Google Docs links in the browser with it.
Recommends:     xdg-utils

%description
fetchmount makes a folder on a remote store look like a local folder. Every
file shows up at once, and its content is downloaded the first time a program
reads it, then kept and synced both ways. It works with the services rclone
supports. This package has the daemon (fetchmountd, a systemd user service
serving the folder through FUSE) and the fetchmount command.

%package tray
Summary:        Tray app and window for fetchmount
License:        MIT
BuildArch:      noarch
Requires:       fetchmount = %{version}-%{release}
Requires:       python3
Requires:       python3-pyside6
Requires:       python3-dbus
# Qt's SVG plugins draw the icons and the About window's hero. Fedora's
# PySide6 brings them today; Arch's and Debian's don't (#148).
Requires:       qt6-qtsvg
# GNOME shows no tray icons without it.
Recommends:     (gnome-shell-extension-appindicator if gnome-shell)

%description tray
The fetchmount tray icon, with each folder's sync status, conflicts and
activity, and the app window that adds, edits and removes synced folders.

%package dolphin
Summary:        Dolphin badges and menu actions for fetchmount
License:        MIT
Requires:       fetchmount%{?_isa} = %{version}-%{release}
# The plugins talk only to the daemon, over D-Bus, so the tray isn't
# required; a Plasma install still gets it by default.
Recommends:     fetchmount-tray = %{version}-%{release}
Supplements:    (fetchmount and dolphin)

%description dolphin
KIO plugins that show fetchmount's sync status as badges in Dolphin and add
its actions (always keep on this device, free up space, download now, resolve
conflict) to the context menu, and fetchmount-places, which adds each folder to
the Places panel with its icon.

%package nautilus
Summary:        GNOME Files badges and menu actions for fetchmount
License:        MIT
BuildArch:      noarch
Requires:       fetchmount-tray = %{version}-%{release}
Requires:       nautilus-python
Requires:       python3-gobject
Supplements:    (fetchmount-tray and nautilus)

%description nautilus
A nautilus-python extension that shows fetchmount's sync status as emblems in
GNOME Files (Nautilus) and adds its actions to the context menu.

%package nemo
Summary:        Nemo badges and menu actions for fetchmount
License:        MIT
BuildArch:      noarch
Requires:       fetchmount-tray = %{version}-%{release}
Requires:       nemo-python
Requires:       python3-gobject
Supplements:    (fetchmount-tray and nemo)

%description nemo
A nemo-python extension that shows fetchmount's sync status as emblems in
Nemo and adds its actions to the context menu.

%package caja
Summary:        Caja badges and menu actions for fetchmount
License:        MIT
BuildArch:      noarch
Requires:       fetchmount-tray = %{version}-%{release}
Requires:       python3-caja
Requires:       python3-gobject
Supplements:    (fetchmount-tray and caja)

%description caja
A python-caja extension that shows fetchmount's sync status as emblems in Caja
and adds its actions to the context menu.

%prep
# Built in place: nothing to unpack.

%build
# -B gobuildid: rpm wants a GNU build ID in every binary. make adds the
# version flag to it. fm_build_version is the VERSION make rpm was given
# (fm_version is its rpm form), so `fetchmount --version` says the same as
# the other packages.
make build GO_LDFLAGS='-s -w -B gobuildid' VERSION='%{fm_build_version}'

%install
%set_build_flags
# The same VERSION here: the tray, the extensions and the Dolphin plugins
# are stamped with it as they are installed (fetchmount components).
make install-cli install-tray install-nautilus install-nemo install-caja install-dolphin \
  PREFIX=%{_prefix} SYSCONFDIR=%{_sysconfdir} DESTDIR=%{buildroot} VERSION='%{fm_build_version}'
strip --strip-unneeded %{buildroot}%{_libdir}/qt6/plugins/kf6/*/fetchmount*.so %{buildroot}%{_bindir}/fetchmount-places

%files
%license LICENSE
%doc README.md
%{_bindir}/fetchmountd
%{_bindir}/fetchmount
%{_userunitdir}/fetchmountd@.service
%{_datadir}/icons/hicolor/scalable/apps/*.svg
%{_datadir}/icons/hicolor/scalable/emblems/*.svg
%{_datadir}/icons/hicolor/scalable/status/*.svg
%{_datadir}/mime/packages/fetchmount-links.xml
%{_datadir}/applications/fetchmount-open-link.desktop

%files tray
%license LICENSE
%{_bindir}/fetchmount-tray
%dir %{_datadir}/fetchmount
%{_datadir}/fetchmount/tray/
%{_datadir}/fetchmount/fm/
%{_datadir}/applications/org.fetchmount.Tray.desktop
%config(noreplace) %{_sysconfdir}/xdg/autostart/org.fetchmount.Tray.desktop
%{_datadir}/dbus-1/services/org.fetchmount.Tray.service

%files dolphin
%license LICENSE
%{_libdir}/qt6/plugins/kf6/overlayicon/fetchmountoverlay.so
%{_libdir}/qt6/plugins/kf6/kfileitemaction/fetchmountactions.so
%{_bindir}/fetchmount-places

%files nautilus
%license LICENSE
%{_datadir}/nautilus-python/extensions/fetchmount.py

%files nemo
%license LICENSE
%{_datadir}/nemo-python/extensions/fetchmount.py

%files caja
%license LICENSE
%{_datadir}/caja-python/extensions/fetchmount.py

%changelog
* Fri Dec 04 2026 Paul Trampert <5550942+PaulTrampert@users.noreply.github.com>
- First packaged. Changes are listed in each GitHub release's notes.
