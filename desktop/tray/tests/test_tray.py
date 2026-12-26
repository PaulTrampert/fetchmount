"""The tray against the fake daemon (test/desktop/fakedaemon) on a private
session bus, without a display. Run through run_tests.sh."""

import gc
import os
import subprocess
import sys
import threading
import time
import unittest
from unittest import mock

import dbus
import dbus.mainloop.glib

dbus.mainloop.glib.DBusGMainLoop(set_as_default=True)

from PySide6.QtCore import QCoreApplication, QEvent, QEventLoop, QTimer  # noqa: E402
from PySide6.QtWidgets import QApplication, QMenu, QPushButton  # noqa: E402

from fetchmount_tray import daemons as daemons_module  # noqa: E402
from fetchmount_tray import state  # noqa: E402
from fetchmount_tray.conflicts import ConflictWindow  # noqa: E402
from fetchmount_tray.daemons import Daemons  # noqa: E402
from fetchmount_tray.tray import Tray  # noqa: E402

FAKE = os.environ.get("FAKEDAEMON", "fakedaemon")
app = QApplication.instance() or QApplication(sys.argv[:1])


def spin(ms=50):
    loop = QEventLoop()
    QTimer.singleShot(ms, loop.quit)
    loop.exec()


def until(what, f, timeout=5.0):
    deadline = time.time() + timeout
    while not f():
        if time.time() > deadline:
            raise AssertionError("timed out: " + what)
        spin(20)


