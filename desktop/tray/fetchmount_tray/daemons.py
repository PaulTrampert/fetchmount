"""The running fetchmount daemons, as seen on the session bus (PLAN.md §10.1).

Every profile's daemon owns org.fetchmount.Daemon.<profile>. This module finds
them, keeps each one's state current from its signals, and sends it the
user's requests. Calls are asynchronous so the tray never blocks on a busy
daemon.
"""

from __future__ import annotations

import logging
import os
import threading
from typing import Callable

import dbus
from PySide6.QtCore import QObject, Qt, QTimer, QUrl, Signal
from PySide6.QtGui import QDesktopServices

from .state import Conflict, Event, Profile, Usage, is_web_url

PREFIX = "org.fetchmount.Daemon."
IFACE = "org.fetchmount.Daemon"
PATH = "/org/fetchmount/Daemon"
# GetStatus flags (dbusapi.FlagPinned).
FLAG_PINNED = 2
# "1" on an item the service can show on its website (frontend/fuse).
VIEW_ONLINE_XATTR = "user.fetchmount.view-online"
# WebURL's timeout. The daemon gives the service 30 s (WebURLTimeout), more
# than D-Bus's default of 25: this one leaves the daemon time to say so.
WEB_URL_TIMEOUT = 45

log = logging.getLogger("fetchmount-tray")


