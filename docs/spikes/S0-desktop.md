# S0 Desktop Spike — Report

Status: **done** · 2026-12-01 · branch `spike/s0-desktop`

The S0 spike (PLAN.md §14) checks the riskiest desktop-integration assumptions before M3/M4.
It was run in the §13.1 test VMs, with a throwaway `rclone mount` standing in for `fetchmountd`.

## TL;DR

| Question | GNOME 49 (Nautilus 49.6) | Plasma 6.7 (Dolphin 26.04, KF6 6.30) | Plan impact |
|---|---|---|---|
| Status badges on a FUSE mount | ✅ `nautilus-python` 4.1 emblems show in grid and list view; `invalidate_extension_info()` updates them live | ✅ `KOverlayIconPlugin` overlays show; `overlaysChanged` updates them live | §10.2: always ship our own emblem icons (see 2) |
| Standard emblem icon names | Adwaita has them | ❌ Breeze has **no** `emblem-default` or `emblem-synchronizing`, so those badges silently disappeared | **§10.2 changed** |
| Context-menu items from the extension | ✅ shown and fire with the selection | (not tested: service menus are a known quantity) | — |
| Launching `.desktop` link files from the mount | ❌ **never**: Nautilus, `gio open` and `xdg-open` open them in Text Editor, whatever the exec bit or `metadata::trusted`; not FUSE-specific | ✅ Dolphin and `xdg-open` launch `Type=Link` with no prompt (exec bit not needed); ❌ `gio open` opens KWrite | **§11.1 changed**: use MIME-typed link files |
| MIME-typed link files (`Title.gdoc` + own MIME type + handler) | ✅ Nautilus, `gio open`, `xdg-open` | ✅ Dolphin, `xdg-open`, `gio open`, `kioclient exec` | **adopted in §11.1** |
| Notification actions | ✅ `actions` capability; buttons and `default` action delivered (buttons only appear on hover/expand) | ✅ buttons shown right away; buttons and `default` action delivered | §10.3 notes |
| SNI tray | ❌ not available out of the box; ✅ works after enabling the AppIndicator extension (Fedora ships it, disabled). Left-click opens the menu, no `Activate` | ✅ native; menu and left-click `Activate` work | §10.3 notes |

## Setup

* `test/desktop/Vagrantfile`: two VirtualBox VMs from `bento/fedora-43`, each 4 vCPU / 6 GB, VMSVGA, headless:
  * `fedora-gnome`: Fedora 43 Workstation, GNOME Shell 49.10 Wayland, Nautilus 49.6, nautilus-python 4.1.0.
  * `plasma`: Fedora 43 + `@kde-desktop-environment`, Plasma 6.7.6 Wayland, Dolphin 26.04.3, KF6 6.30.
    *Deviation from §13.1:* KDE Neon/Arch were planned, but neither has a maintained VirtualBox Vagrant box today
    (`archlinux/archlinux` is gone from Vagrant Cloud). Fedora KDE gets the current Plasma just as quickly and reuses the same base box.
* Both log in automatically. Scenarios run over `vagrant ssh` using `insession` (it copies the session environment from the shell process).
  Input is sent with `ydotool`, and screenshots are taken on the host with `VBoxManage controlvm … screenshotpng` (`shot.sh`).
* Fixture (`spike/fixture.sh`): `~/remote` served by `rclone mount` at `~/Cloud` (files 0644) and `~/CloudExec` (files 0755),
  plus `~/LocalCtl`, a plain-directory copy used as the non-FUSE control. Badge state comes from `~/spike-status.json`.
* A fake default browser (`spike/urlspy.sh`, the default `x-scheme-handler/https`) records every URL it is asked to open,
  so "did the link launch?" is answered from a log file rather than by looking at a browser.

To re-run: `cd test/desktop && vagrant up`, then use the scripts in `test/desktop/spike/` (each states its purpose in its header).

## Findings

### 1. Status badges work on FUSE in both file managers

**Nautilus** (`spike/nautilus/fetchmount_spike.py`): `InfoProvider.update_file_info` → `add_emblem()` works on the FUSE mount.
Grid view shows the emblem as a small badge at the icon's top-right corner. List view shows it after the filename.
A custom SVG emblem installed in `~/.local/share/icons/hicolor/scalable/emblems/` renders like the stock ones.
Calling `invalidate_extension_info()` on a kept `NautilusFileInfo` re-runs `update_file_info` and repaints within about 1 s,
which confirms the `StatusChanged` → invalidate path from §10.2.

![Nautilus grid](s0/fedora-gnome-01-nautilus-cloud-docs.webp)
![Nautilus after live update](s0/fedora-gnome-02-nautilus-live-update.webp)
![Nautilus list view](s0/fedora-gnome-03-nautilus-list-view.webp)

The extension's `MenuProvider` items (*Make available offline*, *Free up space*) appear in the context menu and fire with the selection:

