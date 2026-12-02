"""cloudfs-tray: status icon, conflict view and notifications hub for cloud-fs
(PLAN.md §10.3).

    cloudfs-tray               run (one instance per session)
    cloudfs-tray --conflicts   show the conflict view (starting the tray if needed)

The tray owns org.cloudfs.Tray on the session bus, with ShowConflicts(): the
daemon's conflict notifications call it when clicked.
"""

from __future__ import annotations

import argparse
import logging
import sys

import dbus
import dbus.mainloop.glib
import dbus.service

TRAY_NAME = "org.cloudfs.Tray"
TRAY_PATH = "/org/cloudfs/Tray"


class TrayService(dbus.service.Object):
    def __init__(self, bus: dbus.Bus, show_conflicts):
        super().__init__(bus, TRAY_PATH)
        self._show = show_conflicts

    @dbus.service.method(TRAY_NAME, in_signature="", out_signature="")
    def ShowConflicts(self):
        self._show()


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(prog="cloudfs-tray", description="cloud-fs status icon and conflict view")
    ap.add_argument("--conflicts", action="store_true", help="show the conflict view")
    ap.add_argument("-v", "--verbose", action="store_true")
    args = ap.parse_args(argv)
    logging.basicConfig(level=logging.DEBUG if args.verbose else logging.INFO,
                        format="cloudfs-tray: %(levelname)s %(message)s")

    # Before Qt starts: the bus is driven by GLib, which is Qt's event
    # dispatcher on Linux.
    dbus.mainloop.glib.DBusGMainLoop(set_as_default=True)
    bus = dbus.SessionBus()
    if bus.name_has_owner(TRAY_NAME):
        if args.conflicts:
            bus.get_object(TRAY_NAME, TRAY_PATH).ShowConflicts(dbus_interface=TRAY_NAME)
            return 0
        print("cloudfs-tray is already running", file=sys.stderr)
        return 0

    from PySide6.QtCore import QTimer
    from PySide6.QtWidgets import QApplication, QSystemTrayIcon

    from .conflicts import ConflictWindow
    from .daemons import Daemons
    from .gnome import hint_if_no_tray
    from .tray import Tray

    app = QApplication(sys.argv[:1])
    app.setApplicationName("cloudfs-tray")
    app.setApplicationDisplayName("cloud-fs")
    app.setDesktopFileName("org.cloudfs.Tray")
    app.setQuitOnLastWindowClosed(False)

    daemons = Daemons(bus)
    window = ConflictWindow(daemons)
    tray = Tray(daemons, window)
    _name = dbus.service.BusName(TRAY_NAME, bus, do_not_queue=True)  # kept alive by the reference
    _svc = TrayService(bus, window.present)
    if args.conflicts:
        QTimer.singleShot(0, window.present)
    if not QSystemTrayIcon.isSystemTrayAvailable():
        hint_if_no_tray(bus)
    rc = app.exec()
    del tray, _name, _svc
    return rc


if __name__ == "__main__":
    sys.exit(main())
