"""fetchmount in GTK file managers: Nautilus (GNOME Files), Nemo and Caja
(PLAN.md §10.2).

This is the shared core. Each file manager loads a small wrapper from its
python-extension directory (nautilus/, nemo/, caja/) that subclasses its
InfoProvider and MenuProvider and passes everything here.

- Badges: update_file_info reads the user.fetchmount.status xattr, which the
  daemon serves from its DB without touching the network, and adds our
  emblem-fetchmount-* emblem. The mount root instead gets the profile's
  state, from user.fetchmount.profile, as an emblem-fetchmount-folder-*
  emblem. The daemon's StatusChanged signal, from every profile's daemon
  at once, repaints the files the file manager has asked about
  (invalidate_extension_info); it names the root when the profile's state
  changes.
- Context menu: Download Now, Always Keep on This Device (pin; GTK menu
  items can't show a check mark, so a pinned selection gets "✓ " in front
  of the label), Free Up Space, View Online (one item, on a service with a
  web view: user.fetchmount.view-online), and on a file in conflict the
  conflict's choices. A pinned folder shows the pinned emblem (its status is "dir").
- Folder icon: the mount root gets an icon from the user's theme (a
  branded or cloud folder), through GVfs metadata
  (metadata::custom-icon-name). The daemon lists the names to try in the
  root's user.fetchmount.folder-icons xattr; the first one the file
  manager's own icon theme has wins, so it follows theme changes. An icon
  the user set is never replaced: metadata::fetchmount-icon records the
  name we set, and the icon is changed only while it is empty or still
  ours. GVfs keeps the metadata by path, so the icon stays while the
  daemon is stopped. The file manager keeps the folder's info, metadata
  included, until a file monitor event for it, which setting metadata
  doesn't raise; after a change, the daemon's FolderMetadataChanged
  raises one, so the new icon is shown at once (#84). The file manager
  doesn't ask about the root again when the icon theme changes, so a
  theme change does that for every root it showed.

Entries that come or go on the remote need nothing here: the daemon makes
the kernel raise inotify events for them, which the file manager watches.

FETCHMOUNT_FM_LOG=<file> logs what the extension does (the desktop test
scenarios assert on it).
"""

import os
import time

from gi.repository import Gio, GLib

IFACE = "org.fetchmount.Daemon"
OBJECT_PATH = "/org/fetchmount/Daemon"
STATUS_XATTR = "user.fetchmount.status"
PINNED_XATTR = "user.fetchmount.pinned"
VIEW_ONLINE_XATTR = "user.fetchmount.view-online"
PROFILE_XATTR = "user.fetchmount.profile"
FOLDER_ICONS_XATTR = "user.fetchmount.folder-icons"
ICON_KEY = "metadata::custom-icon-name"
OURS_KEY = "metadata::fetchmount-icon"

# Statuses that have a badge; "dir" has none (unless it is pinned).
SHOWN = ("cloud-only", "local", "pinned", "pending-upload", "syncing", "conflict", "error", "local-only", "online")
# The profile's states, on the mount root (the daemon's Profile* constants).
FOLDER_SHOWN = ("attention", "error", "paused", "offline", "syncing", "synced")

_LOG = os.environ.get("FETCHMOUNT_FM_LOG")


def log(*args):
    if not _LOG:
        return
    try:
        with open(_LOG, "a") as f:
            print(time.strftime("%H:%M:%S"), *args, file=f)
    except OSError:
        pass


def unescape(s):
    """Decodes the octal escapes of /proc/self/mountinfo (\\040 …)."""
    out = bytearray()
    b = s.encode("utf-8", "surrogateescape")
    i = 0
    while i < len(b):
        if b[i] == 0x5C and i + 3 < len(b) and b[i + 1:i + 4].isdigit():
            try:
                out.append(int(b[i + 1:i + 4], 8))
                i += 4
                continue
            except ValueError:
                pass
        out.append(b[i])
        i += 1
    return out.decode("utf-8", "surrogateescape")


