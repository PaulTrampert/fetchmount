#!/usr/bin/python3
"""AT-SPI helper for desktop scenarios (PLAN.md §13.1). Run with insession.

    atspi.py dump <app> [depth]            print the accessible tree
    atspi.py has <app> <role> <name>       exit 0 if a showing element exists
    atspi.py active <app>                  exit 0 if one of its windows has the keyboard focus
    atspi.py names <app> <role>            names of showing elements with that role
    atspi.py do <app> <role> <name>        run the element's first action (click, press, …)
    atspi.py wait <app> <role> <name> [s]  wait until it shows (default 10 s)
    atspi.py center <app> <role> <name>    print its centre "x y" (window-relative on Wayland)
    atspi.py select <app> <role> <name>    make it the only selected child of its parent, and focus it
    atspi.py focus <app> <role> <name>     give it the keyboard focus
    atspi.py settext <app> <role> <name> <text>  replace an editable element's text

<app> is the accessible application name (dolphin, fetchmount-tray, plasmashell…);
<role> is a role name as printed by dump ("menu item", "push button", …), or
"*" for any. <name> matches exactly, or as a prefix when it ends with "…*".
"""

import sys
import time

import pyatspi


def app(name):
    desktop = pyatspi.Registry.getDesktop(0)
    for a in desktop:
        if a is not None and a.name == name:
            return a
    return None


def showing(acc):
    try:
        return acc.getState().contains(pyatspi.STATE_SHOWING)
    except Exception:
        return False


def active(appname):
    """Whether one of the app's top-level windows is the focused one: where
    ydotool's keys go."""
    a = app(appname)
    if a is None:
        return False
    for w in a:
        try:
            if w.getState().contains(pyatspi.STATE_ACTIVE):
                return True
        except Exception:
            pass
    return False


def walk(acc, depth=0, limit=60):
    if acc is None or depth > limit:
        return
    yield acc, depth
    try:
        children = list(acc)
    except Exception:
        return
    for c in children:
        yield from walk(c, depth + 1, limit)


def matches(acc, role, name):
    try:
        r = acc.getRoleName()
        n = acc.name or ""
    except Exception:
        return False
    if role != "*" and r != role:
        return False
    if name.endswith("…*"):
        return n.startswith(name[:-2])
    return n == name


def find(appname, role, name):
    a = app(appname)
    if a is None:
        return None
    for acc, _ in walk(a):
        if matches(acc, role, name) and showing(acc):
            return acc
    return None


def main(argv):
    cmd, appname = argv[1], argv[2]
    if cmd == "dump":
        limit = int(argv[3]) if len(argv) > 3 else 60
        a = app(appname)
        if a is None:
            print("no such app; running:", [x.name for x in pyatspi.Registry.getDesktop(0) if x is not None])
            return 1
        for acc, d in walk(a, limit=limit):
            try:
                flag = "" if showing(acc) else "  (hidden)"
                print("  " * d + f"[{acc.getRoleName()}] {acc.name!r}{flag}")
            except Exception:
                pass
        return 0
    if cmd == "active":
        return 0 if active(appname) else 1
    role = argv[3]
    if cmd == "names":
        a = app(appname)
        for acc, _ in walk(a):
            if (role == "*" or acc.getRoleName() == role) and showing(acc):
                print(acc.name)
        return 0
    name = argv[4]
    if cmd == "has":
        return 0 if find(appname, role, name) else 1
    if cmd == "wait":
        deadline = time.time() + (float(argv[5]) if len(argv) > 5 else 10)
        while time.time() < deadline:
            if find(appname, role, name):
                return 0
            time.sleep(0.2)
        print(f"timed out waiting for [{role}] {name!r} in {appname}", file=sys.stderr)
        return 1
    acc = find(appname, role, name)
    if acc is None:
        print(f"no showing [{role}] {name!r} in {appname}", file=sys.stderr)
        return 1
    if cmd == "do":
        action = acc.queryAction()
        action.doAction(0)
        return 0
    if cmd == "select":
        parent = acc.parent
        try:
            t = parent.queryTable() if acc.getRoleName() == "table cell" else None
        except NotImplementedError:
            t = None  # GTK 4's column views (Nautilus): no Table interface
        if t is not None:
            # Qt's trees and tables: select the cell's row. (Selection's
            # child indexes count Qt's hidden header inconsistently.)
            row = t.getRowAtIndex(acc.getIndexInParent())
            for r in t.getSelectedRows():
                t.removeRowSelection(r)
            t.addRowSelection(row)
            if not t.isRowSelected(row):
                print(f"could not select {name!r}", file=sys.stderr)
                return 1
        else:
            sel = parent.querySelection()
            sel.clearSelection()
            sel.selectChild(acc.getIndexInParent())
        try:
            acc.queryComponent().grabFocus()
        except Exception:
            pass
        return 0
    if cmd == "focus":
        return 0 if acc.queryComponent().grabFocus() else 1
    if cmd == "settext":
        acc.queryEditableText().setTextContents(argv[5])
        return 0
    if cmd == "center":
        e = acc.queryComponent().getExtents(pyatspi.DESKTOP_COORDS)
        print(e.x + e.width // 2, e.y + e.height // 2)
        return 0
    print("unknown command", cmd, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
