"""The status icon and its menu (PLAN.md §10.3).

On GNOME (AppIndicator extension) a left click opens the menu and never
reaches the app, so every action is in the menu, Open fetchmount (the
window) included. On Plasma a left click opens the window.
"""

from __future__ import annotations

import os

import dbus
from PySide6.QtCore import QObject, QUrl
from PySide6.QtGui import QAction, QDesktopServices, QIcon
from PySide6.QtWidgets import QMenu, QSystemTrayIcon

from . import state
from .conflicts import ConflictWindow
from .daemons import Daemons
from .state import Profile

RECENT = 10  # events in the Recent Activity menu


def show_in_file_manager(bus: dbus.Bus, path: str) -> None:
    """Select path in the file manager (its folder, if it is gone)."""
    if not os.path.exists(path):
        QDesktopServices.openUrl(QUrl.fromLocalFile(os.path.dirname(path)))
        return
    try:
        fm = bus.get_object("org.freedesktop.FileManager1", "/org/freedesktop/FileManager1")
        fm.ShowItems([QUrl.fromLocalFile(path).toString()], "", dbus_interface="org.freedesktop.FileManager1",
                     reply_handler=lambda: None, error_handler=lambda e: None)
    except dbus.DBusException:
        QDesktopServices.openUrl(QUrl.fromLocalFile(os.path.dirname(path)))


