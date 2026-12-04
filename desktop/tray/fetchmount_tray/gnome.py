"""GNOME without the AppIndicator extension has no tray (S0 report §5).

Everything still works through notifications, the CLI and the file
manager; the tray app stays running to open the conflict view from
notifications, and says once how to get the icon.
"""

from __future__ import annotations

import dbus
from PySide6.QtCore import QSettings

HINT_KEY = "hinted_no_tray"


def hint_if_no_tray(bus: dbus.Bus) -> None:
    settings = QSettings("fetchmount", "fetchmount-tray")
    if settings.value(HINT_KEY, False, type=bool):
        return
    try:
        n = bus.get_object("org.freedesktop.Notifications", "/org/freedesktop/Notifications")
        n.Notify("fetchmount", dbus.UInt32(0), "fetchmount", "fetchmount is running",
                 "Your desktop has no system tray, so fetchmount can't show its status icon. "
                 "On GNOME, turn on the “AppIndicator and KStatusNotifierItem Support” extension "
                 "in the Extensions app. Sync notifications work either way.",
                 dbus.Array([], signature="s"), {"desktop-entry": "org.fetchmount.Tray"}, dbus.Int32(-1),
                 dbus_interface="org.freedesktop.Notifications")
    except dbus.DBusException:
        return
    settings.setValue(HINT_KEY, True)