def parse_mountinfo(text):
    """Returns [(mount point, profile)] for the fetchmount mounts in
    mountinfo text."""
    out = []
    for line in text.splitlines():
        # id parent dev root mountpoint opts [optional…] - fstype source superopts
        left, sep, right = line.partition(" - ")
        if not sep:
            continue
        left, right = left.split(" "), right.split(" ")
        if len(left) < 5 or len(right) < 2 or right[0] != "fuse.fetchmount":
            continue
        source = unescape(right[1])
        if source.startswith("fetchmount:"):
            out.append((unescape(left[4]), source[len("fetchmount:"):]))
    return out


class Mounts:
    """The fetchmount mounts of this process's mount namespace, re-read at
    most every 2 s."""

    def __init__(self, path="/proc/self/mountinfo"):
        self.path = path
        self.mounts = []
        self.read_at = None

    def find(self, path):
        """Returns (mount point, profile) for the mount path is in (or is
        the root of), or None."""
        now = time.monotonic()
        if self.read_at is None or now - self.read_at > 2:
            try:
                with open(self.path) as f:
                    self.mounts = parse_mountinfo(f.read())
            except OSError:
                self.mounts = []
            self.read_at = now
        for root, profile in self.mounts:
            if path == root or path.startswith(root.rstrip("/") + "/"):
                return root, profile
        return None


def status(path):
    """A path's fetchmount status, or "" if it has none."""
    try:
        return os.getxattr(path, STATUS_XATTR).decode()
    except OSError:
        return ""


def pinned(path):
    """Whether a path is always kept on this device (pinned itself or
    through a folder above it)."""
    try:
        return os.getxattr(path, PINNED_XATTR) == b"1"
    except OSError:
        return False


def viewable_online(path):
    """Whether a path can be shown in the service's web interface: the
    service has one, and the item is in the cloud."""
    try:
        return os.getxattr(path, VIEW_ONLINE_XATTR) == b"1"
    except OSError:
        return False


def is_web_url(url):
    """Whether url is an http(s) address with a host: nothing else is
    opened, so the daemon's answer can't make the desktop open something
    else."""
    from urllib.parse import urlsplit
    try:
        u = urlsplit(url)
    except ValueError:
        return False
    return u.scheme in ("https", "http") and bool(u.netloc)


def open_uri(url):
    """Opens url in the default browser."""
    Gio.AppInfo.launch_default_for_uri(url, None)


def profile_state(root):
    """The profile's state, from its mount root, or "" if it has none."""
    try:
        return os.getxattr(root, PROFILE_XATTR).decode()
    except OSError:
        return ""


def folder_emblem(state):
    """The mount root's emblem for the profile's state, or "" for none."""
    return "emblem-fetchmount-folder-" + state if state in FOLDER_SHOWN else ""
def folder_icons(root):
    """The icon names the daemon suggests for a mount root, best first."""
    try:
        return os.getxattr(root, FOLDER_ICONS_XATTR).decode().split()
    except OSError:
        return []


def theme_has_icon(name):
    """Whether the file manager's icon theme (or one it inherits from) has
    an icon called name; None if there is no theme to ask."""
    try:
        from gi.repository import Gtk
        if Gtk.get_major_version() >= 4:
            from gi.repository import Gdk
            display = Gdk.Display.get_default()
            if display is None:
                return None
            theme = Gtk.IconTheme.get_for_display(display)
        else:
            theme = Gtk.IconTheme.get_default()
        if theme is None:
            return None
        return theme.has_icon(name)
    except Exception as e:  # no GTK loaded in this process
        log("no icon theme", e)
        return None


def watch_icon_theme(changed):
    """Calls changed when the file manager's icon theme changes."""
    try:
        from gi.repository import Gtk
        settings = Gtk.Settings.get_default()
    except Exception as e:  # no GTK loaded in this process
        log("not watching the icon theme", e)
        return
    if settings is not None:
        settings.connect("notify::gtk-icon-theme-name", lambda *_: changed())


def pick_icon(names, has):
    """The first of names the theme has, "" for none, or None if the theme
    can't be asked."""
    for n in names:
        found = has(n)
        if found is None:
            return None
        if found:
            return n
    return ""


def icon_change(current, ours, want):
    """What to set metadata::custom-icon-name to ("" to unset it), or None
    to leave it: it is right already, or it is the user's own."""
    if current and current != ours:
        return None
    if current == want and ours == want:
        return None
    return want


