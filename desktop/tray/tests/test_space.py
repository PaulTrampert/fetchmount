"""The space view (space.py) against the fake daemon on a private session
bus, without a display. Run through run_tests.sh."""

import sys
import unittest

import dbus
import dbus.mainloop.glib

dbus.mainloop.glib.DBusGMainLoop(set_as_default=True)

from PySide6.QtCore import QItemSelectionModel, Qt  # noqa: E402
from PySide6.QtWidgets import QApplication, QMessageBox  # noqa: E402

from fetchmount_tray import space  # noqa: E402
from fetchmount_tray.daemons import Daemons  # noqa: E402
from test_tray import Fake, until  # noqa: E402

app = QApplication.instance() or QApplication(sys.argv[:1])
ROOT = "/tmp/Cloud"
GiB, MiB = 1 << 30, 1 << 20

# path dir size local pinned freeable pinned_missing files local_files last_access
TREE = [
    ("", 1, 10 * GiB, 3 * GiB, GiB, 2 * GiB, 0, 120, 12, 1700000000),
    ("Photos", 1, 4 * GiB, GiB, GiB, 0, 0, 100, 10, 1690000000),
    ("Photos/2025", 1, 3 * GiB, GiB, GiB, 0, 0, 60, 10, 1690000000),
    ("Photos/2024", 1, GiB, 0, 0, 0, 0, 40, 0, 0),
    ("docs", 1, 2 * GiB, 2 * GiB, 0, 2 * GiB - MiB, 0, 2, 2, 1700000000),
    ("docs/a.pdf", 0, 2 * GiB - MiB, 2 * GiB - MiB, 0, 2 * GiB - MiB, 0, 1, 1, 1700000000),
    ("docs/notes.txt", 0, MiB, MiB, 0, 0, 0, 1, 1, 1700000000),
    ("archive", 1, 4 * GiB, 0, 0, 0, 0, 18, 0, 0),
    ("empty.txt", 0, 0, 0, 0, 0, 0, 1, 0, 0),
]


def path(rel):
    return ROOT + ("/" + rel if rel else "")


