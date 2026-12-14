"""What's using space (#131): a profile's folder tree, as QDirStat shows a
disk, but sized by what each item takes on this device, with whether it is
downloaded and always kept, and the actions that change that.

The tree loads one folder at a time (GetUsage, PLAN.md §10.1) as folders
are opened, and loads a folder again when the daemon says something below
it changed (StatusChanged).
"""

from __future__ import annotations

import datetime
import os

from PySide6.QtCore import QMimeDatabase, QModelIndex, QPoint, QSortFilterProxyModel, Qt, QTimer
from PySide6.QtGui import QAction, QIcon, QKeySequence, QStandardItem, QStandardItemModel
from PySide6.QtWidgets import (QAbstractItemView, QCheckBox, QHBoxLayout, QHeaderView, QLabel, QMenu, QMessageBox,
                               QTreeView, QVBoxLayout, QWidget)

from . import state
from .daemons import Daemons
from .state import NO, PARTLY, YES, Usage

COLUMNS = ["Name", "Size", "On This Device", "Downloaded", "Always Kept", "Freeable", "Last Used"]
NAME, SIZE, LOCAL, IS_LOCAL, IS_PINNED, FREEABLE, LAST_USED = range(len(COLUMNS))

# Item data roles, on the name column's item.
SORT = Qt.ItemDataRole.UserRole  # every column: the value sorted by
USAGE = Qt.ItemDataRole.UserRole + 1  # Usage
PINNED = Qt.ItemDataRole.UserRole + 2  # bool: pinned itself or through a folder above
LOADED = Qt.ItemDataRole.UserRole + 3  # bool: a folder's children are listed
PLACEHOLDER = Qt.ItemDataRole.UserRole + 4  # the "Loading…" row of a folder not opened yet

# How long StatusChanged signals are collected before folders load again.
SETTLE_MS = 300

STATE_ORDER = {YES: 2, PARTLY: 1, NO: 0, "": -1}

_mime = QMimeDatabase()


def file_icon(u: Usage) -> QIcon:
    if u.dir:
        return QIcon.fromTheme("folder")
    # By name only: reading the file's content would download it.
    m = _mime.mimeTypeForFile(u.name, QMimeDatabase.MatchMode.MatchExtension)
    return QIcon.fromTheme(m.iconName(), QIcon.fromTheme(m.genericIconName(), QIcon.fromTheme("text-x-generic")))


def under(path: str, folder: str) -> bool:
    return path == folder or path.startswith(folder.rstrip("/") + "/")


class Filter(QSortFilterProxyModel):
    """Sorts by each column's SORT value, and hides what the check boxes
    leave out. A folder passes when something in it does: its sizes count
    everything below it."""

    def __init__(self, parent=None):
        super().__init__(parent)
        self.local_only = True
        self.pinned_only = False
        self.setSortRole(SORT)

    def filterAcceptsRow(self, row: int, parent: QModelIndex) -> bool:
        if not parent.isValid():
            return True  # the profile's folder
        it = self.sourceModel().itemFromIndex(self.sourceModel().index(row, NAME, parent))
        if it is None or it.data(PLACEHOLDER):
            return True
        u: Usage | None = it.data(USAGE)
        if u is None:
            return True
        if self.local_only and not u.local:
            return False
        if self.pinned_only and u.pin_state(bool(it.data(PINNED))) == NO:
            return False
        return True

    def lessThan(self, a: QModelIndex, b: QModelIndex) -> bool:
        # Ties (most often 0 bytes on this device) by full size, then name.
        m = self.sourceModel()
        for col in (a.column(), SIZE, NAME):
            x, y = m.index(a.row(), col, a.parent()).data(SORT), m.index(b.row(), col, b.parent()).data(SORT)
            if x != y and x is not None and y is not None:
                return x < y
        return False

    def refilter(self) -> None:
        if hasattr(self, "endFilterChange"):  # Qt 6.10; invalidateFilter is deprecated there
            self.beginFilterChange()
            self.endFilterChange()
        else:
            self.invalidateFilter()


