"""The file manager extensions' shared core (fetchmount_fm): pure logic, then
against the fake daemon (test/desktop/fakedaemon) on a private session bus.
Run through run_tests.sh."""

import os
import subprocess
import time
import types
import unittest

from gi.repository import Gio, GLib

import fetchmount_fm

FAKE = os.environ.get("FAKEDAEMON", "fakedaemon")
ROOT = "/tmp/Cloud"


class Pure(unittest.TestCase):
    def test_mountinfo(self):
        text = (
            "22 1 0:21 / /proc rw - proc proc rw\n"
            "90 30 0:50 / /home/u/My\\040Cloud rw,nosuid shared:1 - fuse.fetchmount fetchmount:work rw,user_id=1000\n"
            "91 30 0:51 / /home/u/Other rw - fuse.rclone remote: rw\n"
            "92 30 0:52 / /home/u/Two rw - fuse.fetchmount fetchmount:two\\040words rw\n"
        )
        self.assertEqual(fetchmount_fm.parse_mountinfo(text),
                         [("/home/u/My Cloud", "work"), ("/home/u/Two", "two words")])

    def test_mounts_find(self):
        m = fetchmount_fm.Mounts("/nonexistent")
        m.read_at, m.mounts = time.monotonic(), [("/home/u/Cloud", "work")]
        self.assertEqual(m.find("/home/u/Cloud"), ("/home/u/Cloud", "work"))
        self.assertEqual(m.find("/home/u/Cloud/a/b"), ("/home/u/Cloud", "work"))
        self.assertIsNone(m.find("/home/u/Cloudy/a"))
        self.assertIsNone(m.find("/home/u"))

    def test_bus_name(self):
        # Must match dbusapi.BusName (internal/dbusapi).
        self.assertEqual(fetchmount_fm.bus_name("work"), "org.fetchmount.Daemon.work")
        self.assertEqual(fetchmount_fm.bus_name("1a-b"), "org.fetchmount.Daemon._31a_2db")
        self.assertEqual(fetchmount_fm.bus_name("ä"), "org.fetchmount.Daemon._c3_a4")

    def test_emblem(self):
        self.assertEqual(fetchmount_fm.emblem("cloud-only"), "emblem-fetchmount-cloud-only")
        self.assertEqual(fetchmount_fm.emblem("pinned"), "emblem-fetchmount-pinned")
        self.assertEqual(fetchmount_fm.emblem("online"), "emblem-fetchmount-online")
        self.assertEqual(fetchmount_fm.emblem("locked"), "emblem-fetchmount-locked")
        self.assertEqual(fetchmount_fm.emblem("locked", True), "emblem-fetchmount-locked")
        self.assertEqual(fetchmount_fm.emblem("dir"), "")
        self.assertEqual(fetchmount_fm.emblem("dir", True), "emblem-fetchmount-pinned")
        self.assertEqual(fetchmount_fm.emblem(""), "")

    def test_folder_emblem(self):
        for st in ("attention", "error", "paused", "offline", "syncing", "synced"):
            self.assertEqual(fetchmount_fm.folder_emblem(st), "emblem-fetchmount-folder-" + st)
        self.assertEqual(fetchmount_fm.folder_emblem(""), "")
        self.assertEqual(fetchmount_fm.folder_emblem("something-new"), "")
    def test_pick_icon(self):
        breeze = {"folder-onedrive", "folder-cloud", "folder-remote"}.__contains__
        adwaita = {"folder-remote"}.__contains__
        names = ["folder-onedrive", "folder-cloud", "folder-remote"]
        self.assertEqual(fetchmount_fm.pick_icon(names, breeze), "folder-onedrive")
        self.assertEqual(fetchmount_fm.pick_icon(["folder-nextcloud"] + names[1:], breeze), "folder-cloud")
        self.assertEqual(fetchmount_fm.pick_icon(names, adwaita), "folder-remote")
        self.assertEqual(fetchmount_fm.pick_icon(names, lambda n: False), "")
        self.assertIsNone(fetchmount_fm.pick_icon(names, lambda n: None))

    def test_icon_change(self):
        change = fetchmount_fm.icon_change
        self.assertEqual(change("", "", "folder-remote"), "folder-remote")        # first time
        self.assertIsNone(change("folder-remote", "folder-remote", "folder-remote"))  # unchanged
        self.assertEqual(change("folder-remote", "folder-remote", "folder-cloud"), "folder-cloud")  # theme changed
        self.assertEqual(change("folder-remote", "folder-remote", ""), "")         # theme has none now
        self.assertIsNone(change("user-icon", "folder-remote", "folder-cloud"))    # the user's own
        self.assertIsNone(change("user-icon", "", "folder-cloud"))
        self.assertEqual(change("", "folder-remote", "folder-remote"), "folder-remote")  # the user cleared it

    def test_kept_text(self):
        kept = [("/m/a.txt", "open"), ("/m/d/b.txt", "changed")]
        self.assertEqual(fetchmount_fm.kept_text(kept),
                         "a.txt is open in a program\nb.txt has changes not uploaded yet")
        self.assertTrue(fetchmount_fm.kept_text(kept * 4).endswith("and 3 more"))

    def test_is_web_url(self):
        self.assertTrue(fetchmount_fm.is_web_url("https://onedrive.live.com/?id=1"))
        for u in ("file:///etc/passwd", "https://", "javascript:alert(1)", "", "/tmp/x"):
            self.assertFalse(fetchmount_fm.is_web_url(u), u)

    def test_choices(self):
        self.assertEqual([k for k, _ in fetchmount_fm.choices_for("both-changed")], ["local", "remote", "both"])
        self.assertEqual(fetchmount_fm.choices_for("local-deleted")[0], ("remote", "Keep It"))
        self.assertEqual(fetchmount_fm.choices_for("unknown"), [])


