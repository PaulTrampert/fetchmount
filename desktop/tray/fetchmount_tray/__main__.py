"""fetchmount-tray: the fetchmount app: status icon, the window with the synced
folders, conflict view and notifications hub (PLAN.md §10.3, §14 M6).

    fetchmount-tray               run (one instance per session)
    fetchmount-tray --show        show the window (starting the app if needed)
    fetchmount-tray --conflicts   show the conflict view (starting the app if needed)

The app owns org.fetchmount.Tray on the session bus, with ShowWindow() and
ShowConflicts(): the daemon's notifications call them when clicked, and a
second start hands its request to the running one. D-Bus activation starts
the app for them when it isn't running.
"""

from __future__ import annotations

import argparse
import logging
import sys

import dbus
import dbus.mainloop.glib
import dbus.service

TRAY_NAME = "org.fetchmount.Tray"
TRAY_PATH = "/org/fetchmount/Tray"


class TrayService(dbus.service.Object):
    def __init__(self, bus: dbus.Bus, show_conflicts, show_window):
        super().__init__(bus, TRAY_PATH)
        self._show = show_conflicts
        self._window = show_window

    @dbus.service.method(TRAY_NAME, in_signature="", out_signature="")
    def ShowConflicts(self):
        self._show()

    @dbus.service.method(TRAY_NAME, in_signature="", out_signature="")
    def ShowWindow(self):
        self._window()


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(prog="fetchmount-tray", description="fetchmount status icon and conflict view")
    ap.add_argument("--conflicts", action="store_true", help="show the conflict view")
    ap.add_argument("--show", action="store_true", help="show the window with the synced folders")
    ap.add_argument("-v", "--verbose", action="store_true")
    args = ap.parse_args(argv)
    logging.basicConfig(level=logging.DEBUG if args.verbose else logging.INFO,
                        format="fetchmount-tray: %(levelname)s %(message)s")

    # Before Qt starts: the bus is driven by GLib, which is Qt's event
    # dispatcher on Linux.
    dbus.mainloop.glib.DBusGMainLoop(set_as_default=True)
    bus = dbus.SessionBus()
    if bus.name_has_owner(TRAY_NAME):
        if args.conflicts or args.show:
            method = "ShowConflicts" if args.conflicts else "ShowWindow"
            getattr(bus.get_object(TRAY_NAME, TRAY_PATH), method)(dbus_interface=TRAY_NAME)
            return 0
        print("fetchmount-tray is already running", file=sys.stderr)
        return 0

    from PySide6.QtCore import QTimer
    from PySide6.QtWidgets import QApplication, QSystemTrayIcon

    from .conflicts import ConflictWindow
    from .daemons import Daemons
    from .gnome import hint_if_no_tray
    from .tray import Tray
    from .window import MainWindow

    app = QApplication(sys.argv[:1])
    app.setApplicationName("fetchmount-tray")
    app.setApplicationDisplayName("fetchmount")
    app.setDesktopFileName("org.fetchmount.Tray")
    app.setQuitOnLastWindowClosed(False)

    daemons = Daemons(bus)
    conflicts = ConflictWindow(daemons)
    main_window = MainWindow(daemons, conflicts)
    tray = Tray(daemons, conflicts, main_window)
    _name = dbus.service.BusName(TRAY_NAME, bus, do_not_queue=True)  # kept alive by the reference
    _svc = TrayService(bus, conflicts.present, main_window.present)
    if args.conflicts:
        QTimer.singleShot(0, conflicts.present)
    elif args.show:
        QTimer.singleShot(0, main_window.present)
    if not QSystemTrayIcon.isSystemTrayAvailable():
        hint_if_no_tray(bus)
    rc = app.exec()
    del tray, _name, _svc
    return rc


if __name__ == "__main__":
    sys.exit(main())