![Nautilus context menu](s0/fedora-gnome-04-nautilus-context-menu.webp)

**Dolphin** (`spike/dolphin/`, about 100 lines of C++): `getOverlays()` is called for every item on the FUSE mount (`fuse.rclone`).
Emitting `overlaysChanged(url, overlays)` from a `QFileSystemWatcher` callback repaints the items in place.
Overlays are drawn at the bottom-right corner of the icon.

![Dolphin overlays](s0/plasma-01-dolphin-cloud-docs.webp)
![Dolphin after live update](s0/plasma-02-dolphin-live-update.webp)

Notes:
* **Install path pitfall:** with `-DCMAKE_INSTALL_PREFIX=/usr` alone, ECM put the plugin in `/usr/lib64/plugins/kf6/overlayicon`, which Qt never searches.
  Use `find_package(Qt6)` **before** `include(KDEInstallDirs)` and set `KDE_INSTALL_USE_QT_SYS_PATHS=ON` (this gives `/usr/lib64/qt6/plugins/...` on Fedora).
  The AUR/deb/rpm packaging must do the same.
* Dolphin lists FUSE mounts under **Remote** in Places, with a network-drive icon. That's harmless, and arguably correct.

### 2. Standard emblem icon names are not portable across themes → ship our own

Breeze (the Plasma default) has `emblem-important`, `emblem-checked`, `emblem-success` and others, but **not** `emblem-default` or `emblem-synchronizing`.
Dolphin quietly showed no overlay for those states (`report.txt` and `uploading.txt` in the first Dolphin screenshot), and
Adwaita's copies are not picked up as a fallback. Our custom `emblem-fetchmount-*` SVGs in `hicolor` rendered in both desktops.
**Decision:** ship a full `emblem-fetchmount-*` set in `hicolor` for every badge state and use only those names (see the PLAN §10.2 update).
The tray icon has the same problem: `folder-cloud` is in Breeze but not in Adwaita, so GNOME showed a plain folder icon.

### 3. `.desktop` link files: do not use them for Google-native documents

Test matrix (`spike/gnome_link_matrix.sh`, `spike/plasma_links.sh`): select the file and press Enter in the file manager, then run the terminal openers.
The URL column records what reached the fake browser.

| Opener | FUSE 0644 | FUSE 0755 | FUSE + `metadata::trusted` (0644 / 0755) | plain dir (non-FUSE) |
|---|---|---|---|---|
| Nautilus 49 (Enter) | Text Editor | Text Editor | Text Editor / Text Editor | Text Editor (0644, and 0755 + trusted) |
| `gio open` (GNOME) | Text Editor | | | |
| `xdg-open` (GNOME) | Text Editor | | | |
| `gio launch` (GNOME) | error: only `Type=Application` is launchable | | | |
| Dolphin (Enter) | ✅ URL opened, no prompt | ✅ | n/a (gvfs metadata is GNOME-only) | ✅ (0644) |
| `xdg-open` / `kioclient exec` (Plasma) | ✅ | | | |
| `gio open` (Plasma) | KWrite | | | |

Current Nautilus doesn't launch `.desktop` files at all. Neither the exec bit nor gvfs trust changes that, and FUSE plays no part.
GLib's `gio open` doesn't handle `Type=Link` on either desktop, so any GTK app that opens the file would show its text.
Dolphin shows the **filename** (`Quarterly Plan.gdoc.desktop`), not `Name=`, for `.desktop` files outside the XDG application/desktop directories,
and Nautilus shows them as plain text documents. So the "file managers show `Name=`" claim in §11.1 is false for both.

![Nautilus opens the link in Text Editor](s0/fedora-gnome-05-nautilus-open-link-0644.webp)

**Alternative tested: MIME-typed link files** (`spike/link-mime/`): `Quarterly Plan.gdoc` / `Budget.gsheet`, same INI-style content (`URL=` line),
a shared-mime-info package giving `*.gdoc` → `application/x-fetchmount-gdoc` (with `generic-icon` set to `x-office-document`, and so on),
and a `NoDisplay` handler, `fetchmount-open-link.desktop`, which reads `URL=` and calls `xdg-open`. Results:

| Opener | GNOME | Plasma |
|---|---|---|
| File manager (Enter / double-click) | ✅ FUSE and local | ✅ |
| `xdg-open` | ✅ | ✅ |
| `gio open` | ✅ | ✅ |
| `kioclient exec` | — | ✅ |

The files also get proper document and spreadsheet icons and a clean name in both file managers
(below: the MIME-typed file next to the `.desktop` file, in each desktop):

![Nautilus: both link styles](s0/fedora-gnome-06-nautilus-link-styles.webp)
![Dolphin: both link styles](s0/plasma-12-dolphin-link-styles.webp)