class SpaceTest(unittest.TestCase):
    def setUp(self):
        self.fake = Fake("work", ROOT)
        self.addCleanup(self.fake.stop)
        for row in TREE:
            self.fake.do("usage " + (row[0] or "/") + " " + " ".join(str(v) for v in row[1:]))
            if row[0]:  # GetStatus answers only for paths with a status
                self.fake.do(f"status {row[0]} {'dir' if row[1] else 'local'}")
        self.fake.do("pinned Photos 1")
        self.daemons = Daemons(dbus.SessionBus())
        until("profile found", lambda: self.daemons.profiles)
        self.bus = next(iter(self.daemons.profiles))
        self.win = space.SpaceWindow(self.daemons, self.bus, ROOT, "work")
        self.addCleanup(self.win.close)

    def item(self, rel):
        return self.win.items.get(path(rel))

    def cells(self, rel):
        it = self.item(rel)
        parent = it.parent() or self.win.model.invisibleRootItem()
        return [parent.child(it.row(), c).text() for c in range(len(space.COLUMNS))]

    def shown(self, parent_rel):
        """Names under a folder, as the view shows them (filtered, sorted)."""
        idx = self.win.proxy.mapFromSource(self.item(parent_rel).index())
        m = self.win.proxy
        return [m.index(r, space.NAME, idx).data() for r in range(m.rowCount(idx))]

    def expand(self, rel):
        self.win.tree.expand(self.win.proxy.mapFromSource(self.item(rel).index()))
        until(f"{rel} loaded", lambda: self.item(rel).data(space.LOADED))

    def select(self, *rels):
        sm = self.win.tree.selectionModel()
        sm.clearSelection()
        for rel in rels:
            sm.select(self.win.proxy.mapFromSource(self.item(rel).index()),
                      QItemSelectionModel.SelectionFlag.Select | QItemSelectionModel.SelectionFlag.Rows)

    def test_tree(self):
        until("root", lambda: self.item("") is not None and self.item("docs") is not None)
        until("pins", lambda: self.item("Photos").data(space.PINNED))
        # Local only by default; largest on this device first.
        self.assertEqual(self.shown(""), ["docs", "Photos"])
        self.assertEqual(self.cells("")[:5], ["Cloud", "10 GiB", "3 GiB", "Partly", "Partly"])
        self.assertEqual(self.cells("Photos")[:6], ["Photos", "4 GiB", "1 GiB", "Partly", "Yes", ""])
        self.assertTrue(self.cells("Photos")[6].endswith(" ago"))
        self.assertEqual(self.cells("docs")[3:5], ["Yes", "No"])
        # Children load when the folder is opened; a pinned folder's are
        # pinned too.
        self.assertNotIn("call GetUsage [Photos true]", self.fake.drain_calls())
        self.assertIsNone(self.item("Photos/2025"))
        self.expand("Photos")
        until("pins below", lambda: self.item("Photos/2025").data(space.PINNED))
        self.assertEqual(self.shown("Photos"), ["2025"])
        self.expand("docs")
        self.assertEqual(self.cells("docs/a.pdf")[1:6], ["2 GiB", "2 GiB", "Yes", "No", "2 GiB"])
        # Sorting by name puts folders first.
        self.win.tree.sortByColumn(space.NAME, Qt.SortOrder.AscendingOrder)
        self.assertEqual(self.shown("docs"), ["a.pdf", "notes.txt"])

    def test_filters(self):
        until("root", lambda: self.item("docs") is not None)
        self.win.local_box.setChecked(False)
        until("cloud-only listed", lambda: self.item("archive") is not None)
        self.assertEqual(sorted(self.shown("")), ["Photos", "archive", "docs", "empty.txt"])
        self.assertEqual(self.cells("archive")[2:6], ["", "No", "No", ""])  # zeros blank
        self.assertEqual(self.cells("archive")[6], "unknown")
        self.win.pinned_box.setChecked(True)
        until("pins", lambda: self.item("Photos").data(space.PINNED))
        self.assertEqual(self.shown(""), ["Photos"])
        self.win.local_box.setChecked(True)
        until("cloud-only gone", lambda: self.item("archive") is None)
        self.assertEqual(self.shown(""), ["Photos"])
        self.win.pinned_box.setChecked(False)
        self.assertEqual(self.shown(""), ["docs", "Photos"])

    def test_actions(self):
        until("pins", lambda: self.item("Photos") is not None and self.item("Photos").data(space.PINNED))
        self.select("Photos")
        m = self.win.menu()
        pin, free = m.actions()
        self.assertEqual(pin.text(), "Unpin")
        self.assertTrue(free.isEnabled())
        self.fake.drain_calls()
        pin.trigger()
        until("unpinned", lambda: any(c.startswith("call Pin [Photos false]") for c in self.fake.drain_calls()))
        # The daemon's StatusChanged loads the folder again, and asks what
        # is pinned now.
        until("unpinned shown", lambda: not self.item("Photos").data(space.PINNED))
        self.assertEqual(self.cells("Photos")[4], "Partly")  # its pinned bytes, as the fake doesn't change them

        self.select("docs", "Photos")
        pin, free = self.win.menu().actions()
        self.assertEqual(pin.text(), "Pin")  # not all of it is pinned
        pin.trigger()
        until("pinned", lambda: any(c.startswith("call Pin [docs true]") for c in self.fake.drain_calls()))

        self.fake.do("kept docs/notes.txt changed")
        self.select("docs")
        self.win.menu().actions()[1].trigger()
        until("kept shown", lambda: self.win.findChild(QMessageBox, "kept") is not None)
        box = self.win.findChild(QMessageBox, "kept")
        self.assertEqual(box.text(), "notes.txt has changes not uploaded yet")
        self.assertIn("call Free [docs true]", self.fake.drain_calls())

    def test_nothing_local_free_disabled(self):
        self.win.local_box.setChecked(False)
        until("listed", lambda: self.item("archive") is not None)
        self.select("archive")
        self.assertFalse(self.win.menu().actions()[1].isEnabled())

    def test_change_reloads_parents(self):
        until("root", lambda: self.item("docs") is not None)
        self.expand("docs")
        self.fake.drain_calls()
        self.fake.do(f"usage docs/notes.txt 0 {MiB} 0 0 0 0 1 0 0")
        calls = []
        until("reloaded", lambda: calls.extend(self.fake.drain_calls()) or
              {"call GetUsage [docs true]", "call GetUsage [ true]"} <= set(calls))
        until("gone", lambda: self.item("docs/notes.txt") is None)


if __name__ == "__main__":
    unittest.main()