# A stand-in for the file manager's GI module and its file objects.

class MenuItem:
    def __init__(self, name, label, tip, icon=None):
        self.props = types.SimpleNamespace(name=name, label=label, tip=tip, icon=icon, menu=None)
        self.handlers = []

    def connect(self, signal, cb):
        assert signal == "activate"
        self.handlers.append(cb)

    def activate(self):
        for cb in self.handlers:
            cb(self)

    def set_submenu(self, menu):
        self.props.menu = menu


class Menu:
    def __init__(self):
        self.items = []

    def append_item(self, it):
        self.items.append(it)

    def get_items(self):
        return self.items


FM = types.SimpleNamespace(MenuItem=MenuItem, Menu=Menu)


class FileInfo:
    def __init__(self, path, scheme="file"):
        self.path, self.scheme = path, scheme
        self.emblems, self.invalidated = [], 0

    def get_uri_scheme(self):
        return self.scheme

    def get_location(self):
        return Gio.File.new_for_path(self.path)

    def add_emblem(self, e):
        self.emblems.append(e)

    def invalidate_extension_info(self):
        self.invalidated += 1


def spin(until, timeout=5.0):
    ctx = GLib.MainContext.default()
    deadline = time.time() + timeout
    while not until():
        if time.time() > deadline:
            raise AssertionError("timed out")
        ctx.iteration(False)
        time.sleep(0.01)


class Fake:
    def __init__(self):
        self.p = subprocess.Popen([FAKE, "-profile", "work", "-root", ROOT], stdin=subprocess.PIPE,
                                  stdout=subprocess.PIPE, text=True, bufsize=1)
        self.calls = []
        assert self.p.stdout.readline().startswith("ready")

    def do(self, line):
        self.p.stdin.write(line + "\n")
        while True:
            out = self.p.stdout.readline()
            if out.startswith("call "):
                self.calls.append(out.strip())
                continue
            assert out.strip() == "ok", out
            return

    def stop(self):
        self.p.kill()
        self.p.wait()
        self.p.stdin.close()
        self.p.stdout.close()


