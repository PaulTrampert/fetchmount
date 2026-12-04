#!/usr/bin/python3
# S0 spike: freedesktop notification with actions (the conflict alert, §9).
# Prints server info/capabilities, sends the notification, then waits for
# ActionInvoked / NotificationClosed and writes the outcome to ~/notify-result.json.
import json, os, sys, dbus, dbus.mainloop.glib
from gi.repository import GLib

dbus.mainloop.glib.DBusGMainLoop(set_as_default=True)
bus = dbus.SessionBus()
n = dbus.Interface(bus.get_object("org.freedesktop.Notifications", "/org/freedesktop/Notifications"),
                   "org.freedesktop.Notifications")
info = {"server": [str(x) for x in n.GetServerInformation()],
        "capabilities": [str(c) for c in n.GetCapabilities()], "events": []}
print(json.dumps(info, indent=1), flush=True)
actions = ["default", "Show files", "keep-mine", "Keep mine", "keep-theirs", "Keep theirs", "keep-both", "Keep both"]
hints = {"urgency": dbus.Byte(1), "category": "transfer.error", "resident": True,
         "desktop-entry": "org.fetchmount.Tray"}
nid = n.Notify("fetchmount", 0, "dialog-warning", "Sync conflict: report.txt",
               "report.txt was changed here and on OneDrive.", actions, hints, 0)
info["id"] = int(nid)
out = os.path.expanduser("~/notify-result.json")
loop = GLib.MainLoop()
def save():
    with open(out, "w") as f: json.dump(info, f, indent=1)
def on_action(i, key):
    if i == nid: info["events"].append(["ActionInvoked", str(key)]); save(); print("action", key, flush=True)
def on_closed(i, reason):
    if i == nid: info["events"].append(["NotificationClosed", int(reason)]); save(); loop.quit()
bus.add_signal_receiver(on_action, "ActionInvoked", "org.freedesktop.Notifications")
bus.add_signal_receiver(on_closed, "NotificationClosed", "org.freedesktop.Notifications")
save()
GLib.timeout_add_seconds(int(sys.argv[1]) if len(sys.argv) > 1 else 300, loop.quit)
loop.run(); save()