This matches what Google's own client does on Windows (`.gdoc`/`.gsheet` plus a registered handler). **Adopted in PLAN §11.1.**
Cost: the package installs a MIME XML and a handler `.desktop` file, which it ships anyway. A link file copied to a machine without fetchmount is
a small text file whose `URL=` line still shows the link.

### 4. Notification actions (conflict alert, §9)

`spike/notify_probe.py` sends the conflict notification with actions `default`/*Show files*, *Keep mine*, *Keep theirs*, *Keep both*,
then records the `ActionInvoked` signals.

| | GNOME Shell 49 | Plasma 6.7 |
|---|---|---|
| Capabilities | `actions body body-markup icon-static persistence sound` | the same plus `body-hyperlinks body-images inline-reply x-kde-urls …` |
| Buttons visible | **only on hover**, or when expanded in the message list | always |
| Button click → `ActionInvoked` | ✅ `keep-both` | ✅ `keep-both` |
| Body click → `default` | ✅ | ✅ |

![GNOME banner](s0/fedora-gnome-07-notification-banner.webp)
![GNOME banner on hover](s0/fedora-gnome-08-notification-hover.webp)
![Plasma notification](s0/plasma-06-notification.webp)

Notes for M2/M3:
* On GNOME the conflict choices are hidden until the user hovers, so the body text and the `default` action (open the conflict view) have to carry the message.
* With `resident: true`, Plasma keeps the notification on screen after an action (without buttons). The daemon should call `CloseNotification` once it has handled an action.
* GNOME doesn't expire banners while the session is idle, and shows them **one at a time** in a queue. Other apps' banners (such as GNOME Software's) can sit in front of ours.
  That's fine for users, but test provisioning switches off update notifications.

### 5. SNI tray

`spike/tray_probe.py` uses PySide6 `QSystemTrayIcon`, the planned `fetchmount-tray` stack.

| | GNOME 49 (no extension) | GNOME 49 + AppIndicator ext | Plasma 6.7 |
|---|---|---|---|
| `org.kde.StatusNotifierWatcher` | absent | present, host registered | present |
| `QSystemTrayIcon.isSystemTrayAvailable()` | **false** | true | true |
| Icon shown | — | ✅ top bar | ✅ system tray |
| Menu item → `QAction.triggered` | — | ✅ (`clicked` dbusmenu event) | ✅ |
| Left-click → `activated(Trigger)` | — | ❌ opens the menu instead | ✅ |

![GNOME tray menu](s0/fedora-gnome-11-tray-menu.webp)
![Plasma tray menu](s0/plasma-10-tray-menu.webp)

Fedora packages `gnome-shell-extension-appindicator`, but it is not enabled by default; once enabled, it works without logging out.
Ubuntu enables it by default. So on GNOME: (a) every function must work through notifications, the CLI and the file manager alone, as §10.3 already says;
(b) every tray action must be in the menu, because left-click never reaches the app; (c) `fetchmount-tray` should check `isSystemTrayAvailable()`
and, if it's false, show a one-time notification suggesting the extension.

## Test-harness lessons (fed back into `test/desktop/`)

* The bento box's VirtualBox Guest Additions don't load on the Fedora 43 kernel, so **vboxsf is not available**. The Vagrantfile uses an rsync synced folder
  (`vagrant rsync <vm>` pushes changes), and provisioning removes the VBoxClient autostart, which otherwise posts a notification at every login.
* VirtualBox 7.2 ran fine on this host with `kvm_intel` loaded.
* **ydotool pointer:** `mousemove --absolute` only resets to (0,0). `click.sh` resets and then moves relatively, which needs flat acceleration:
  dconf `accel-profile='flat'` on GNOME, `spike/kde_flat_pointer.sh` (KWin InputDevice D-Bus) on Plasma.
  On GNOME, turn off hot corners (provisioning does this). Resetting to (0,0) also crosses the panel and **closes open panel menus**, so drive panel menus with the keyboard (`gnome_tray_keys.sh`).
* `pkill -f <pattern>` inside `vagrant ssh -c '…'` matches the remote shell's own command line and kills it. Keep such logic in script files.
* AT-SPI (§13.1) wasn't needed for these checks: the D-Bus signals and plugin logs give deterministic pass/fail, and screenshots cover the visual side.
  AT-SPI is still the plan for M3 regression scenarios (for example "context menu contains *Free up space*").

## Changes made to PLAN.md

* §10.2: ship our own `emblem-fetchmount-*` icons for every state; Nautilus 49 emblem support confirmed (caveat removed); Dolphin plugin install-path note.
* §10.3: GNOME tray behaviour (extension needed, left-click opens the menu, all actions in the menu, fallback hint); notification notes (hover-only buttons, close after action).
* §11.1: Google-native documents become MIME-typed link files (`<title>.gdoc` …) with a registered handler, not `.desktop` files.
* §13.1: VM base box and harness notes. §14: S0 marked done. §15.4/§15.5: resolved items updated.