class Tray(QObject):
    def __init__(self, daemons: Daemons, conflicts: ConflictWindow, window=None, parent: QObject | None = None):
        super().__init__(parent)
        self.daemons = daemons
        self.conflicts = conflicts
        self.window = window  # the app's window (window.MainWindow)
        self.icon = QSystemTrayIcon(self)
        self.menu = QMenu()
        self.icon.setContextMenu(self.menu)
        self._submenus: list[QMenu] = []
        self.icon.activated.connect(self._activated)
        self.menu.aboutToShow.connect(daemons.check_view_online)
        self._shape: object = None
        daemons.changed.connect(self.update)
        daemons.failed.connect(self._failed)
        self.update()
        self.icon.show()

    # -- state -------------------------------------------------------------

    def update(self) -> None:
        profiles = self.daemons.sorted()
        name = state.tray_icon(profiles)
        self.icon.setIcon(QIcon.fromTheme(name, QIcon.fromTheme("fetchmount")))
        self.icon.setToolTip(state.tooltip(profiles))
        # Rebuilding an open menu closes or flickers it; only rebuild when
        # something in it changed.
        shape = self._menu_shape(profiles)
        if shape != self._shape:
            self._shape = shape
            self._build(profiles)

    def _menu_shape(self, profiles: list[Profile]) -> object:
        events = [(e.time, e.kind, e.path, e.to, e.error) for e in self._recent(profiles)]
        return ([(p.bus_name, p.name, state.profile_status(p), p.paused, p.offline, p.needs_signin, p.local,
                  p.view_online)
                 for p in profiles],
                sum(len(p.conflict_list) for p in profiles), events)

    def _recent(self, profiles: list[Profile]) -> list[state.Event]:
        evs = [e for p in profiles for e in p.events]
        evs.sort(key=lambda e: e.time, reverse=True)
        return evs[:RECENT]

    # -- menu --------------------------------------------------------------

    def _build(self, profiles: list[Profile]) -> None:
        m = self.menu
        # clear() deletes only the actions the menu owns. A submenu is a
        # child widget of the menu and owns its own menu action, so it would
        # outlive the rebuild, hidden; delete the old ones explicitly. Later,
        # not now: this may run from one of their actions' signals.
        for sub in self._submenus:
            sub.deleteLater()
        self._submenus = []
        m.clear()
        if self.window is not None:
            a = m.addAction(QIcon.fromTheme("fetchmount"), "Open fetchmount…")
            a.setObjectName("open-window")
            a.triggered.connect(self.window.present)
            m.addSeparator()
        if not profiles:
            m.addAction("No fetchmount folders are running").setEnabled(False)
        elif len(profiles) == 1:
            self._profile_items(m, profiles[0], header=True)
        else:
            for p in profiles:
                sub = self._submenu(f"{p.name} — {state.profile_status(p)}")
                self._profile_items(sub, p, header=False)
        n = sum(len(p.conflict_list) for p in profiles)
        recent = self._recent(profiles)
        if n or recent:
            m.addSeparator()
        if n:
            a = m.addAction(QIcon.fromTheme("emblem-fetchmount-conflict"), f"Resolve Conflicts ({n})…")
            a.triggered.connect(lambda: self.conflicts.present())
        if recent:
            sub = self._submenu("Recent Activity")
            roots = {p.bus_name: p.local for p in profiles}
            for e in recent:
                root = next((r for r in roots.values() if r and e.path.startswith(r.rstrip("/") + "/")), "")
                a = sub.addAction(f"{state.event_text(e, root)} — {state.ago(e.time)}")
                if e.error:
                    a.setIcon(QIcon.fromTheme("emblem-fetchmount-error"))
                target = e.to or e.path
                a.triggered.connect(lambda _=False, t=target: show_in_file_manager(self.daemons.bus, t))
        m.addSeparator()
        m.addAction("Quit").triggered.connect(self._quit)

    def _submenu(self, title: str) -> QMenu:
        # Made in Python rather than with addMenu(title): PySide isn't told
        # when Qt deletes a menu Qt made, and on PySide6 6.10 (Fedora 43)
        # the wrappers of such submenus were later marked deleted while the
        # menus were still alive, so deleteLater() on them raised.
        sub = QMenu(title, self.menu)
        self.menu.addMenu(sub)
        self._submenus.append(sub)
        return sub

    def _profile_items(self, m: QMenu, p: Profile, header: bool) -> None:
        if header:
            m.addAction(f"{p.name} — {state.profile_status(p)}").setEnabled(False)
        if p.needs_signin and self.window is not None:
            a = m.addAction(QIcon.fromTheme("dialog-password"), "Sign In Again…")
            a.triggered.connect(lambda _=False, n=p.name: self.window.sign_in(n))
        if p.local:
            a = m.addAction(QIcon.fromTheme("folder-open"), "Open Folder")
            a.triggered.connect(lambda _=False, d=p.local: QDesktopServices.openUrl(QUrl.fromLocalFile(d)))
        if p.local and p.view_online:
            a = m.addAction(QIcon.fromTheme("internet-web-browser"), "View Online")
            a.triggered.connect(lambda _=False, p=p: self.daemons.view_online(p))
        if not p.paused and not p.offline:
            m.addAction(QIcon.fromTheme("view-refresh"), "Sync Now").triggered.connect(
                lambda _=False, p=p: self.daemons.sync_now(p))
        if p.paused:
            m.addAction(QIcon.fromTheme("media-playback-start"), "Resume Syncing").triggered.connect(
                lambda _=False, p=p: self.daemons.pause(p, False))
        else:
            m.addAction(QIcon.fromTheme("media-playback-pause"), "Pause Syncing").triggered.connect(
                lambda _=False, p=p: self.daemons.pause(p, True))

    # -- events ------------------------------------------------------------

    def _activated(self, reason: QSystemTrayIcon.ActivationReason) -> None:
        if reason != QSystemTrayIcon.ActivationReason.Trigger:
            return
        if self.window is not None:
            self.window.present()
            return
        profiles = self.daemons.sorted()
        if any(p.conflict_list for p in profiles):
            self.conflicts.present()
        elif len(profiles) == 1 and profiles[0].local:
            QDesktopServices.openUrl(QUrl.fromLocalFile(profiles[0].local))

    def _failed(self, profile: str, what: str, msg: str) -> None:
        self.icon.showMessage(f"{what} failed ({profile})", msg, QSystemTrayIcon.MessageIcon.Warning, 8000)

    def _quit(self) -> None:
        from PySide6.QtWidgets import QApplication

        QApplication.quit()
