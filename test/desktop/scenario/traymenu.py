#!/usr/bin/python3
"""Drive a tray icon's menu over D-Bus (StatusNotifierItem + dbusmenu), as
the panel would. Run with insession.

    traymenu.py info                 the fetchmount-tray item's icon and tooltip
    traymenu.py labels               its menu entries, submenus indented
    traymenu.py click <label>        activate an entry ("Parent > Child" for submenus)
    traymenu.py wait <label> [s]     wait until an entry exists (default 10 s)
    traymenu.py activate             a left click on the icon

Prefix matching: a label ending in "…*" matches entries starting with it.
"""

import sys
import time

import dbus

bus = dbus.SessionBus()
WATCHER = ("org.kde.StatusNotifierWatcher", "/StatusNotifierWatcher")
SNI = "org.kde.StatusNotifierItem"
MENU = "com.canonical.dbusmenu"


def our_item():
    """(bus name, object path) of fetchmount-tray's item."""
    w = bus.get_object(*WATCHER)
    items = w.Get("org.kde.StatusNotifierWatcher", "RegisteredStatusNotifierItems",
                  dbus_interface=dbus.PROPERTIES_IFACE)
    for it in items:
        it = str(it)
        # Plasma lists "<name>/<path>"; GNOME's AppIndicator extension
        # "<name>@/<path>".
        if "@/" in it:
            name, _, path = it.partition("@")
        else:
            name, _, path = it.partition("/")
            path = "/" + path if path else "/StatusNotifierItem"
        try:
            props = bus.get_object(name, path).GetAll(SNI, dbus_interface=dbus.PROPERTIES_IFACE)
        except (dbus.DBusException, ValueError):
            continue
        pid = bus.get_object("org.freedesktop.DBus", "/org/freedesktop/DBus").GetConnectionUnixProcessID(
            name, dbus_interface="org.freedesktop.DBus")
        try:
            cmd = open(f"/proc/{pid}/cmdline", "rb").read().replace(b"\0", b" ").decode()
        except OSError:
            cmd = ""
        if "fetchmount_tray" in cmd or "fetchmount-tray" in cmd or str(props.get("Id", "")).startswith("fetchmount"):
            return name, path, props
    return None


def layout(name, menu_path):
    m = bus.get_object(name, menu_path)
    # Ask the app to refresh its menu first, as a panel does before showing it.
    try:
        m.AboutToShow(0, dbus_interface=MENU)
    except dbus.DBusException:
        pass
    _, root = m.GetLayout(0, -1, ["label", "visible", "enabled", "type"], dbus_interface=MENU)
    return m, root


def entries(node, prefix="", depth=0):
    """Yield (id, full label, depth) for visible entries."""
    for child in node[2]:
        cid, props, _ = child
        if props.get("type") == "separator" or not props.get("visible", True):
            continue
        label = str(props.get("label", "")).replace("&", "")
        full = prefix + label
        yield int(cid), full, depth, bool(props.get("enabled", True))
        if child[2]:
            try:
                m.AboutToShow(cid, dbus_interface=MENU)  # noqa: F821 (set in main)
            except Exception:
                pass
            yield from entries(child, full + " > ", depth + 1)


def match(label, want):
    if want.endswith("…*"):
        return label.startswith(want[:-2])
    return label == want


def main(argv):
    global m
    found = our_item()
    if found is None:
        print("fetchmount-tray has no registered tray item", file=sys.stderr)
        return 1
    name, path, props = found
    cmd = argv[1]
    if cmd == "info":
        print("icon:", props.get("IconName", ""))
        tip = props.get("ToolTip")
        if tip:
            print("tooltip:", str(tip[2]), "|", str(tip[3]).replace("\n", " | "))
        print("status:", props.get("Status", ""))
        return 0
    if cmd == "activate":
        bus.get_object(name, path).Activate(0, 0, dbus_interface=SNI)
        return 0
    m, root = layout(name, str(props["Menu"]))
    if cmd == "labels":
        for _, label, depth, enabled in entries(root):
            print("  " * depth + label.split(" > ")[-1] + ("" if enabled else "  (disabled)"))
        return 0
    want = argv[2]
    if cmd == "wait":
        deadline = time.time() + (float(argv[3]) if len(argv) > 3 else 10)
        while time.time() < deadline:
            m, root = layout(name, str(props["Menu"]))
            if any(match(lbl, want) for _, lbl, _, _ in entries(root)):
                return 0
            time.sleep(0.3)
        print(f"timed out waiting for menu entry {want!r}", file=sys.stderr)
        return 1
    if cmd == "click":
        for cid, label, _, _ in entries(root):
            if match(label, want):
                m.Event(cid, "clicked", dbus.String("", variant_level=1), dbus.UInt32(0), dbus_interface=MENU)
                return 0
        print(f"no menu entry {want!r}", file=sys.stderr)
        return 1
    print("unknown command", cmd, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