class WithDaemon(unittest.TestCase):
    def setUp(self):
        self.fake = Fake()
        self.addCleanup(self.fake.stop)
        self.statuses = {}
        self.pins = set()
        self.core = fetchmount_fm.Core(FM, "Test")
        self.core.status = lambda p: self.statuses.get(p, "")
        self.core.pinned = lambda p: p in self.pins
        self.profile = "synced"
        self.core.profile_state = lambda p: self.profile if p == ROOT else ""
        self.icons = ["folder-onedrive", "folder-cloud", "folder-remote"]
        self.theme = {"folder-cloud", "folder-remote"}
        self.meta = {"icon": "", "ours": ""}
        self.writes = []
        self.core.folder_icons = lambda p: self.icons if p == ROOT else []
        self.core.has_icon = lambda n: n in self.theme
        self.core.read_icon = lambda p: (self.meta["icon"], self.meta["ours"])

        def write(p, name):
            self.writes.append((p, name))
            self.meta.update(icon=name, ours=name)
        self.core.write_icon = write
        self.theme_watchers = []
        self.core.watch_icon_theme = self.theme_watchers.append
        self.core.mounts.read_at = time.monotonic() + 3600
        self.core.mounts.mounts = [(ROOT, "work")]

    def set(self, rel, st):
        self.statuses[ROOT + "/" + rel] = st

    def calls(self, prefix):
        # Calls are printed as they happen; a command flushes them.
        self.fake.do("syncing 0")
        return [c for c in self.fake.calls if c.startswith(prefix)]

    def test_badges_and_repaint(self):
        self.set("a.txt", "cloud-only")
        a, other, root = FileInfo(ROOT + "/a.txt"), FileInfo("/tmp/elsewhere"), FileInfo(ROOT)
        for fi in (a, other, root):
            self.core.update_file_info(fi)
        self.assertEqual(a.emblems, ["emblem-fetchmount-cloud-only"])
        self.assertEqual(other.emblems, [])
        # The mount root shows the profile's state.
        self.assertEqual(root.emblems, ["emblem-fetchmount-folder-synced"])
        self.core.update_file_info(FileInfo("x", scheme="trash"))
        self.set("a.txt", "local")
        self.fake.do("status a.txt local")
        spin(lambda: a.invalidated == 1)
        self.assertEqual(other.invalidated, 0)
        # Asked again after the invalidation, it gets the new badge.
        self.core.update_file_info(a)
        self.assertEqual(a.emblems[-1], "emblem-fetchmount-local")

    def test_root_repaint(self):
        root = FileInfo(ROOT)
        self.core.update_file_info(root)
        self.profile = "paused"
        self.fake.do("status . dir")  # the daemon names the root
        spin(lambda: root.invalidated == 1)
        self.core.update_file_info(root)
        self.assertEqual(root.emblems, ["emblem-fetchmount-folder-synced", "emblem-fetchmount-folder-paused"])
        # Without the xattr (an older daemon), the root has no emblem.
        self.profile = ""
        self.core.update_file_info(root)
        self.assertEqual(len(root.emblems), 2)
    def test_folder_icon(self):
        root = FileInfo(ROOT)
        self.core.update_file_info(root)
        self.assertEqual(self.writes, [(ROOT, "folder-cloud")])
        self.core.update_file_info(root)
        self.assertEqual(len(self.writes), 1, "set again though unchanged")
        # The theme changes: resolved again the next time it is shown.
        self.theme = {"folder-remote"}
        self.core.update_file_info(root)
        self.assertEqual(self.writes[-1], (ROOT, "folder-remote"))
        # Not on other folders.
        self.core.update_file_info(FileInfo(ROOT + "/d"))
        self.assertEqual(len(self.writes), 2)
        # Each change has the daemon make the file manager read the root
        # again; the file manager caches its metadata (#84).
        spin(lambda: len(self.calls("call FolderMetadataChanged")) == 2)

    def test_folder_icon_follows_theme_changes(self):
        root, sub = FileInfo(ROOT), FileInfo(ROOT + "/d")
        self.core.update_file_info(root)
        self.core.update_file_info(sub)
        self.assertEqual(self.theme_watchers, [self.core.icon_theme_changed], "not watching the theme")
        self.theme_watchers[0]()
        # Only the root is asked about again, and then resolved in the new theme.
        self.assertEqual((root.invalidated, sub.invalidated), (1, 0))

    def test_folder_icon_keeps_the_users(self):
        self.meta = {"icon": "folder-music", "ours": "folder-cloud"}
        self.core.update_file_info(FileInfo(ROOT))
        self.assertEqual(self.writes, [])
        self.assertEqual(self.calls("call FolderMetadataChanged"), [])

    def test_folder_icon_without_xattr(self):
        self.icons = []
        self.core.update_file_info(FileInfo(ROOT))
        self.assertEqual(self.writes, [])

    def labels(self, items):
        out = []
        for it in items:
            out.append(it.props.label)
            if it.props.menu:
                out += [it.props.label + " > " + s.props.label for s in it.props.menu.get_items()]
        return out

    def test_download(self):
        self.set("a.txt", "cloud-only")
        self.set("b.txt", "local")
        self.set("d", "dir")
        self.assertEqual(self.labels(self.core.menu_items([FileInfo(ROOT + "/b.txt")])),
                         ["Pin", "Free Up Space"])
        self.assertEqual(self.core.menu_items([FileInfo("/tmp/x")]), [])
        self.assertEqual(self.core.menu_items([FileInfo(ROOT + "/a.txt"), FileInfo("/tmp/x")]), [])
        items = self.core.menu_items([FileInfo(ROOT + "/a.txt"), FileInfo(ROOT + "/b.txt"), FileInfo(ROOT + "/d")])
        self.assertEqual(self.labels(items), ["Download Now", "Pin", "Free Up Space"])
        self.assertEqual(items[0].props.name, "Test::download")
        items[0].activate()
        spin(lambda: len(self.calls("call Hydrate")) == 3)
        self.assertEqual(sorted(self.calls("call Hydrate")), ["call Hydrate [a.txt]", "call Hydrate [b.txt]", "call Hydrate [d]"])

    def test_pin_and_free(self):
        self.set("a.txt", "cloud-only")
        self.set("b.txt", "pinned")
        self.set("d", "dir")
        self.set("tmp~", "local-only")
        self.pins = {ROOT + "/b.txt", ROOT + "/d"}
        # A pinned folder has the pinned emblem.
        d = FileInfo(ROOT + "/d")
        self.core.update_file_info(d)
        self.assertEqual(d.emblems, ["emblem-fetchmount-pinned"])
        # Cloud-only: nothing to free yet.
        items = self.core.menu_items([FileInfo(ROOT + "/a.txt")])
        self.assertEqual(self.labels(items), ["Download Now", "Pin"])
        self.assertEqual(items[1].props.name, "Test::pin")
        items[1].activate()
        spin(lambda: self.calls("call Pin"))
        self.assertEqual(self.calls("call Pin"), ["call Pin [a.txt true]"])
        # All pinned: Unpin instead.
        items = self.core.menu_items([FileInfo(ROOT + "/b.txt"), FileInfo(ROOT + "/d")])
        self.assertEqual(self.labels(items), ["Download Now", "Unpin", "Free Up Space"])
        items[1].activate()
        spin(lambda: len(self.calls("call Pin")) == 3)
        self.assertEqual(sorted(self.calls("call Pin"))[1:], ["call Pin [b.txt false]", "call Pin [d false]"])
        # Local-only files are never synced: no pin item.
        self.assertEqual(self.labels(self.core.menu_items([FileInfo(ROOT + "/tmp~")])), [])
        # An online-only document (a Google Docs link file) has nothing to
        # download, keep or free; in a selection, it doesn't stop the others
        # from being freed.
        self.set("Plan.gdoc", "online")
        plan = FileInfo(ROOT + "/Plan.gdoc")
        self.core.update_file_info(plan)
        self.assertEqual(plan.emblems, ["emblem-fetchmount-online"])
        self.assertEqual(self.labels(self.core.menu_items([plan])), [])
        self.assertEqual(self.labels(self.core.menu_items([plan, FileInfo(ROOT + "/b.txt")])), ["Free Up Space"])
        # The link of a folder that opens only online has the same: nothing to download,
        # pin or free.
        self.set("Vault.glink", "locked")
        vault = FileInfo(ROOT + "/Vault.glink")
        self.core.update_file_info(vault)
        self.assertEqual(vault.emblems, ["emblem-fetchmount-locked"])
        self.assertEqual(self.labels(self.core.menu_items([vault])), [])
        # Free Up Space unpins (as in other sync clients) and reports what
        # was kept.
        notes = []
        self.core._failed = lambda what, why: notes.append((what, why))
        self.fake.do("kept d/open.txt open")
        items = self.core.menu_items([FileInfo(ROOT + "/d")])
        items[-1].activate()
        spin(lambda: notes)
        self.assertEqual(self.calls("call Free"), ["call Free [d true]"])
        self.assertEqual(notes, [("Some files were kept on this device", "open.txt is open in a program")])

    def test_resolve(self):
        self.set("plan.txt", "conflict")
        self.set("plan (conflict).txt", "conflict")
        self.fake.do("conflict both-changed plan.txt plan (conflict).txt")
        for name in ("plan.txt", "plan (conflict).txt"):
            items = self.core.menu_items([FileInfo(ROOT + "/" + name)])
            self.assertEqual(self.labels(items), ["Resolve Conflict", "Resolve Conflict > Keep Mine",
                                                  "Resolve Conflict > Keep Theirs", "Resolve Conflict > Keep Both"])
        items[0].props.menu.get_items()[2].activate()
        spin(lambda: self.calls("call Resolve"))
        self.assertEqual(self.calls("call Resolve"), ["call Resolve [100 both]"])
        # Two files selected: no conflict menu.
        self.assertEqual(self.core.menu_items([FileInfo(ROOT + "/plan.txt"), FileInfo(ROOT + "/plan (conflict).txt")]), [])

    def test_view_online(self):
        self.set("a.txt", "local")
        self.set("b.txt", "local")
        self.set("new.txt", "pending-upload")
        online = {ROOT + "/a.txt", ROOT + "/b.txt"}
        self.core.viewable_online = lambda p: p in online
        opened, failed = [], []
        self.core.open_uri = opened.append
        self.core._failed = lambda what, why: failed.append((what, why))
        items = self.core.menu_items([FileInfo(ROOT + "/a.txt")])
        self.assertEqual(self.labels(items), ["Pin", "Free Up Space", "View Online"])
        self.assertEqual(items[-1].props.name, "Test::view-online")
        # Not for a file the service can't show, nor for several.
        self.assertNotIn("View Online", self.labels(self.core.menu_items([FileInfo(ROOT + "/new.txt")])))
        self.assertNotIn("View Online", self.labels(self.core.menu_items(
            [FileInfo(ROOT + "/a.txt"), FileInfo(ROOT + "/b.txt")])))
        self.fake.do("web a.txt https://web.example/a")
        items[-1].activate()
        spin(lambda: opened)
        self.assertEqual(opened, ["https://web.example/a"])
        self.assertEqual(self.calls("call WebURL"), ["call WebURL [a.txt]"])
        # The daemon's error is shown; an address that isn't a web page
        # isn't opened.
        self.core.view_online("work", ROOT + "/b.txt")
        spin(lambda: failed)
        self.assertEqual(failed[0][0], "Opening the online view failed")
        self.assertIn("isn't in the cloud yet", failed[0][1])
        self.fake.do("web b.txt file:///etc/passwd")
        self.core.view_online("work", ROOT + "/b.txt")
        spin(lambda: len(failed) == 2)
        self.assertEqual(opened, ["https://web.example/a"])

    def test_failure_is_reported(self):
        failed = []
        self.core._failed = lambda what, why: failed.append((what, why))
        self.core.resolve("work", ROOT + "/nothing.txt", "local")
        spin(lambda: failed)
        self.assertEqual(failed[0][0], "Resolving the conflict failed")


if __name__ == "__main__":
    unittest.main()