def read_icon_metadata(path):
    """The folder's (custom-icon-name, fetchmount-icon) metadata."""
    info = Gio.File.new_for_path(path).query_info("metadata::*", Gio.FileQueryInfoFlags.NONE, None)
    return info.get_attribute_string(ICON_KEY) or "", info.get_attribute_string(OURS_KEY) or ""


def write_icon_metadata(path, name):
    """Sets (or with name "", removes) our icon and its marker."""
    f = Gio.File.new_for_path(path)
    for key in (ICON_KEY, OURS_KEY):
        if name:
            f.set_attribute_string(key, name, Gio.FileQueryInfoFlags.NONE, None)
        else:
            f.set_attribute(key, Gio.FileAttributeType.INVALID, None, Gio.FileQueryInfoFlags.NONE, None)


def emblem(st, is_pinned=False):
    if st == "dir" and is_pinned:
        return "emblem-fetchmount-pinned"
    return "emblem-fetchmount-" + st if st in SHOWN else ""


def bus_name(profile):
    """The daemon's bus name for a profile; must match dbusapi.BusName."""
    out = []
    for i, c in enumerate(profile.encode()):
        ch = chr(c)
        if ("a" <= ch <= "z") or ("A" <= ch <= "Z") or ("0" <= ch <= "9" and i > 0):
            out.append(ch)
        else:
            out.append("_%02x" % c)
    return IFACE + "." + "".join(out)


def choices_for(kind):
    """A conflict's choices: (what Resolve keeps, label). The labels match
    the daemon's notification and the Dolphin plugin."""
    return {
        "both-changed": [("local", "Keep Mine"), ("remote", "Keep Theirs"), ("both", "Keep Both")],
        "remote-deleted": [("local", "Keep It"), ("remote", "Delete It")],
        "local-deleted": [("remote", "Keep It"), ("local", "Delete It")],
    }.get(kind, [])


# Statuses on which Download Now does something. An error hides whether
# the file is downloaded; Hydrate does nothing for one that is.
DOWNLOADABLE = ("cloud-only", "dir", "error")
# Statuses on which Free Up Space may free something. A file in conflict
# gets only the conflict's choices.
FREEABLE = ("local", "pinned", "dir", "error")

PIN_LABEL = "Always Keep on This Device"

# Why Free kept a file (node.Kept* in the daemon).
KEPT_REASONS = {
    "changed": "has changes not uploaded yet",
    "open": "is open in a program",
    "pinned": "is always kept on this device",
    "local-only": "is never synced",
}


def kept_text(kept):
    """A notification body for the files Free kept."""
    lines = ["%s %s" % (os.path.basename(p), KEPT_REASONS.get(why, why)) for p, why in kept[:5]]
    if len(kept) > 5:
        lines.append("and %d more" % (len(kept) - 5))
    return "\n".join(lines)


