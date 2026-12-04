"""The running fetchmount daemons, as seen on the session bus (PLAN.md §10.1).

Every profile's daemon owns org.fetchmount.Daemon.<profile>. This module finds
them, keeps each one's state current from its signals, and sends it the
user's requests. Calls are asynchronous so the tray never blocks on a busy
daemon.
"""

from __future__ import annotations

import logging
from typing import Callable

import dbus
from PySide6.QtCore import QObject, QTimer, Signal

from .state import Conflict, Event, Profile

PREFIX = "org.fetchmount.Daemon."
IFACE = "org.fetchmount.Daemon"
PATH = "/org/fetchmount/Daemon"

log = logging.getLogger("fetchmount-tray")


class Daemons(QObject):
    """Tracks the running daemons. `changed` fires after any state change."""

    changed = Signal()
    # A daemon started or stopped (its bus name came or went).
    appeared = Signal()
    # A call failed: (profile name, what was being done, error message).
    failed = Signal(str, str, str)

    # How long signals are collected before a profile is read again.
    SETTLE_MS = 250

    def __init__(self, bus: dbus.Bus, parent: QObject | None = None):
        super().__init__(parent)
        self.bus = bus
        self.profiles: dict[str, Profile] = {}  # by bus name
        self._owners: dict[str, str] = {}  # unique name -> bus name
        self._timers: dict[str, QTimer] = {}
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