class Daemons(QObject):
    """Tracks the running daemons. `changed` fires after any state change."""

    changed = Signal()
    # A daemon started or stopped (its bus name came or went).
    appeared = Signal()
    # A call failed: (profile name, what was being done, error message).
    failed = Signal(str, str, str)
    # A daemon's StatusChanged: (bus name, paths whose status may have
    # changed).
    status_changed = Signal(str, list)
    # A top-level folder's view-online xattr was read, in a thread:
    # (profile, its local folder then, whether it is offered).
    _view_online_read = Signal(object, str, bool)

    # How long signals are collected before a profile is read again.
    SETTLE_MS = 250

    def __init__(self, bus: dbus.Bus, parent: QObject | None = None):
        super().__init__(parent)
        self.bus = bus
        self.profiles: dict[str, Profile] = {}  # by bus name
        self._owners: dict[str, str] = {}  # unique name -> bus name
        self._timers: dict[str, QTimer] = {}
        # Mounts whose view-online xattr is being read, and whether to read
        # it again after that (by local folder).
        self._reading: dict[str, bool] = {}
        self._view_online_read.connect(self._got_view_online, Qt.ConnectionType.QueuedConnection)
        bus.add_signal_receiver(self._name_owner_changed, "NameOwnerChanged", "org.freedesktop.DBus",
                                "org.freedesktop.DBus", "/org/freedesktop/DBus")
        bus.add_signal_receiver(self._daemon_signal, dbus_interface=IFACE, path=PATH,
                                sender_keyword="sender", member_keyword="member")
        for name in bus.list_names():
            if str(name).startswith(PREFIX):
                self._add(str(name))

    def sorted(self) -> list[Profile]:
        return sorted(self.profiles.values(), key=lambda p: p.name or p.bus_name)

    # -- discovery --------------------------------------------------------

    def _add(self, bus_name: str) -> None:
        try:
            owner = str(self.bus.get_name_owner(bus_name))
        except dbus.DBusException:
            return
        self._owners[owner] = bus_name
        self.profiles[bus_name] = Profile(bus_name=bus_name, name=bus_name[len(PREFIX):])
        self.refresh(bus_name)
        self.appeared.emit()

    def _name_owner_changed(self, name: str, old: str, new: str) -> None:
        name = str(name)
        if not name.startswith(PREFIX):
            return
        self._owners.pop(str(old), None)
        if new:
            self._add(name)
        else:
            self.profiles.pop(name, None)
            timer = self._timers.pop(name, None)
            if timer:
                timer.stop()
            self.changed.emit()
            self.appeared.emit()

    def _daemon_signal(self, *args, sender: str = "", member: str = "") -> None:
        bus_name = self._owners.get(str(sender))
        if bus_name:
            self.schedule(bus_name)
            if member == "StatusChanged" and args:
                self.status_changed.emit(bus_name, [str(p) for p in args[0]])

    # -- reading state ----------------------------------------------------

    def schedule(self, bus_name: str) -> None:
        """Read the profile again soon; bursts of signals cause one read."""
        timer = self._timers.get(bus_name)
        if timer is None:
            timer = QTimer(self)
            timer.setSingleShot(True)
            timer.timeout.connect(lambda: self.refresh(bus_name))
            self._timers[bus_name] = timer
        if not timer.isActive():
            timer.start(self.SETTLE_MS)

    def _obj(self, bus_name: str):
        return self.bus.get_object(bus_name, PATH, introspect=False)

    def refresh(self, bus_name: str) -> None:
        """Read a profile's info, conflicts and activity."""
        obj = self._obj(bus_name)

        def got_info(info):
            p = self.profiles.get(bus_name)
            if p is None:
                return
            p.update({str(k): v for k, v in info.items()})
            self.changed.emit()
            self._read_view_online(p)

        def got_conflicts(cs):
            p = self.profiles.get(bus_name)
            if p is None:
                return
            p.conflict_list = [Conflict(int(c[0]), str(c[1]), str(c[2]), str(c[3]), int(c[4])) for c in cs]
            self.changed.emit()

        def got_activity(evs):
            p = self.profiles.get(bus_name)
            if p is None:
                return
            p.events = [Event(int(e[0]), str(e[1]), str(e[2]), str(e[3]), str(e[4])) for e in evs]
            self.changed.emit()

        def err(e):
            log.debug("reading %s: %s", bus_name, e)

        obj.GetProfileInfo(dbus_interface=IFACE, reply_handler=got_info, error_handler=err)
        obj.ListConflicts(dbus_interface=IFACE, reply_handler=got_conflicts, error_handler=err)
        obj.GetActivity(dbus_interface=IFACE, reply_handler=got_activity, error_handler=err)

    def check_view_online(self) -> None:
        """Look again whether the folders that have no View Online have it
        now: no signal says that a top-level folder's item ID has become
        known, though a first listing usually causes others."""
        for p in self.profiles.values():
            if not p.view_online:
                self._read_view_online(p)

    def _read_view_online(self, p: Profile) -> None:
        """Read whether p's top-level folder can be viewed online. In a
        thread, as reading from a mount that hangs would hang the app, and
        one at a time for each mount, so they don't pile up on it."""
        path = p.local
        if not path:
            return
        if path in self._reading:
            self._reading[path] = True
            return
        self._reading[path] = False

        def read() -> None:
            try:
                on = os.getxattr(path, VIEW_ONLINE_XATTR) == b"1"
            except OSError:  # not mounted, or an older daemon's mount
                on = False
            try:
                self._view_online_read.emit(p, path, on)
            except RuntimeError:  # the app is quitting
                pass

        threading.Thread(target=read, name="view-online", daemon=True).start()

    def _got_view_online(self, p: Profile, path: str, on: bool) -> None:
        again = self._reading.pop(path, False)
        current = self.profiles.get(p.bus_name)
        if current is p and p.view_online != on:
            p.view_online = on
            self.changed.emit()
        if again and current is not None:
            self._read_view_online(current)

    # -- requests ---------------------------------------------------------

    def _call(self, p: Profile, what: str, method: str, *args, done: Callable[[], None] | None = None) -> None:
        def ok(*_):
            if done:
                done()
            self.schedule(p.bus_name)

        def err(e):
            msg = e.get_dbus_message() if isinstance(e, dbus.DBusException) else str(e)
            log.warning("%s (%s): %s", what, p.name, msg)
            self.failed.emit(p.name, what, msg)

        # Refresh and Hydrate may take long: no timeout.
        getattr(self._obj(p.bus_name), method)(*args, dbus_interface=IFACE, reply_handler=ok, error_handler=err,
                                               timeout=7 * 86400)

    def pause(self, p: Profile, paused: bool) -> None:
        self._call(p, "Pausing" if paused else "Resuming", "Pause", dbus.Boolean(paused))

    def sync_now(self, p: Profile) -> None:
        self._call(p, "Checking for changes", "Refresh")

    def resolve(self, p: Profile, path: str, keep: str) -> None:
        self._call(p, "Resolving the conflict", "Resolve", path, keep)

    def pin(self, p: Profile, paths: list[str], on: bool) -> None:
        self._call(p, "Changing what is kept on this device", "Pin", dbus.Array(paths, signature="s"),
                   dbus.Boolean(on))

    def free(self, p: Profile, paths: list[str], done: Callable[[list[tuple[str, str]]], None]) -> None:
        """Free paths, unpinning them as the file managers' menus do;
        done gets the files kept, with why (state.KEPT_REASONS)."""
        def ok(_freed, kept):
            done([(str(k[0]), str(k[1])) for k in kept])
            self.schedule(p.bus_name)

        def err(e):
            msg = e.get_dbus_message() if isinstance(e, dbus.DBusException) else str(e)
            log.warning("Freeing up space (%s): %s", p.name, msg)
            self.failed.emit(p.name, "Freeing up space", msg)

        self._obj(p.bus_name).Free(dbus.Array(paths, signature="s"), dbus.Boolean(True), dbus_interface=IFACE,
                                   reply_handler=ok, error_handler=err, timeout=7 * 86400)

    def view_online(self, p: Profile, failed: Callable[[str], None] | None = None) -> None:
        """Open p's top-level folder on the service's website. The daemon
        asks the service for the address. failed gets the error message;
        without it, the `failed` signal does."""
        what = "Opening the online view"

        def fail(msg: str) -> None:
            log.warning("%s (%s): %s", what, p.name, msg)
            if failed is not None:
                failed(msg)
            else:
                self.failed.emit(p.name, what, msg)

        def ok(url) -> None:
            url = str(url)
            if not is_web_url(url):
                fail("not a web address: " + url)
            elif not QDesktopServices.openUrl(QUrl(url)):
                fail("no browser could be opened for " + url)

        def err(e) -> None:
            fail(e.get_dbus_message() if isinstance(e, dbus.DBusException) else str(e))

        try:
            obj = self._obj(p.bus_name)
        except dbus.DBusException as e:  # the daemon has stopped
            err(e)
            return
        obj.WebURL(p.local, dbus_interface=IFACE, reply_handler=ok, error_handler=err, timeout=WEB_URL_TIMEOUT)

    # -- queries for the space view ----------------------------------------

    def usage(self, bus_name: str, path: str, local_only: bool, done: Callable[[Usage, list[Usage]], None],
              failed: Callable[[str], None]) -> None:
        """GetUsage for path: done(self, children), or failed(message)."""
        def ok(me, kids):
            done(Usage.of(me), [Usage.of(k) for k in kids])

        def err(e):
            failed(e.get_dbus_message() if isinstance(e, dbus.DBusException) else str(e))

        try:
            obj = self._obj(bus_name)
        except dbus.DBusException as e:  # the daemon has stopped
            err(e)
            return
        obj.GetUsage(path, dbus.Boolean(local_only), dbus_interface=IFACE, reply_handler=ok, error_handler=err)

    def pinned(self, bus_name: str, paths: list[str], done: Callable[[set[str]], None]) -> None:
        """Which of paths are pinned, themselves or through a folder above
        them (GetStatus's pinned flag)."""
        def ok(st):
            done({str(k) for k, v in st.items() if int(v[1]) & FLAG_PINNED})

        def err(e):
            log.debug("GetStatus (%s): %s", bus_name, e)

        try:
            obj = self._obj(bus_name)
        except dbus.DBusException as e:  # the daemon has stopped
            err(e)
            return
        obj.GetStatus(dbus.Array(paths, signature="s"), dbus_interface=IFACE, reply_handler=ok, error_handler=err)
