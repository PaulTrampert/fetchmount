# <img src="desktop/icons/fetchmount-hero-horizontal.svg" alt="fetchmount" height="64">

> [!WARNING]
> **fetchmount is alpha software and can lose data.** Keep backups, and don't point it at the only copy of anything. Changes you make in the folder are sent to the remote, deletions included. What is known to be missing or incomplete is tracked in the [open issues](https://github.com/PaulTrampert/fetchmount/issues) and [milestones](https://github.com/PaulTrampert/fetchmount/milestones).

[![CI](https://github.com/PaulTrampert/fetchmount/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/PaulTrampert/fetchmount/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/PaulTrampert/fetchmount)](https://github.com/PaulTrampert/fetchmount/releases/latest)

fetchmount is a virtual filesystem for remote storage on Linux, in the spirit of OneDrive's Files On-Demand and Dropbox's online-only files. Every file and folder on the remote shows up locally, but a file's content is downloaded only when something opens it, or when you choose to keep it on the device. Changes sync both ways. It's built on top of rclone's backend, so it works with OneDrive, Google Drive, Nextcloud, SFTP, SMB, WebDAV and any other remote rclone supports. File manager integration is provided for Dolphin, GNOME Files, Nemo, and Caja.

![In Dolphin: every file starts cloud-only; opening Welcome.txt downloads it, Download Now downloads the backup, Free Up Space makes Welcome.txt cloud-only again, and a file added on the remote shows up as cloud-only](docs/media/dolphin-on-demand.gif)

## Features

- **Local listing.** The folder tree and file details are kept in a local database, so `ls`, file managers and searches by name never wait on the network.
- **Download on open.** A file's content is downloaded when any program opens it: a file manager, an editor, `cat`. Until then the file is *cloud-only*: it shows its real size but takes no disk space.
- **Two-way sync.** Local changes are queued and uploaded. Remote changes come from the service's change feed where it has one, or by polling every 5 minutes.
- **Works offline.** Downloaded files keep working, and changes wait until the remote is back. Only opening a cloud-only file needs the network.
- **Conflict handling.** If a file changed on both sides, you get a notification and choose which version to keep, or keep both.
- **Free up space, or pin.** *Free Up Space* makes downloaded files cloud-only again, and *Pin* downloads files and keeps them on this device.
- **File manager integration.** Emblems show whether each file is cloud-only, downloaded, syncing or in conflict, and the context menu downloads files, frees up space and resolves conflicts.
- **Tray app.** It shows whether everything is in sync, pauses and resumes syncing, and adds and manages folders without a terminal.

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

x86_64 only. The packages aren't signed yet, hence `SigLevel = Optional TrustAll`.

1. Add the repository to `/etc/pacman.conf`:
   ```ini
   [fetchmount]
   SigLevel = Optional TrustAll
   Server = https://github.com/PaulTrampert/fetchmount/releases/latest/download
   ```
   To stay on an older release, use `releases/download/v<version>` instead of `releases/latest/download`.
2. Install the packages for your desktop, for example on Plasma:
   ```sh
   sudo pacman -Sy fetchmount fetchmount-tray fetchmount-dolphin
   ```

### Debian and Ubuntu

Debian 13, Ubuntu 26.04 and Ubuntu 26.10, amd64. Older releases lack PySide6 and KF6.

1. From the [latest release](https://github.com/PaulTrampert/fetchmount/releases/latest), download the packages for your desktop that end in your release: `+deb13`, `+ubuntu26.04` or `+ubuntu26.10`.
2. Install them from the download folder, for example on Plasma:
   ```sh
   sudo apt install ./fetchmount_*.deb ./fetchmount-tray_*.deb ./fetchmount-dolphin_*.deb
   ```
3. To update, repeat with the next release. There is no apt repository yet.

### Fedora

Fedora 43, x86_64. The packages aren't signed yet.

1. From the [latest release](https://github.com/PaulTrampert/fetchmount/releases/latest), download the rpms for your desktop into an empty folder.
2. Install them from that folder:
   ```sh
   # Plasma
   sudo dnf install ./fetchmount-0*.rpm ./fetchmount-tray-*.rpm ./fetchmount-dolphin-*.rpm
   # GNOME
   sudo dnf install ./fetchmount-0*.rpm ./fetchmount-tray-*.rpm ./fetchmount-nautilus-*.rpm
   ```
3. On GNOME, enable the AppIndicator extension (dnf installs it) in the Extensions app.
4. To update, repeat with the next release. There is no dnf repository yet. `sudo dnf remove 'fetchmount*'` uninstalls, keeping your settings and downloaded files.

### From source

| Dependency | Version | Needed for |
|---|---|---|
| Go | 1.27.4 or newer (`go.mod`) | `build` |
| make | any | `build` |
| systemd, with a user session | any | `install-cli` |
| FUSE 3 (`fusermount3`) | 3 | `install-cli` |
| Python | 3 | `install-tray`, `install-nautilus`, `install-nemo`, `install-caja` |
| PySide6 | 6 | `install-tray` |
| Qt 6 SVG plugins | 6 | `install-tray`, which draws its icons and the About window with them |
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

"Any" means no minimum is known. Tested on Fedora 43.

1. Install the dependencies with `scripts/install-deps.sh`, naming the targets you will run. It works on Fedora, Arch, Debian and Ubuntu, shows what it will install and asks before running the package manager with `sudo`. If the Go on your `PATH` is older than `go.mod`'s, it installs the distribution's Go when that is new enough, and otherwise Go's own release into `/usr/local/go`. The packages for each target are listed in [scripts/deps.txt](scripts/deps.txt).
   ```sh
   # Plasma
   scripts/install-deps.sh build install-cli install-tray install-dolphin
   # GNOME (install-tray-gnome is the AppIndicator extension)
   scripts/install-deps.sh build install-cli install-tray install-tray-gnome install-nautilus
   ```
2. Build and install:
   ```sh
   make build
   sudo make install PREFIX=/usr           # daemon, CLI, tray app, GTK file manager extensions, icons
   sudo make install-dolphin PREFIX=/usr   # Plasma only
   ```
   `install` is `install-cli`, `install-tray`, `install-nautilus`, `install-nemo` and `install-caja`, the parts the packages are split into: run only the ones you want. The default `PREFIX`, `/usr/local`, hasn't been tested.
3. Log out and back in, so that the tray starts and the file managers load their extensions.

To uninstall:

1. Remove each profile with `fetchmount profile remove <profile>` (`fetchmount profile list` names them). Downloaded files stay in the local folder.
2. Run the uninstall targets with the `PREFIX` you installed with:
   ```sh
   sudo make uninstall PREFIX=/usr
   sudo make uninstall-dolphin             # Plasma only
   ```
   `uninstall-dolphin` needs `desktop/dolphin/build/install_manifest.txt`. If `make clean` deleted it, run `make install-dolphin` again first.

Settings (`~/.config/fetchmount`), state (`~/.local/state/fetchmount`) and the local folders are left in place.

## Usage

Each synced folder is a **profile**: a folder on a **remote** (a service and an account on it) paired with a local folder. Each profile has its own daemon, `fetchmountd`, which runs as a systemd user service and serves the local folder through FUSE.

### From the app

1. Open *fetchmount* from the app launcher, or *Open fetchmount…* from the tray icon's menu. A left click on the tray icon opens it too.

   ![The app launcher with fetchmount found by searching](docs/media/usage-launcher.png)
   ![The tray icon's menu, with Open fetchmount… at the top](docs/media/usage-tray-menu.png)
2. Click *Add Folder…*.

   ![The fetchmount window, with Add Folder… at the top right](docs/media/usage-window.png)
3. Choose where your files are, and click *Next*. The app sets up OneDrive, Google Drive, Nextcloud, ownCloud, WebDAV, SFTP, SMB and FTP; use the terminal for other services.

   ![Add a Synced Folder: the list of services](docs/media/usage-add-service.png)
4. Sign in. Depending on the service, that means a server and a user name, or signing in through your browser.
5. Choose the folder on the remote to sync, and click *Next*.

   ![Add a Synced Folder: the folders on the remote](docs/media/usage-add-remote-folder.png)
6. Name the folder on this computer, and click *Add Folder*. It must be new or empty.

   ![Add a Synced Folder: the name and the local folder](docs/media/usage-add-local-folder.png)
7. Open the folder in your file manager. Emblems show each file's state, and the context menu has *Download Now*, *Pin* (download it and keep it on this device; *Unpin* undoes it), *Free Up Space*, *View Online* (on OneDrive, Google Drive, Dropbox, Box and pCloud) and, for a file in conflict, *Resolve Conflict*.

   ![Dolphin's context menu on a cloud-only file, with Download Now and Pin](docs/media/usage-context-menu.png)

The app's window lists each folder with its state and any problem, with the action that fixes it. *Open Folder* opens it in your file manager, and *View Online*, on services that have it, opens it on the service's website. Each folder's menu syncs it now, pauses it, starts or stops it, edits its connection or removes it.

*What's Using Space…*, next to a folder's space on this device, shows the folder as a tree: each file and folder with its full size, the space it takes on this device, whether it is downloaded and pinned, how much *Free Up Space* would release, and when it was last used. Unlike general disk-usage tools, it counts only what is downloaded. Its context menu has *Pin* (or *Unpin*) and *Free Up Space*.

![What's Using Space: the folder tree, largest on this device first](docs/media/usage-space.png)

### From the terminal

1. Set up a remote. [docs/remotes.md](docs/remotes.md) covers each kind of service.
   ```sh
   fetchmount remote add od onedrive    # opens a browser to sign in
   fetchmount remote add nas sftp host=nas.lan user=me key_file=~/.ssh/id_ed25519
   ```
2. Add a profile. This checks the remote and mounts the folder, now and at every login.
   ```sh
   fetchmount init docs --local ~/Cloud/Docs --remote od:Documents
   ```
3. Check on it with `fetchmount info`: connected, syncing, pending changes, problems.

Other commands. Inside a profile's folder, or with only one profile, they don't need the profile's name. `fetchmount --help` lists them all.

```sh
fetchmount status FILE…       # the sync state of files
fetchmount pin PATH…          # download, and keep on this device; undo with `fetchmount unpin`
fetchmount free PATH…         # free up space
fetchmount usage [PATH]       # what takes space on this device, by folder: downloaded, pinned, freeable
fetchmount conflicts          # list conflicts; settle one with `fetchmount resolve`
fetchmount stop | start       # stop or start the daemon, now and at login
fetchmount profile remove docs
fetchmount components         # installed components and their versions, for bug reports
fetchmount diagnostics        # a report to paste into a bug report: versions and recent logs, no secrets
fetchmount --info             # about fetchmount: versions, licence, directories and profiles, beside its icon
fetchmount about              # the same details as plain text, with bug and remotes links (--licenses: the license texts)
```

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
scripts/install-deps.sh   # what the commands below need, from your distribution's packages; once
make build      # bin/fetchmountd and bin/fetchmount
make vet
make test       # Go unit tests: no FUSE mounts, no network
make test-tray  # the tray app, offscreen, on a private session bus
make test-fm    # the Nautilus, Nemo and Caja extensions' shared core
make e2e        # the daemon end to end, in VMs (Vagrant and VirtualBox)
```

`scripts/install-deps.sh e2e` installs what the VM tests need on the host, as far as the distribution packages it, and says what to install by hand. The FUSE tests and the desktop scenarios run only in VMs: see [test/e2e/README.md](test/e2e/README.md) and `test/desktop/`. [PLAN.md](PLAN.md) describes the architecture and the reasons behind it. [AGENTS.md](AGENTS.md) has the working notes for contributors, including the conventions and how to spot a hung test run. The work is planned in GitHub issues and milestones.

## Licence

fetchmount is released under the [MIT License](LICENSE). Its dependencies have their own licences. rclone and most Go modules are MIT, BSD or Apache-2.0, and one module rclone's SMB backend uses is LGPL-3.0.
