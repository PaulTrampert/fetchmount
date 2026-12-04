# fetchmount

fetchmount makes a folder on a remote store look like a local folder on Linux. Every file and folder shows up straight away, and a file's content is downloaded the first time a program reads it. From then on it stays on the device and syncs both ways. It works with OneDrive, Google Drive, Nextcloud, SFTP, SMB, WebDAV and the other services rclone supports, uses rclone's code as a library (the `rclone` program isn't needed), and comes with a tray app and status emblems for Dolphin, Files (Nautilus), Nemo and Caja.

> [!WARNING]
> **fetchmount is alpha software and can lose data.** Keep backups, and don't point it at the only copy of anything. Changes you make in the folder are sent to the remote, deletions included. What is known to be missing or incomplete is tracked in the [open issues](https://github.com/PaulTrampert/fetchmount/issues) and [milestones](https://github.com/PaulTrampert/fetchmount/milestones).

## How it works

Each synced folder is a **profile**: a folder on a **remote** (a service and an account on it) paired with a local folder. Each profile has its own daemon, `fetchmountd`, which runs as a systemd user service and serves the local folder through FUSE.

- **Listing is local.** The folder tree and file details are kept in a local database, so `ls`, file managers and searches by name never wait on the network.
- **Content is fetched on first access**, by any program: a file manager, an editor, `cat`. Files not downloaded yet are *cloud-only*. They show their real size but take no disk space.
- **Changes sync both ways.** Local changes are queued and uploaded. Remote changes come from the service's change feed where it has one, or by polling every 5 minutes.
- **Offline, downloaded files keep working.** Changes wait until the remote is back. Only opening a cloud-only file needs the network.
- **Conflicts keep both versions.** If a file changed on both sides, you get a notification and choose which to keep, or keep both.
- **Space can be freed or reserved.** *Free up space* makes downloaded files cloud-only again, and *Always keep on this device* (pinning) downloads them and keeps them.

## Install

There are no packages yet. To build and install from source you need:

- **To build:** Go (the version in `go.mod`) and `make`. For the Dolphin plugins, also CMake, a C++ compiler, extra-cmake-modules and the KF6 KIO, CoreAddons and I18n development files, plus Qt 6.
- **To run:** a systemd user session and FUSE 3 (`fusermount3`).
- **For the tray app and the app window:** Python 3 with PySide6 and dbus-python.
- **For status emblems and the context menu in a file manager:**
  - **Plasma:** the Dolphin plugins, installed with `install-dolphin` below.
  - **GNOME:** nautilus-python. The tray icon also needs the AppIndicator extension (`gnome-shell-extension-appindicator` on Fedora), which GNOME doesn't enable by default.
  - **Cinnamon and MATE:** nemo-python or python-caja.

On Fedora, for example:

```sh
# Everything
sudo dnf install golang make fuse3 python3-pyside6 python3-dbus
# Plasma: the Dolphin plugins
sudo dnf install cmake gcc-c++ extra-cmake-modules kf6-kio-devel kf6-kcoreaddons-devel kf6-ki18n-devel qt6-qtbase-devel
# GNOME
sudo dnf install nautilus-python gnome-shell-extension-appindicator
```

Then build and install:

```sh
make build
sudo make install PREFIX=/usr           # daemon, CLI, tray app, GTK file manager extensions, icons
sudo make install-dolphin PREFIX=/usr   # Plasma only
```

`PREFIX=/usr` is what the tests use. The default, `/usr/local`, works for everything except the Dolphin plugins, because Qt only looks for plugins under its own prefix. There is no uninstall target yet. Log out and back in afterwards so that the tray starts and the file managers load their extensions.

## Usage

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
fetchmount profile remove docs
```

Inside a profile's folder, or with only one profile, commands don't need the profile's name. `fetchmount --help` lists every command. [docs/remotes.md](docs/remotes.md) covers setting up each kind of service, where remotes are kept, and the `--json` output for scripts.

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
