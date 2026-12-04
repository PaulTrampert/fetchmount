#!/usr/bin/python3
# S0 spike: is a StatusNotifierItem tray available, and does a PySide6 tray
# icon (the planned fetchmount-tray stack, §10.3) show up and take clicks?
import json, os, sys, dbus
from PySide6.QtGui import QIcon, QAction
from PySide6.QtWidgets import QApplication, QSystemTrayIcon, QMenu
from PySide6.QtCore import QTimer

res = {}
bus = dbus.SessionBus()
res["watcher_owned"] = bool(bus.name_has_owner("org.kde.StatusNotifierWatcher"))
if res["watcher_owned"]:
    w = bus.get_object("org.kde.StatusNotifierWatcher", "/StatusNotifierWatcher")
    get = lambda p: w.Get("org.kde.StatusNotifierWatcher", p, dbus_interface="org.freedesktop.DBus.Properties")
    res["host_registered"] = bool(get("IsStatusNotifierHostRegistered"))
app = QApplication(sys.argv)
res["qt_platform"] = app.platformName()
res["qt_tray_available"] = QSystemTrayIcon.isSystemTrayAvailable()
out = os.path.expanduser("~/tray-result.json")
def save():
    with open(out, "w") as f: json.dump(res, f, indent=1)
icon = QSystemTrayIcon(QIcon.fromTheme("folder-cloud", QIcon.fromTheme("weather-overcast")))
menu = QMenu(); 
for label in ("fetchmount: 2 profiles synced", "Pause syncing", "Conflicts (1)…"):
    a = QAction(label, menu); a.triggered.connect(lambda _=False, l=label: (res.setdefault("menu", []).append(l), save())); menu.addAction(a)
icon.setContextMenu(menu)
icon.activated.connect(lambda r: (res.setdefault("activated", []).append(int(r.value)), save()))
icon.setToolTip("fetchmount spike"); icon.show()
def after():
    if res["watcher_owned"]:
        w = bus.get_object("org.kde.StatusNotifierWatcher", "/StatusNotifierWatcher")
        res["registered_items"] = [str(x) for x in w.Get("org.kde.StatusNotifierWatcher", "RegisteredStatusNotifierItems",
                                                         dbus_interface="org.freedesktop.DBus.Properties")]
    save(); print(json.dumps(res, indent=1), flush=True)
QTimer.singleShot(2000, after)
QTimer.singleShot(int(sys.argv[1]) * 1000 if len(sys.argv) > 1 else 300000, app.quit)
app.exec(); save()