class SpaceWindow(QWidget):
    """One profile's space view. bus_name is its daemon's."""

    def __init__(self, daemons: Daemons, bus_name: str, root: str, title: str):
        super().__init__()
        self.daemons, self.bus_name, self.root = daemons, bus_name, root.rstrip("/") or "/"
        self.setObjectName(f"space:{title}")
        self.setWindowTitle(f"What's Using Space in {title} — fetchmount")
        self.setWindowIcon(QIcon.fromTheme("fetchmount"))
        self.resize(900, 560)
        self.items: dict[str, QStandardItem] = {}  # path -> its name item
        self._due: set[str] = set()  # folders to load again

        outer = QVBoxLayout(self)
        filters = QHBoxLayout()
        outer.addLayout(filters)
        self.local_box = QCheckBox("Only on this device")
        self.local_box.setObjectName("only-local")
        self.local_box.setToolTip("Leave out what is only in the cloud")
        self.local_box.setChecked(True)
        self.local_box.toggled.connect(self._local_toggled)
        filters.addWidget(self.local_box)
        self.pinned_box = QCheckBox("Only always kept")
        self.pinned_box.setObjectName("only-pinned")
        self.pinned_box.setToolTip("Leave out what can be freed up to make room")
        self.pinned_box.toggled.connect(self._pinned_toggled)
        filters.addWidget(self.pinned_box)
        filters.addStretch(1)

        self.model = QStandardItemModel(0, len(COLUMNS), self)
        self.model.setHorizontalHeaderLabels(COLUMNS)
        self.proxy = Filter(self)
        self.proxy.setSourceModel(self.model)
        self.tree = QTreeView()
        self.tree.setObjectName("space-tree")
        self.tree.setModel(self.proxy)
        self.tree.setSortingEnabled(True)
        self.tree.sortByColumn(LOCAL, Qt.SortOrder.DescendingOrder)
        self.tree.setUniformRowHeights(True)
        self.tree.setSelectionMode(QAbstractItemView.SelectionMode.ExtendedSelection)
        self.tree.setEditTriggers(QAbstractItemView.EditTrigger.NoEditTriggers)
        self.tree.setContextMenuPolicy(Qt.ContextMenuPolicy.CustomContextMenu)
        self.tree.customContextMenuRequested.connect(self._context_menu)
        self.tree.expanded.connect(self._expanded)
        head = self.tree.header()
        head.setStretchLastSection(False)
        head.setSectionResizeMode(NAME, QHeaderView.ResizeMode.Stretch)
        for c in range(1, len(COLUMNS)):
            head.setSectionResizeMode(c, QHeaderView.ResizeMode.ResizeToContents)
        outer.addWidget(self.tree, 1)
        self.tree.setFocus()
        self.message = QLabel()
        self.message.setObjectName("message")
        self.message.setWordWrap(True)
        self.message.hide()
        outer.addWidget(self.message)

        self.addAction(QAction(self, shortcut=QKeySequence.StandardKey.Close, triggered=self.close))
        self.addAction(QAction(self, shortcut=QKeySequence.StandardKey.Refresh, triggered=self.reload))

        self.settle = QTimer(self)
        self.settle.setSingleShot(True)
        self.settle.setInterval(SETTLE_MS)
        self.settle.timeout.connect(self._load_due)
        daemons.status_changed.connect(self._status_changed)

        self.load(self.root)

    def present(self) -> None:
        self.show()
        self.raise_()
        self.activateWindow()

    # -- loading -----------------------------------------------------------

    def reload(self) -> None:
        """Load every listed folder again."""
        for path, it in list(self.items.items()):
            if path == self.root or it.data(LOADED):
                self.load(path)

    def load(self, path: str) -> None:
        """Read a folder's totals and its children (GetUsage)."""
        self.daemons.usage(self.bus_name, path, self.proxy.local_only,
                           lambda me, kids: self._loaded(path, me, kids), self._failed)

    def _failed(self, msg: str) -> None:
        self.message.setText(f"Can't read what is using space: {msg}")
        self.message.show()

    def _loaded(self, path: str, me: Usage, kids: list[Usage]) -> None:
        self.message.hide()
        it = self.items.get(path)
        first = it is None
        if first:
            if path != self.root:
                return  # gone from the tree while loading
            it = self._new_row(self.model.invisibleRootItem(), me)
            it.setIcon(QIcon.fromTheme("folder-cloud", QIcon.fromTheme("folder")))
            it.setText(os.path.basename(self.root) or self.root)
        it.setData(True, LOADED)
        self._update_row(it, me)

        # Merge the children in, so that opened folders and the selection
        # stay as they are.
        want = {k.path: k for k in kids}
        for r in reversed(range(it.rowCount())):
            child = it.child(r, NAME)
            u = child.data(USAGE)
            if child.data(PLACEHOLDER) or u.path not in want:
                self._forget(child)
                it.removeRow(r)
        for k in kids:
            child = self.items.get(k.path)
            if child is None:
                child = self._new_row(it, k)
            else:
                self._update_row(child, k)
        self.proxy.refilter()
        if first:
            self.tree.expand(self.proxy.mapFromSource(it.index()))

        # Which are pinned. Only an item with pinned bytes below it can
        # be, or one with no bytes at all (an empty file or folder), whose
        # pinned bytes say nothing.
        ask = [path] + [k.path for k in kids if k.pinned or k.pinned_missing or not k.size]
        for k in kids:
            if k.path not in ask:
                self.items[k.path].setData(False, PINNED)
                self._update_row(self.items[k.path], k)
        self.daemons.pinned(self.bus_name, ask, lambda yes: self._pins(ask, yes))

    def _pins(self, asked: list[str], yes: set[str]) -> None:
        for p in asked:
            it = self.items.get(p)
            if it is not None:
                it.setData(p in yes, PINNED)
                self._update_row(it, it.data(USAGE))
        self.proxy.refilter()

    def _new_row(self, parent: QStandardItem, u: Usage) -> QStandardItem:
        row = [QStandardItem() for _ in COLUMNS]
        for c in (SIZE, LOCAL, FREEABLE, LAST_USED):
            row[c].setTextAlignment(Qt.AlignmentFlag.AlignRight | Qt.AlignmentFlag.AlignVCenter)
        name = row[NAME]
        name.setData(False, PINNED)
        name.setData(False, LOADED)
        name.setIcon(file_icon(u))
        # Filled in before it is added: the filter reads it then.
        self._update_row(name, u, row)
        parent.appendRow(row)
        self.items[u.path] = name
        return name

    def _update_row(self, name: QStandardItem, u: Usage, cells: list[QStandardItem] | None = None) -> None:
        if cells is None:
            parent = name.parent() or self.model.invisibleRootItem()
            cells = [parent.child(name.row(), c) for c in range(len(COLUMNS))]
        pin = u.pin_state(bool(name.data(PINNED)))
        # Nothing on this device, or nothing to free: blank, not "0 bytes",
        # so the sizes that matter stand out.
        loc = u.local_state()
        values = [
            (u.name, (not u.dir, u.name.lower())),
            (state.size_text(u.size), u.size),
            (state.size_text(u.local) if u.local else "", u.local),
            (loc, STATE_ORDER[loc]),
            (pin, STATE_ORDER[pin]),
            (state.size_text(u.freeable) if u.freeable else "", u.freeable),
            (state.last_used_text(u.last_access), u.last_access),
        ]
        if u.path != self.root:  # the root is named when it's added
            cells[NAME].setText(u.name)
        for c, (text, key) in enumerate(values):
            if c != NAME:
                cells[c].setText(text)
            # Sort keys of one type per column: folders before files by name.
            cells[c].setData(key if c != NAME else f"{int(key[0])}{key[1]}", SORT)
        cells[LAST_USED].setToolTip(datetime.datetime.fromtimestamp(u.last_access).strftime("%Y-%m-%d %H:%M")
                                    if u.last_access else "")
        cells[IS_PINNED].setToolTip(
            "Some files in it are always kept on this device, but new ones won't be" if pin == PARTLY else "")
        name.setData(u, USAGE)
        # A folder not opened yet gets a placeholder row, for its expander.
        if u.dir and not name.data(LOADED) and name.rowCount() == 0 and u.files:
            ph = QStandardItem("Loading…")
            ph.setData(True, PLACEHOLDER)
            ph.setEnabled(False)
            name.appendRow([ph] + [QStandardItem() for _ in COLUMNS[1:]])

    def _forget(self, it: QStandardItem) -> None:
        u = it.data(USAGE)
        if u is not None:
            for p in [p for p in self.items if under(p, u.path)]:
                del self.items[p]

    def _expanded(self, index: QModelIndex) -> None:
        it = self.model.itemFromIndex(self.proxy.mapToSource(index.siblingAtColumn(NAME)))
        if it is not None and not it.data(LOADED) and it.data(USAGE) is not None:
            self.load(it.data(USAGE).path)

    # -- staying current ---------------------------------------------------

    def _status_changed(self, bus_name: str, paths: list[str]) -> None:
        if bus_name != self.bus_name:
            return
        for p in paths:
            self.changed(p)

    def changed(self, path: str) -> None:
        """path may have changed: load again every listed folder that
        holds it, since each one's totals count it."""
        for folder, it in self.items.items():
            if (folder == self.root or it.data(LOADED)) and under(path, folder):
                self._due.add(folder)
        if self._due and not self.settle.isActive():
            self.settle.start()

    def _load_due(self) -> None:
        due, self._due = self._due, set()
        for p in due:
            if p in self.items:
                self.load(p)

    def _local_toggled(self, on: bool) -> None:
        self.proxy.local_only = on
        self.proxy.refilter()
        self.reload()  # cloud-only items are listed only when asked for

    def _pinned_toggled(self, on: bool) -> None:
        self.proxy.pinned_only = on
        self.proxy.refilter()

    # -- actions -----------------------------------------------------------

    def selected(self) -> list[QStandardItem]:
        out = []
        for i in self.tree.selectionModel().selectedRows(NAME):
            it = self.model.itemFromIndex(self.proxy.mapToSource(i))
            if it is not None and it.data(USAGE) is not None:
                out.append(it)
        return out

    def menu(self) -> QMenu | None:
        """The selection's menu: as the file managers' (Free Up Space,
        Always Keep on This Device, checked when all of it is)."""
        items = self.selected()
        p = self.daemons.profiles.get(self.bus_name)
        if not items or p is None:
            return None
        paths = [it.data(USAGE).path for it in items]
        m = QMenu(self)
        m.setObjectName("space-menu")
        all_pinned = all(it.data(PINNED) for it in items)
        keep = m.addAction(QIcon.fromTheme("emblem-fetchmount-pinned"), "Always Keep on This Device")
        keep.setObjectName("pin")
        keep.setCheckable(True)
        keep.setChecked(all_pinned)
        keep.setToolTip("Let these files be freed up to make room" if all_pinned else
                        "Download these files and keep them on this device")
        keep.triggered.connect(lambda: self.pin(paths, not all_pinned))
        free = m.addAction(QIcon.fromTheme("emblem-fetchmount-cloud-only"), "Free Up Space")
        free.setObjectName("free")
        free.setEnabled(any(it.data(USAGE).local for it in items))
        free.triggered.connect(lambda: self.free(paths))
        return m

    def _context_menu(self, pos: QPoint) -> None:
        m = self.menu()
        if m is None:
            return
        at = self.tree.indexAt(pos)
        if not at.isValid() or not self.tree.selectionModel().isSelected(at.siblingAtColumn(NAME)):
            # From the keyboard (the Menu key): at the current row.
            r = self.tree.visualRect(self.tree.currentIndex())
            pos = QPoint(r.left() + 24, r.bottom())
        m.popup(self.tree.viewport().mapToGlobal(pos))

    def pin(self, paths: list[str], on: bool) -> None:
        p = self.daemons.profiles.get(self.bus_name)
        if p is not None:
            self.daemons.pin(p, paths, on)
            for path in paths:
                self.changed(path)

    def free(self, paths: list[str]) -> None:
        p = self.daemons.profiles.get(self.bus_name)
        if p is None:
            return

        def done(kept: list[tuple[str, str]]) -> None:
            for path in paths:
                self.changed(path)
            if kept:
                box = QMessageBox(QMessageBox.Icon.Information, "Some files were kept on this device",
                                  state.kept_text(kept), QMessageBox.StandardButton.Ok, self)
                box.setObjectName("kept")
                box.open()

        self.daemons.free(p, paths, done)