class Fake:
    def __init__(self, profile, root):
        self.p = subprocess.Popen([FAKE, "-profile", profile, "-root", root], stdin=subprocess.PIPE,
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

    def drain_calls(self):
        # Calls are printed as they happen; an empty command flushes them.
        self.do("syncing 0")
        return self.calls

    def stop(self):
        self.p.kill()
        self.p.wait()
        self.p.stdin.close()
        self.p.stdout.close()


class Online:
    """Stands in for the mounts' view-online xattr and the browser. For the
    paths in `on` it is "1"; reads wait while `answers` is clear."""

    def __init__(self, test, *on):
        self.on, self.opened, self.reads = set(on), [], []
        self.answers = threading.Event()
        self.answers.set()
        test.addCleanup(self.answers.set)
        for target, name, new in ((daemons_module.os, "getxattr", self.getxattr),
                                  (daemons_module.QDesktopServices, "openUrl", self.open_url)):
            p = mock.patch.object(target, name, new)
            p.start()
            test.addCleanup(p.stop)

    def getxattr(self, path, name):
        assert name == "user.fetchmount.view-online", name
        self.reads.append(path)
        self.answers.wait(20)
        if path in self.on:
            return b"1"
        raise OSError("no such attribute")

    def open_url(self, url):
        self.opened.append(bytes(url.toEncoded()).decode())
        return True


class TrayTest(unittest.TestCase):
    def setUp(self):
        self.fake = Fake("work", "/tmp/Cloud")
        self.addCleanup(self.fake.stop)
        self.daemons = Daemons(dbus.SessionBus())
        self.window = ConflictWindow(self.daemons)
        self.tray = Tray(self.daemons, self.window)
        self.addCleanup(self.dispose_tray)
        until("profile found", lambda: self.daemons.profiles)

    def dispose_tray(self):
        # Free this test's tray now. Left to the garbage collector, an old
        # tray (its lambdas make cycles) kept rebuilding on the next test's
        # daemon and could be collected while one of its submenus was being
        # deleted, which deleted that submenu a second time.
        self.daemons.changed.disconnect(self.tray.update)
        self.daemons.failed.disconnect(self.tray._failed)
        QCoreApplication.sendPostedEvents(None, QEvent.Type.DeferredDelete)
        del self.tray
        gc.collect()

    def labels(self, menu=None):
        menu = menu or self.tray.menu
        out = []
        for a in menu.actions():
            if a.menu():
                out.append(a.text() + " ▸")
            elif not a.isSeparator():
                out.append(a.text())
        return out

    def action(self, text, menu=None):
        for a in (menu or self.tray.menu).actions():
            if a.text() == text:
                return a
        raise AssertionError(f"no {text!r} in {self.labels(menu)}")

    def submenu(self, title):
        # The submenu is found among the menu's children rather than with
        # QAction.menu(): on PySide6 6.10 (Fedora 43) that returns a wrapper
        # already marked deleted while the submenu is still alive. Submenus
        # from earlier rebuilds may still be waiting for their deferred
        # delete, so the current one is the one whose menu action is in the
        # menu now.
        current = self.tray.menu.actions()
        for sub in self.tray.menu.findChildren(QMenu):
            if sub.title() == title and sub.menuAction() in current:
                return sub
        return None

    def sublabels(self, title):
        sub = self.submenu(title)
        return self.labels(sub) if sub is not None else []

    def test_status_menu_and_pause(self):
        until("info read", lambda: "Open Folder" in self.labels())
        self.assertEqual(self.labels(), ["work — Up to date", "Open Folder", "Sync Now", "Pause Syncing", "Quit"])
        self.assertEqual(self.tray.icon.toolTip(), "work: Up to date")

        self.fake.do("syncing 2")
        until("syncing", lambda: "work — Syncing 2 files" in self.labels())
        self.assertEqual(state.tray_icon(self.daemons.sorted()), state.ICON_SYNCING)

        self.action("Pause Syncing").trigger()
        until("paused", lambda: "Resume Syncing" in self.labels())
        self.assertNotIn("Sync Now", self.labels())
        self.assertIn("call Pause [true]", self.fake.drain_calls())

        self.action("Resume Syncing").trigger()
        until("resumed", lambda: "Pause Syncing" in self.labels())
        self.action("Sync Now").trigger()
        until("refresh call", lambda: "call Refresh []" in self.fake.drain_calls())

        self.fake.do("connectivity offline")
        until("offline", lambda: "work — Offline" in self.labels())
        self.assertNotIn("Sync Now", self.labels())

    def test_view_online(self):
        web = Online(self)
        until("info read", lambda: "Open Folder" in self.labels())
        self.assertNotIn("View Online", self.labels())

        # The top-level folder's item ID becomes known: opening the menu
        # looks again.
        web.on.add("/tmp/Cloud")
        self.tray.menu.aboutToShow.emit()
        until("offered", lambda: "View Online" in self.labels())
        self.assertEqual(self.labels(), ["work — Up to date", "Open Folder", "View Online", "Sync Now",
                                         "Pause Syncing", "Quit"])
        self.fake.do("web / https://web.example/root?id=A%20B")
        self.action("View Online").trigger()
        until("opened", lambda: web.opened == ["https://web.example/root?id=A%20B"])
        self.assertIn("call WebURL []", self.fake.drain_calls())

        # No longer offered once the folder isn't (another remote, say).
        web.on.clear()
        self.fake.do("syncing 1")
        until("gone", lambda: "View Online" not in self.labels())

    def test_view_online_fails(self):
        web = Online(self, "/tmp/Cloud")
        self.fake.do("syncing 0")
        until("offered", lambda: "View Online" in self.labels())
        failures = []
        self.daemons.failed.connect(lambda *a: failures.append(a))
        self.action("View Online").trigger()
        until("the daemon's error", lambda: failures)
        self.assertEqual(failures, [("work", "Opening the online view", "/tmp/Cloud: it isn't in the cloud yet")])
        # Not a web address: never opened.
        self.fake.do("web / file:///etc/passwd")
        self.action("View Online").trigger()
        until("refused", lambda: len(failures) == 2)
        self.assertEqual(failures[1][2], "not a web address: file:///etc/passwd")
        self.assertEqual(web.opened, [])

    def test_hung_mount_blocks_nothing(self):
        web = Online(self, "/tmp/Cloud")
        web.answers.clear()
        self.fake.do("syncing 1")
        until("a read hangs", lambda: web.reads)
        n = len(web.reads)
        for i in (2, 3):
            self.fake.do(f"syncing {i}")
            until("the menu keeps up", lambda: f"work — Syncing {i} files" in self.labels())
            self.tray.menu.aboutToShow.emit()
        self.assertEqual(len(web.reads), n)  # no more reads on the hung mount
        self.assertNotIn("View Online", self.labels())
        web.answers.set()
        until("offered once it answers", lambda: "View Online" in self.labels())

    def test_activity(self):
        self.fake.do("event upload d/report.txt")
        self.fake.do("event download d/big.bin quota exceeded")
        want = ["Download failed: d/big.bin — just now", "Uploaded d/report.txt — just now"]

        until("both events in Recent Activity", lambda: self.sublabels("Recent Activity") == want)

    def test_conflicts(self):
        self.fake.do("conflict both-changed d/a.txt d/a (conflict).txt")
        self.fake.do("conflict local-deleted b.txt")
        until("conflicts in menu", lambda: "Resolve Conflicts (2)…" in self.labels())
        # The icon follows the profile's info, which comes in its own reply
        # (GetProfileInfo), maybe after the conflict list the menu shows.
        until("attention icon", lambda: state.tray_icon(self.daemons.sorted()) == state.ICON_ATTENTION)
        self.action("Resolve Conflicts (2)…").trigger()
        until("window rows", lambda: self.window.summary.text() == "2 unresolved conflicts")
        self.assertTrue(self.window.isVisible())
        row = self.window.body.findChild(object, "conflict:/tmp/Cloud/d/a.txt")
        self.assertEqual([b.text() for b in row.findChildren(QPushButton) if b.objectName().startswith("keep-")],
                         ["Keep Mine", "Keep Theirs", "Keep Both"])
        row.findChild(QPushButton, "keep-local").click()
        until("resolved", lambda: self.window.summary.text() == "1 unresolved conflict")
        self.assertIn("call Resolve [100 local]", self.fake.drain_calls())
        until("menu updated", lambda: "Resolve Conflicts (1)…" in self.labels())

    def test_daemon_comes_and_goes(self):
        other = Fake("nas", "/tmp/Nas")
        until("two profiles", lambda: len(self.daemons.profiles) == 2)
        until("submenus", lambda: self.labels()[:2] == ["nas — Up to date ▸", "work — Up to date ▸"])
        other.stop()
        until("one profile", lambda: len(self.daemons.profiles) == 1)
        until("flat menu", lambda: self.labels()[0] == "work — Up to date")

    def test_rebuilds_delete_old_submenus(self):
        other = Fake("nas", "/tmp/Nas")
        self.addCleanup(other.stop)
        self.fake.do("event upload d/report.txt")
        until("submenus", lambda: self.labels()[:2] == ["nas — Up to date ▸", "work — Up to date ▸"]
              and "Recent Activity ▸" in self.labels())

        # Two profile submenus and Recent Activity.
        for _ in range(50):
            self.tray._build(self.daemons.sorted())
        QCoreApplication.sendPostedEvents(None, QEvent.Type.DeferredDelete)
        self.assertEqual(len(self.tray.menu.findChildren(QMenu)), 3)

        # The submenus left after all that still work.
        self.assertEqual(self.sublabels("Recent Activity"), ["Uploaded d/report.txt — just now"])
        self.assertIn("Pause Syncing", self.sublabels("work — Up to date"))
        self.action("Pause Syncing", self.submenu("work — Up to date")).trigger()
        until("pause call", lambda: "call Pause [true]" in self.fake.drain_calls())
        until("paused", lambda: "Resume Syncing" in self.sublabels("work — Paused"))


if __name__ == "__main__":
    unittest.main()