class Core:
    """What the wrappers delegate to. fm is the file manager's GI module
    (Nautilus, Nemo or Caja), for its MenuItem and Menu classes."""

    # Files asked about, for repainting. File managers never say when they
    # forget a file, so the map is bounded by dropping everything now and
    # then; files still shown are asked about again when next drawn.
    MAX_SEEN = 100000

    def __init__(self, fm, name, bus=None):
        self.fm = fm
        self.name = name  # menu item names: "<name>::download"
        self.mounts = Mounts()
        self.status = status
        self.pinned = pinned
        self.viewable_online = viewable_online
        self.open_uri = open_uri
        self.profile_state = profile_state
        self.folder_icons = folder_icons
        self.has_icon = theme_has_icon
        self.read_icon = read_icon_metadata
        self.write_icon = write_icon_metadata
        self.seen = {}
        self.bus = bus
        if self.bus is None:
            try:
                self.bus = Gio.bus_get_sync(Gio.BusType.SESSION, None)
            except GLib.Error as e:
                log("no session bus", e.message)
        if self.bus is not None:
            self.bus.signal_subscribe(None, IFACE, "StatusChanged", OBJECT_PATH, None,
                                      Gio.DBusSignalFlags.NONE, self._status_changed)
        self.watch_icon_theme = watch_icon_theme
        self._theme_watched = False
        log("loaded in", name)

    # Badges.

    def update_file_info(self, fi):
        if fi.get_uri_scheme() != "file":
            return
        loc = fi.get_location()
        path = loc.get_path() if loc is not None else None
        if not path:
            return
        mount = self.mounts.find(path)
        if mount is None:
            return
        if path == mount[0]:
            self._folder_icon(path, mount[1])
        if len(self.seen) > self.MAX_SEEN:
            self.seen.clear()
        self.seen[path] = fi
        e = self._emblem(path)
        if e:
            fi.add_emblem(e)
        log("overlay", path, e)

    def _folder_icon(self, root, profile):
        """Sets the mount root's icon from the theme, unless the user set
        one. Resolved again each time the root is shown, which follows
        icon theme changes."""
        names = self.folder_icons(root)
        if not names:
            return  # a daemon without the xattr
        if not self._theme_watched:
            self._theme_watched = True
            self.watch_icon_theme(self.icon_theme_changed)
        want = pick_icon(names, self.has_icon)
        if want is None:
            return
        try:
            current, ours = self.read_icon(root)
            change = icon_change(current, ours, want)
            if change is None:
                if current != ours:
                    log("folder icon", root, "kept the user's", current)
                return
            self.write_icon(root, change)
            log("folder icon", root, change or "(none)")
        except GLib.Error as e:
            log("folder icon failed", root, e.message)
            return
        self._metadata_changed(profile)

    def _metadata_changed(self, profile):
        """Has the daemon make the file manager read the mount root again,
        to show the icon just set. The file manager then asks about the
        root again, and finds nothing to change. Failures are only logged:
        the icon shows after a reload anyway."""
        if self.bus is None:
            return

        def done(conn, res):
            try:
                conn.call_finish(res)
                log("folder shown again", profile)
            except GLib.Error as e:
                log("FolderMetadataChanged failed", e.message)

        self.bus.call(bus_name(profile), OBJECT_PATH, IFACE, "FolderMetadataChanged", None, None,
                      Gio.DBusCallFlags.NONE, 5000, None, done)

    def icon_theme_changed(self):
        """Asks about the mount roots shown again, so their icons are
        resolved in the new theme."""
        for p, fi in list(self.seen.items()):
            mount = self.mounts.find(p)
            if mount is not None and p == mount[0]:
                log("icon theme changed", p)
                fi.invalidate_extension_info()

    def _emblem(self, path):
        mount = self.mounts.find(path)
        if mount is not None and path == mount[0]:
            return folder_emblem(self.profile_state(path))
        st = self.status(path)
        return emblem(st, st == "dir" and self.pinned(path))

    def _status_changed(self, conn, sender, path, iface, signal, params):
        for p in params.unpack()[0]:
            fi = self.seen.get(p)
            if fi is None:
                continue
            log("repaint", p, self._emblem(p))
            fi.invalidate_extension_info()

    # Context menu.

    def menu_items(self, files):
        """The fetchmount items for a selection: all in one mount (one
        daemon), or none."""
        paths, profile, download, only = [], None, False, ""
        freeable, pinnable, all_pinned = False, True, True
        for fi in files:
            if fi.get_uri_scheme() != "file":
                return []
            loc = fi.get_location()
            p = loc.get_path() if loc is not None else None
            mount = self.mounts.find(p) if p else None
            if mount is None or (profile is not None and mount[1] != profile):
                return []
            profile = mount[1]
            paths.append(p)
            only = self.status(p)
            download = download or only in DOWNLOADABLE
            freeable = freeable or only in FREEABLE
            # An online-only document (a link file) has nothing to keep.
            pinnable = pinnable and only not in ("", "local-only", "conflict", "online")
            all_pinned = all_pinned and self.pinned(p)
        if not paths:
            return []
        items = []
        if download:
            it = self._item("download", "Download Now", "Download the selected files now")
            it.connect("activate", lambda _it: self.download(profile, paths))
            items.append(it)
        if pinnable:
            label = ("✓ " if all_pinned else "") + PIN_LABEL
            tip = ("Let these files be freed up to make room" if all_pinned
                   else "Download these files and keep them on this device")
            it = self._item("pin", label, tip)
            it.connect("activate", lambda _it: self.pin(profile, paths, not all_pinned))
            items.append(it)
        if freeable:
            it = self._item("free", "Free Up Space", "Remove the downloaded copies; they stay in the cloud")
            it.connect("activate", lambda _it: self.free(profile, paths))
            items.append(it)
        if len(paths) == 1 and self.viewable_online(paths[0]):
            it = self._item("view-online", "View Online", "Open in the cloud service's website")
            it.connect("activate", lambda _it: self.view_online(profile, paths[0]))
            items.append(it)
        if len(paths) == 1 and only == "conflict":
            it = self._conflict_menu(profile, paths[0])
            if it is not None:
                items.append(it)
        labels = []
        for it in items:
            labels.append(it.props.label)
            sub = it.props.menu
            for s in (sub.get_items() if sub is not None else []):
                labels.append(it.props.label + " > " + s.props.label)
        log("actions", paths, labels)
        return items

    def _item(self, key, label, tip, icon=None):
        kw = {"name": "%s::%s" % (self.name, key), "label": label, "tip": tip}
        if icon:
            kw["icon"] = icon
        return self.fm.MenuItem(**kw)

    def _conflict_menu(self, profile, path):
        """A Resolve Conflict submenu for path, or None."""
        if self.bus is None:
            return None
        try:
            # The menu is being built: a short blocking call to a local daemon.
            reply = self.bus.call_sync(bus_name(profile), OBJECT_PATH, IFACE, "ListConflicts", None,
                                       GLib.VariantType("(a(xsssx))"), Gio.DBusCallFlags.NONE, 2000, None)
        except GLib.Error as e:
            log("ListConflicts failed", e.message)
            return None
        for _id, kind, p, copy, _created in reply.unpack()[0]:
            if path not in (p, copy):
                continue
            choices = choices_for(kind)
            if not choices:
                return None
            top = self._item("resolve", "Resolve Conflict", "Choose which version to keep")
            menu = self.fm.Menu()
            for keep, label in choices:
                it = self._item("resolve-" + keep, label, label)
                it.connect("activate", lambda _it, keep=keep: self.resolve(profile, path, keep))
                menu.append_item(it)
            top.set_submenu(menu)
            return top
        return None

    # Calls. Asynchronous and without a timeout (a download may take long);
    # failures are shown as a notification.

    def download(self, profile, paths):
        log("download", paths)
        self._call(profile, "Hydrate", GLib.Variant("(as)", (paths,)), "Downloading failed")

    def pin(self, profile, paths, on):
        log("pin", paths, on)
        self._call(profile, "Pin", GLib.Variant("(asb)", (paths, on)), "Changing what is kept on this device failed")

    def free(self, profile, paths):
        log("free", paths)

        def done(reply):
            _freed, kept = reply.unpack()
            if kept:
                log("kept", kept)
                self._failed("Some files were kept on this device", kept_text(kept))

        # From a menu, freeing a pinned file unpins it (as in other sync
        # clients); the CLI asks for --unpin.
        self._call(profile, "Free", GLib.Variant("(asb)", (paths, True)), "Freeing up space failed", done)

    def view_online(self, profile, path):
        log("view online", path)
        what = "Opening the online view failed"

        def done(reply):
            url = reply.unpack()[0]
            if not is_web_url(url):
                self._failed(what, "not a web address: " + url)
                return
            log("open", url)
            try:
                self.open_uri(url)
            except GLib.Error as e:
                self._failed(what, e.message)

        self._call(profile, "WebURL", GLib.Variant("(s)", (path,)), what, done)

    def resolve(self, profile, path, keep):
        log("resolve", path, keep)
        self._call(profile, "Resolve", GLib.Variant("(ss)", (path, keep)), "Resolving the conflict failed")

    def _call(self, profile, method, args, what, then=None):
        if self.bus is None:
            self._failed(what, "no session bus")
            return

        def done(conn, res):
            try:
                reply = conn.call_finish(res)
            except GLib.Error as e:
                Gio.DBusError.strip_remote_error(e)
                self._failed(what, e.message)
                return
            if then is not None:
                then(reply)

        self.bus.call(bus_name(profile), OBJECT_PATH, IFACE, method, args, None,
                      Gio.DBusCallFlags.NONE, GLib.MAXINT, None, done)

    def _failed(self, what, why):
        log("failed", what, why)
        app = Gio.Application.get_default()
        if app is None:
            return
        n = Gio.Notification.new(what)
        n.set_body(why)
        n.set_icon(Gio.ThemedIcon.new("fetchmount"))
        app.send_notification("fetchmount-failed", n)
