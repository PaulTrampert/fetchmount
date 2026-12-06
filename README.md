# <img src="desktop/icons/fetchmount-hero-horizontal.svg" alt="fetchmount" height="64">

> [!WARNING]
> **fetchmount is alpha software and can lose data.** Keep backups, and don't point it at the only copy of anything. Changes you make in the folder are sent to the remote, deletions included. What is known to be missing or incomplete is tracked in the [open issues](https://github.com/PaulTrampert/fetchmount/issues) and [milestones](https://github.com/PaulTrampert/fetchmount/milestones).

[![CI](https://github.com/PaulTrampert/fetchmount/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/PaulTrampert/fetchmount/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/PaulTrampert/fetchmount)](https://github.com/PaulTrampert/fetchmount/releases/latest)

fetchmount is a virtual filesystem for remote storage on Linux, in the spirit of OneDrive's Files On-Demand and Dropbox's online-only files. Every file and folder on the remote shows up locally, but a file's content is downloaded only when something opens it, or when you choose to keep it on the device. Changes sync both ways. It uses rclone's code (the `rclone` program isn't needed), so it works with OneDrive, Google Drive, Nextcloud, SFTP, SMB, WebDAV and any other remote rclone supports. File manager integration is provided for Dolphin, GNOME Files, Nemo, and Caja.

![In Dolphin: every file starts cloud-only; opening Welcome.txt downloads it, Download Now downloads the backup, Free Up Space makes Welcome.txt cloud-only again, and a file added on the remote shows up as cloud-only](docs/media/dolphin-on-demand.gif)

## Features

- **Every file shows up straight away.** The folder tree and file details are kept in a local database, so `ls`, file managers and searches by name never wait on the network.
- **Content is downloaded when it's opened**, by any program: a file manager, an editor, `cat`. Until then a file is *cloud-only*: it shows its real size but takes no disk space.
- **Changes sync both ways.** Local changes are queued and uploaded. Remote changes come from the service's change feed where it has one, or by polling every 5 minutes.
- **Downloaded files work offline.** Changes wait until the remote is back. Only opening a cloud-only file needs the network.
- **Conflicts keep both versions.** If a file changed on both sides, you get a notification and choose which to keep, or keep both.
- **Free up space, or keep files on the device.** *Free Up Space* makes downloaded files cloud-only again, and *Always Keep on This Device* downloads them and keeps them.
- **Status in the file manager.** Emblems show whether each file is cloud-only, downloaded, syncing or in conflict, and the context menu downloads files, frees up space and resolves conflicts.
- **A tray app** shows whether everything is in sync, pauses and resumes syncing, and adds and manages folders without a terminal.

## Install

### Which packages

The packages are split by what they depend on, not by desktop. Install `fetchmount` and the packages for the desktop and file manager you use:

| Package | Contents | Install it for |
|---|---|---|
| `fetchmount` | the daemon, the CLI, the systemd user unit, icons | always; on its own for a headless machine |
| `fetchmount-tray` | the tray icon and the app | any desktop |
| `fetchmount-dolphin` | emblems and menu actions in Dolphin, each folder in the Places panel | Plasma |
| `fetchmount-nautilus` | emblems and menu actions in Files | GNOME |
| `fetchmount-nemo` | emblems and menu actions in Nemo | Cinnamon |
| `fetchmount-caja` | emblems and menu actions in Caja | MATE |

The Nautilus, Nemo and Caja packages bring in the tray. The Dolphin one doesn't, so install `fetchmount-tray` with it. On GNOME, the tray icon also needs the AppIndicator extension (`gnome-shell-extension-appindicator`), enabled. Log out and back in after installing, so that the tray starts and the file manager loads its extension.

### Arch Linux

The releases carry a pacman repository, for x86_64 only so far. Add it to `/etc/pacman.conf`:

```ini
[fetchmount]
SigLevel = Optional TrustAll
Server = https://github.com/PaulTrampert/fetchmount/releases/latest/download
```

The packages and the repository aren't signed yet, which is what `SigLevel = Optional TrustAll` allows: pacman trusts whatever the server sends. Then install, for example on Plasma:

```sh
sudo pacman -Sy fetchmount fetchmount-tray fetchmount-dolphin
```

The repository always points at the newest release. To stay on an older one, use `Server = https://github.com/PaulTrampert/fetchmount/releases/download/v<version>` instead.

### Debian and Ubuntu

Each [release](https://github.com/PaulTrampert/fetchmount/releases) has deb packages for Debian 13, Ubuntu 26.04 and Ubuntu 26.10, the oldest releases that ship both PySide6 (for the tray) and KF6 (for the Dolphin plugins). Debian 12 and Ubuntu 24.04 have neither and get no packages. The packages are the ones in the table above. Each version ends with the release it was built for (`+deb13`, `+ubuntu26.04` or `+ubuntu26.10`), so download the ones for your release, and install them with apt from the folder you downloaded them to. apt also installs what they depend on. For example, on Plasma:

```sh
sudo apt install ./fetchmount_*.deb ./fetchmount-tray_*.deb ./fetchmount-dolphin_*.deb
```

On Debian and Ubuntu, `fetchmount-dolphin` recommends `fetchmount-tray`, so apt installs the tray with it unless recommends are turned off. There is no apt repository yet, so updates are installed the same way.

### Fedora

Each [release](https://github.com/PaulTrampert/fetchmount/releases) has rpms for Fedora 43 (x86_64), named as in [Which packages](#which-packages). Download the ones for your desktop into an empty folder and install them with dnf, which pulls in what they depend on:

```sh
# Plasma
sudo dnf install ./fetchmount-0*.rpm ./fetchmount-tray-*.rpm ./fetchmount-dolphin-*.rpm
# GNOME
sudo dnf install ./fetchmount-0*.rpm ./fetchmount-tray-*.rpm ./fetchmount-nautilus-*.rpm
```

On Fedora, `fetchmount` and `fetchmount-dolphin` recommend the tray, and on GNOME dnf also installs the AppIndicator extension; enable it in the Extensions app. The packages aren't signed, and there is no dnf repository yet, so updates are installed the same way. `sudo dnf remove 'fetchmount*'` removes them again, and leaves your settings in `~/.config/fetchmount` and the downloaded files in your folders.

### From source

| Dependency | Version | Needed for |
|---|---|---|
| Go | 1.27.4 or newer (`go.mod`) | `build` |
| make | any | `build` |
| systemd, with a user session | any | `install-cli` |
| FUSE 3 (`fusermount3`) | 3 | `install-cli` |
| Python | 3 | `install-tray`, `install-nautilus`, `install-nemo`, `install-caja` |
| PySide6 | 6 | `install-tray` |
| dbus-python | any | `install-tray` |
| AppIndicator extension (GNOME only) | any | `install-tray` on GNOME, which shows no tray icons without it and doesn't enable it by default |
| PyGObject | any | `install-nautilus`, `install-nemo`, `install-caja` |
| nautilus-python | 4 (Nautilus 43 or newer) | `install-nautilus` |
| nemo-python | any | `install-nemo` |
| python-caja | any | `install-caja` |
| CMake | 3.20 or newer | `install-dolphin` |
| C++ compiler | any | `install-dolphin` |
| extra-cmake-modules | 6 | `install-dolphin` |
| Qt 6: Core, DBus, Widgets | 6 | `install-dolphin` |
| KF6: KIO, Bookmarks, CoreAddons, I18n | 6 | `install-dolphin` |

`build` is `make build`. `make install` installs the CLI, the tray and the Nautilus, Nemo and Caja extensions (each extension only does something if its file manager is installed), and `make install-dolphin` installs the Dolphin plugins. `make install` is the sum of `install-cli`, `install-tray`, `install-nautilus`, `install-nemo` and `install-caja`, the parts the packages are split into, if you want only some of them. "Any" means no minimum is known. Everything has been tested on Fedora 43.

On Fedora, for example:

```sh
# Everything
sudo dnf install golang make fuse3 python3-pyside6 python3-dbus
# Plasma: the Dolphin plugins
sudo dnf install cmake gcc-c++ extra-cmake-modules kf6-kio-devel kf6-kcoreaddons-devel kf6-ki18n-devel qt6-qtbase-devel
# GNOME
sudo dnf install nautilus-python python3-gobject gnome-shell-extension-appindicator
```

Then build and install:

```sh
make build
sudo make install PREFIX=/usr           # daemon, CLI, tray app, GTK file manager extensions, icons
sudo make install-dolphin PREFIX=/usr   # Plasma only
```

`PREFIX=/usr` is what the test VMs use. The default, `/usr/local`, hasn't been tested. Log out and back in afterwards so that the tray starts and the file managers load their extensions.

To uninstall, first remove each profile with `fetchmount profile remove <profile>` (`fetchmount profile list` names them), which stops its daemon, disables its unit and deletes its database, and keeps the downloaded files in the local folder. Then run the uninstall targets with the `PREFIX` you installed with:

```sh
sudo make uninstall PREFIX=/usr
sudo make uninstall-dolphin             # Plasma only
```

`uninstall` is the sum of `uninstall-cli`, `uninstall-tray`, `uninstall-nautilus`, `uninstall-nemo` and `uninstall-caja`. `uninstall-dolphin` removes the files listed in `desktop/dolphin/build/install_manifest.txt`, which `make install-dolphin` writes and `make clean` deletes; if it's gone, run `make install-dolphin` again first. The uninstall targets leave `~/.config/fetchmount`, `~/.local/state/fetchmount` and the local folders in place.

## Usage

Each synced folder is a **profile**: a folder on a **remote** (a service and an account on it) paired with a local folder. Each profile has its own daemon, `fetchmountd`, which runs as a systemd user service and serves the local folder through FUSE.

### From the app

Open *fetchmount* from the app launcher, or from the tray icon's menu (*Open fetchmount…*). *Add Folder…* walks through choosing a service, signing in, choosing the remote folder and choosing the local one, then mounts it. The window lists each folder with its state and any problem, along with the action that fixes it. Each folder's menu syncs it now, pauses it, starts or stops it, edits its connection or removes it.

The app sets up OneDrive, Google Drive, Nextcloud, ownCloud, WebDAV, SFTP, SMB and FTP. Use the CLI for other services.

In the file manager, emblems show each file's state: cloud-only, downloaded, always kept, syncing, waiting to upload, conflict, error, or never synced. The context menu has *Always Keep on This Device*, *Free Up Space*, *Download Now* and, for a file in conflict, *Resolve Conflict*.

### From the terminal

```sh
# Set up a remote: an SFTP server with a key, or OneDrive (opens a browser to sign in).
fetchmount remote add nas sftp host=nas.lan user=me key_file=~/.ssh/id_ed25519
fetchmount remote add od onedrive

# Add a profile: checks the remote, starts the daemon and mounts the folder, now and at every login.
fetchmount init docs --local ~/Cloud/Docs --remote od:Documents

fetchmount info               # the profile's state: connected, syncing, pending changes, problems
fetchmount status FILE…       # the sync state of files
fetchmount pin PATH…          # always keep on this device
fetchmount free PATH…         # free up space
fetchmount conflicts          # list conflicts; settle one with `fetchmount resolve`
fetchmount stop | start       # stop or start the daemon, now and at login
fetchmount components         # installed components and their versions, for bug reports
fetchmount diagnostics        # a report to paste into a bug report: versions and recent logs, no secrets
fetchmount --info              # about fetchmount: versions, licence, directories and profiles, beside its icon
fetchmount about              # the same details as plain text, with bug and remotes links (--licenses: the license texts)
fetchmount profile remove docs
```

Inside a profile's folder, or with only one profile, commands don't need the profile's name. `fetchmount --help` lists every command. [docs/remotes.md](docs/remotes.md) covers setting up each kind of service, where remotes are kept, and the `--json` output for scripts.

## Versioning

Versions are `MAJOR.MINOR.PATCH`, and the number says how far along fetchmount is:

| Phase | Versions | What it means |
|---|---|---|
| Alpha | `0.0.x`, from `0.0.1` | It can lose data, and anything can change between releases, including the configuration and the database. Every release only increases the last number. |
| Beta | `0.1.0` and up | The features are in and it is being hardened. A release that breaks something (configuration, the CLI, the D-Bus API) increases the middle number. |
| Stable | `1.0.0` and up | Semantic versioning: breaking changes increase the first number, new features the middle one, fixes the last. |

Releases are tagged `v<version>` and published on the [releases page](https://github.com/PaulTrampert/fetchmount/releases), with the tarballs and packages. None is marked as a pre-release, alpha and beta included: the version number says what phase it is from, and the pacman repository is served from the latest release.

For contributors: the version is worked out from the titles of the PRs merged since the last release, each of which starts with its change level. Several merges between releases still make one step.

- During the alpha, every PR title starts with `(PATCH)`, and the PR title check accepts nothing else.
- The PR that starts the beta is titled `(MINOR)`. Before it, a `(PATCH)` PR adds `(MINOR)` to `.github/pr-title-checker-config.json`, because the check reads its settings from `main`. In beta, PRs that break something are `(MINOR)` and everything else `(PATCH)`.
- The PR that starts the stable series is titled `(MAJOR)`, after a PR that adds `(MAJOR)` to the settings. From then on, `(MAJOR)`, `(MINOR)` and `(PATCH)` follow semantic versioning.

Merging to `main` builds and packages with the next version, as workflow artifacts, but never tags or releases. A maintainer releases by running the *Release* workflow on `main` after running the VM tests against it. The checklist is at the top of [.github/workflows/release.yml](.github/workflows/release.yml).

## Building and testing

```sh
make build      # bin/fetchmountd and bin/fetchmount
make vet
make test       # Go unit tests: no FUSE mounts, no network
make test-tray  # the tray app, offscreen, on a private session bus
make test-fm    # the Nautilus, Nemo and Caja extensions' shared core
make e2e        # the daemon end to end, in VMs (Vagrant and VirtualBox)
```

The FUSE tests and the desktop scenarios run only in VMs: see [test/e2e/README.md](test/e2e/README.md) and `test/desktop/`. [PLAN.md](PLAN.md) describes the architecture and the reasons behind it. [AGENTS.md](AGENTS.md) has the working notes for contributors, including the conventions and how to spot a hung test run. The work is planned in GitHub issues and milestones.

## Licence

fetchmount is released under the [MIT License](LICENSE). Its dependencies have their own licences. rclone and most Go modules are MIT, BSD or Apache-2.0, and one module rclone's SMB backend uses is LGPL-3.0.
