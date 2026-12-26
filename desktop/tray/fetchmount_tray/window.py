"""The app's window (PLAN.md §14, M6): every profile ("folder") with its
remote and local folder, what needs attention, and the actions that deal
with it. Adding, editing and removing go through the fetchmount CLI (cli.py);
the running daemons' state comes over D-Bus (daemons.py), as for the tray.
"""

from __future__ import annotations

import json
import logging
import subprocess

from PySide6.QtCore import QPoint, QSize, Qt, QTimer, QUrl
from PySide6.QtGui import QAction, QDesktopServices, QIcon, QKeySequence, QPainter, QPixmap
from PySide6.QtWidgets import (QDialog, QDialogButtonBox, QFrame, QHBoxLayout, QLabel, QMenu, QMessageBox,
                               QPlainTextEdit, QPushButton, QScrollArea, QSizePolicy, QToolButton, QVBoxLayout,
                               QWidget)

from . import cli, providers, state
from .conflicts import ConflictWindow
from .daemons import Daemons
from .space import SpaceWindow
from .state import Folder, Problem

log = logging.getLogger("fetchmount-tray")


def _changes(old: list[str], new: list[str]) -> str:
    """What differs between two render shapes, for the debug log."""
    if len(old) != len(new):
        return f"{len(old)} -> {len(new)} entries"
    out = []

    def walk(a, b, path):
        if isinstance(a, dict) and isinstance(b, dict):
            for k in sorted(set(a) | set(b)):
                walk(a.get(k), b.get(k), f"{path}.{k}")
        elif isinstance(a, list) and isinstance(b, list) and len(a) == len(b):
            for i, (x, y) in enumerate(zip(a, b)):
                walk(x, y, f"{path}[{i}]")
        elif a != b:
            out.append(f"{path}: {a!r} -> {b!r}")

    for i, (o, n) in enumerate(zip(old, new)):
        if o != n:
            try:
                walk(json.loads(o), json.loads(n), f"#{i}")
            except ValueError:
                out.append(f"#{i}: {o} -> {n}")
    return "; ".join(out)

# How often the profile list is read again while the window is shown: unit
# states (failed, restarting) change without a D-Bus signal we watch.
POLL_MS = 5000

PROBLEM_ICONS = {"error": "dialog-error", "warning": "dialog-warning", "info": "dialog-information"}
# Problem lines take Breeze's negative and neutral text colours, readable on
# light and dark backgrounds alike; info keeps the theme's text colour.
PROBLEM_COLOURS = {"error": "#da4453", "warning": "#f67400"}
# The emblem on a folder's icon: its most urgent problem.
EMBLEMS = {"failed": "emblem-fetchmount-error", "signin": "emblem-fetchmount-error",
           "conflicts": "emblem-fetchmount-conflict", "errors": "emblem-fetchmount-error", "offline": "dialog-warning"}
ACTION_LABELS = {"sync": "Sync Now", "start": "Start", "log": "Show Log", "signin": "Sign In Again…", "resolve": "Resolve Conflicts…",
                 "activity": "Show Activity"}


def with_emblem(pix: QPixmap, emblem: str) -> QPixmap:
    """pix with an emblem in its bottom-right corner, at half its size."""
    out = QPixmap(pix)
    size = pix.deviceIndependentSize().toSize()
    e = icon(emblem, "dialog-warning").pixmap(size / 2)
    p = QPainter(out)
    p.drawPixmap(size.width() - size.width() // 2, size.height() - size.height() // 2, e)
    p.end()
    return out


def icon(name: str, fallback: str = "fetchmount") -> QIcon:
    return QIcon.fromTheme(name, QIcon.fromTheme(fallback))


class ProblemLine(QWidget):
    """A problem, as a line of the folder's row: icon and text. Its action
    is a button of the row."""

    def __init__(self, p: Problem, parent: QWidget | None = None):
        super().__init__(parent)
        self.setObjectName(f"problem-{p.kind}")
        lay = QHBoxLayout(self)
        lay.setContentsMargins(0, 0, 0, 0)
        pic = QLabel()
        pic.setPixmap(icon(PROBLEM_ICONS[p.severity]).pixmap(QSize(16, 16)))
        lay.addWidget(pic, 0, Qt.AlignmentFlag.AlignTop)
        text = QLabel(p.text)
        text.setWordWrap(True)
        text.setAccessibleName(p.text)
        if p.severity in PROBLEM_COLOURS:
            text.setStyleSheet(f"color: {PROBLEM_COLOURS[p.severity]};")
        lay.addWidget(text, 1)


class WrapLabel(QLabel):
    """A line of text that wraps only when there is no room for it. A plain
    word-wrapped QLabel asks for about half a long line's width, and wraps
    it with room to spare."""

    def __init__(self, text: str, parent: QWidget | None = None):
        super().__init__(text, parent)
        self.setWordWrap(True)

    def sizeHint(self) -> QSize:
        line = self.fontMetrics().size(Qt.TextFlag.TextSingleLine, self.text())
        return QSize(line.width() + 2, line.height())


def shown(f: Folder, busy: bool) -> dict:
    """What a folder's row shows or bases its actions on (FolderRow): the
    window rebuilds the rows only when this changes. Not the raw row: the
    daemon's details in it (file counts, sizes, connectivity) change on
    their own, and a rebuild closes an open menu."""
    prov = providers.for_remote(str(f.row.get("remote_type", "")), str(f.row.get("vendor", "")))
    label = prov.label if prov else ""
    local = str(f.row.get("local", ""))
    return {
        "name": f.name, "status": f.status(), "usage": f.usage(),
        # The emblem and the row's buttons follow from the problems.
        "problems": [(p.kind, p.severity, p.text, p.actions) for p in f.problems(label)],
        "where": f"{f.account(label)} · {f.remote_path}  →  {state.home_path(local)}",
        "provider": prov.id if prov else None, "remote_name": f.remote_name,
        "running": f.running, "local": local,
        "systemd": bool(f.row.get("systemd")), "at_login": bool(f.row.get("at_login")),
        "active": f.row.get("active"),
        "live": f.live and (f.live.paused, f.live.offline, f.live.local, f.live.view_online),
        "busy": busy,
    }


class FolderRow(QFrame):
    """One profile. What it shows must be in shown(), or a change to it
    doesn't reach the window."""

    def __init__(self, win: "MainWindow", f: Folder, parent: QWidget | None = None):
        super().__init__(parent)
        self.win, self.f = win, f
        self.setObjectName(f"folder:{f.name}")
        self.setFrameShape(QFrame.Shape.StyledPanel)
        self.setAccessibleName(f.name)
        outer = QVBoxLayout(self)
        top = QHBoxLayout()
        outer.addLayout(top)

        prov = providers.for_remote(str(f.row.get("remote_type", "")), str(f.row.get("vendor", "")))
        self.provider = prov
        problems = f.problems(prov.label if prov else "")
        pic = QLabel()
        pix = icon(prov.icon if prov else "folder-cloud").pixmap(QSize(40, 40))
        marked = next((p for p in problems if p.kind in EMBLEMS), None)
        if marked is not None:
            # The folder is marked, as the file manager marks files.
            pix = with_emblem(pix, EMBLEMS[marked.kind])
        pic.setPixmap(pix)
        top.addWidget(pic, 0, Qt.AlignmentFlag.AlignTop)

        text = QVBoxLayout()
        top.addLayout(text, 1)
        title = QLabel(f"<b>{f.name}</b>")
        title.setTextFormat(Qt.TextFormat.RichText)
        title.setAccessibleName(f.name)
        text.addWidget(title)
        status = QLabel(f.status())
        status.setObjectName("status")
        text.addWidget(status)
        if f.usage():
            line = QHBoxLayout()
            text.addLayout(line)
            # It wraps rather than make the row, with its buttons, wider
            # than the window: with a limit set it is a long line.
            usage = WrapLabel(f.usage())
            usage.setObjectName("usage")
            line.addWidget(usage)
            if f.live is not None and f.live.local:
                # What makes up that space: the space view needs the
                # daemon, as GetUsage reads its database, and the folder,
                # which comes with the daemon's first GetProfileInfo.
                space = QPushButton("What's Using Space…")
                space.setObjectName("space")
                # A link, as the theme draws links: a button would make the
                # line taller than the status line above it.
                space.setStyleSheet("QPushButton { color: palette(link); border: none; padding: 0; }"
                                    "QPushButton:hover { text-decoration: underline; }")
                space.setCursor(Qt.CursorShape.PointingHandCursor)
                space.clicked.connect(lambda: self.act("space"))
                line.addWidget(space)
            line.addStretch(1)
        for p in problems:
            text.addWidget(ProblemLine(p))
        where = QLabel(f"{f.account(prov.label if prov else '')} · {f.remote_path}  →  "
                       f"{state.home_path(str(f.row.get('local', '')))}")
        where.setObjectName("where")
        where.setWordWrap(True)
        where.setEnabled(False)  # the theme's secondary text colour
        text.addWidget(where)

        # Each problem's first action is a button of the row (the others,
        # such as Show Log, are in its menu).
        for a in dict.fromkeys(p.actions[0] for p in problems if p.actions):
            b = QPushButton(ACTION_LABELS[a])
            b.setObjectName(f"action:{a}")
            b.clicked.connect(lambda _=False, a=a: self.act(a))
            top.addWidget(b, 0, Qt.AlignmentFlag.AlignTop)
        if f.running and f.row.get("local"):
            b = QPushButton(icon("folder-open"), "Open Folder")
            b.setObjectName("open-folder")
            b.clicked.connect(lambda: QDesktopServices.openUrl(QUrl.fromLocalFile(str(f.row["local"]))))
            top.addWidget(b, 0, Qt.AlignmentFlag.AlignTop)
        if f.live is not None and f.live.local and f.live.view_online:
            b = QPushButton(icon("internet-web-browser"), "View Online")
            b.setObjectName("view-online")
            b.setToolTip("Open the folder on the service's website")
            b.clicked.connect(lambda: self.act("view-online"))
            top.addWidget(b, 0, Qt.AlignmentFlag.AlignTop)
        more = QToolButton()
        more.setObjectName("more")
        more.setIcon(icon("application-menu", "open-menu"))
        more.setToolTip("More actions")
        more.setAccessibleName(f"More actions for {f.name}")
        more.setAutoRaise(True)
        # popup(), not setMenu(): a tool button's own menu runs a nested
        # event loop, and an accessibility tool pressing it waits until the
        # menu closes.
        self.more_menu = self._menu()
        self.more_menu.aboutToHide.connect(win.menu_closed)
        more.clicked.connect(lambda: self.more_menu.popup(more.mapToGlobal(QPoint(0, more.height()))))
        top.addWidget(more, 0, Qt.AlignmentFlag.AlignTop)

    def _menu(self) -> QMenu:
        f, m = self.f, QMenu(self)
        live = f.live
        if live is not None:
            if not live.paused and not live.offline:
                m.addAction(icon("view-refresh"), "Sync Now", lambda: self.win.daemons.sync_now(live))
            if live.paused:
                m.addAction(icon("media-playback-start"), "Resume Syncing", lambda: self.win.daemons.pause(live, False))
            else:
                m.addAction(icon("media-playback-pause"), "Pause Syncing", lambda: self.win.daemons.pause(live, True))
            m.addSeparator()
        if f.row.get("systemd"):
            running = f.running or f.row.get("active") in ("active", "activating")
            if running:
                m.addAction(icon("media-playback-stop"), "Stop", lambda: self.act("stop"))
            else:
                m.addAction(icon("media-playback-start"), "Start", lambda: self.act("start"))
            login = QAction("Start at Login", m)
            login.setCheckable(True)
            login.setChecked(bool(f.row.get("at_login")))
            login.toggled.connect(lambda on: self.act("login-on" if on else "login-off"))
            m.addAction(login)
            m.addAction(icon("text-x-log", "utilities-log-viewer"), "Show Log", lambda: self.act("log"))
        # Running or not: the CLI writes the folder's icon either way.
        m.addAction(icon("folder-cloud", "folder"), "Reset Folder Icon", lambda: self.act("reset-icon"))
        m.addSeparator()
        if self.provider is not None and self.f.remote_name:
            if self.provider.oauth:
                m.addAction(icon("dialog-password"), "Sign In Again…", lambda: self.act("signin"))
            m.addAction(icon("document-edit"), "Edit Connection…", lambda: self.act("edit"))
            m.addSeparator()
        m.addAction(icon("edit-delete", "list-remove"), "Remove…", lambda: self.act("remove"))
        return m

    def act(self, what: str) -> None:
        self.win.act(self.f, self.provider, what)


class LogDialog(QDialog):
    """The end of a profile's daemon log (its journal)."""

    def __init__(self, profile: str, parent: QWidget | None = None):
        super().__init__(parent)
        self.setWindowTitle(f"Log of {profile} — fetchmount")
        self.resize(760, 420)
        lay = QVBoxLayout(self)
        text = QPlainTextEdit()
        text.setReadOnly(True)
        text.setLineWrapMode(QPlainTextEdit.LineWrapMode.NoWrap)
        try:
            out = subprocess.run(["journalctl", "--user", "-u", f"fetchmountd@{profile}.service", "-n", "200",
                                  "-o", "short-iso", "--no-pager"], capture_output=True, text=True, timeout=10)
            log = out.stdout.strip() or out.stderr.strip()
        except (OSError, subprocess.SubprocessError) as e:
            log = f"Can't read the log: {e}"
        text.setPlainText(log or "Nothing logged yet.")
        text.moveCursor(text.textCursor().MoveOperation.End)
        lay.addWidget(text)
        buttons = QDialogButtonBox(QDialogButtonBox.StandardButton.Close)
        buttons.rejected.connect(self.reject)
        lay.addWidget(buttons)


class ActivityDialog(QDialog):
    """A profile's recent transfers, failed ones first."""

    def __init__(self, live: state.Profile, parent: QWidget | None = None):
        super().__init__(parent)
        self.setWindowTitle(f"Activity of {live.name} — fetchmount")
        self.resize(640, 400)
        lay = QVBoxLayout(self)
        evs = sorted(live.events, key=lambda e: (not e.error, -e.time))
        text = QPlainTextEdit()
        text.setReadOnly(True)
        lines = []
        for e in evs:
            lines.append(f"{state.event_text(e, live.local)} — {state.ago(e.time)}")
            if e.error:
                lines.append(f"    {e.error}")
        text.setPlainText("\n".join(lines) or "Nothing has happened yet.")
        lay.addWidget(text)
        buttons = QDialogButtonBox(QDialogButtonBox.StandardButton.Close)
        buttons.rejected.connect(self.reject)
        lay.addWidget(buttons)


class MainWindow(QWidget):
    def __init__(self, daemons: Daemons, conflicts: ConflictWindow):
        super().__init__()
        self.daemons, self.conflicts = daemons, conflicts
        self.rows: list[dict] = []
        self.loaded = False
        self.busy: set[str] = set()  # profiles with a start/stop/remove running
        self._listing: cli.Run | None = None
        self._again = False
        self._shape: object = None
        self._rows: list[FolderRow] = []
        self._render_due = False  # a render waits for a row's menu to close
        self._pending_signin = ""
        self.dialog: QDialog | None = None  # the dialog open over the window
        self.spaces: dict[str, SpaceWindow] = {}  # space views, by daemon bus name
        self.setObjectName("fetchmount-window")
        self.setWindowTitle("fetchmount")
        self.setWindowIcon(QIcon.fromTheme("fetchmount"))
        self.resize(720, 480)

        outer = QVBoxLayout(self)
        head = QHBoxLayout()
        outer.addLayout(head)
        title = QLabel("<h2>Synced folders</h2>")
        title.setTextFormat(Qt.TextFormat.RichText)
        head.addWidget(title, 1)
        self.add_button = QPushButton(icon("list-add"), "Add Folder…")
        self.add_button.setObjectName("add")
        self.add_button.clicked.connect(self.add)
        head.addWidget(self.add_button)
        # The window's main menu, as GNOME and KDE apps have one at the
        # top right. About fetchmount has the Diagnostics report as a tab
        # (#123).
        self.main_menu = QMenu(self)
        self.main_menu.setObjectName("main-menu")
        about = self.main_menu.addAction(icon("help-about"), "About fetchmount", self.about)
        about.setObjectName("about")
        menu_button = QToolButton()
        menu_button.setObjectName("main-menu-button")
        menu_button.setIcon(icon("application-menu", "open-menu"))
        menu_button.setToolTip("Main menu")
        menu_button.setAccessibleName("Main menu")
        menu_button.setAutoRaise(True)
        # popup(), not setMenu(), as for the rows' menus.
        menu_button.clicked.connect(
            lambda: self.main_menu.popup(menu_button.mapToGlobal(QPoint(0, menu_button.height()))))
        head.addWidget(menu_button)

        self.scroll = QScrollArea()
        self.scroll.setWidgetResizable(True)
        self.scroll.setFrameShape(QFrame.Shape.NoFrame)
        outer.addWidget(self.scroll, 1)
        self.message = QLabel()
        self.message.setObjectName("message")
        self.message.setWordWrap(True)
        self.message.hide()
        outer.addWidget(self.message)

        self.addAction(QAction(self, shortcut=QKeySequence.StandardKey.Close, triggered=self.close))
        self.addAction(QAction(self, shortcut=QKeySequence.StandardKey.Refresh, triggered=self.reload))

        self.poll = QTimer(self)
        self.poll.setInterval(POLL_MS)
        self.poll.timeout.connect(self.reload)
        daemons.changed.connect(self.render)
        daemons.appeared.connect(self.reload)
        self.render()

    # -- showing -----------------------------------------------------------

    def present(self) -> None:
        self.reload()
        self.show()
        self.setWindowState(self.windowState() & ~Qt.WindowState.WindowMinimized)
        self.raise_()
        self.activateWindow()

    def showEvent(self, e) -> None:
        self.poll.start()
        super().showEvent(e)

    def hideEvent(self, e) -> None:
        self.poll.stop()
        super().hideEvent(e)

    def reload(self) -> None:
        """Read the profiles again (fetchmount profile list --json)."""
        self.daemons.check_view_online()
        if self._listing is not None:
            self._again = True
            return

        def done(ok: bool, out: str, err: str) -> None:
            self._listing = None
            if ok:
                try:
                    self.rows = json.loads(out) or []
                    self.loaded = True
                    self.show_message("")
                except ValueError:
                    self.show_message("fetchmount printed something unexpected; see the log.")
            else:
                self.show_message(cli.error_text(err))
            self.render()
            if self._pending_signin and self.loaded:
                QTimer.singleShot(0, self._start_pending)
            if self._again:
                self._again = False
                self.reload()

        self._listing = cli.run(["profile", "list", "--json"], done, self)

    def show_message(self, text: str) -> None:
        self.message.setText(text)
        self.message.setVisible(bool(text))

    def folders(self) -> list[Folder]:
        return state.folders(self.rows, self.daemons.profiles)

    def render(self) -> None:
        fs = self.folders()
        # Rebuild only when something shown changed: a rebuild closes an
        # open menu.
        shape = [json.dumps(shown(f, f.name in self.busy), sort_keys=True, default=str) for f in fs]
        shape += [str(self.loaded)]
        if shape == self._shape:
            return
        if any(r.more_menu.isVisible() for r in self._rows):
            # Not under the user's pointer: the rows are rebuilt once the
            # menu closes (menu_closed).
            self._render_due = True
            return
        self._render_due = False
        if log.isEnabledFor(logging.DEBUG) and self._shape:
            # What changed: a rebuild closes an open menu.
            log.debug("rows rebuilt: %s", _changes(self._shape, shape))
        self._shape = shape
        box = QWidget()
        lay = QVBoxLayout(box)
        lay.setContentsMargins(0, 0, 0, 0)
        if not fs and self.loaded:
            empty = QLabel("<p><b>No synced folders yet.</b></p><p>Add one to see a cloud service or a server "
                           "as a folder on this computer: everything shows straight away, and files download "
                           "when you open them.</p>")
            empty.setObjectName("empty")
            empty.setTextFormat(Qt.TextFormat.RichText)
            empty.setWordWrap(True)
            empty.setAlignment(Qt.AlignmentFlag.AlignCenter)
            lay.addStretch(1)
            lay.addWidget(empty)
            b = QPushButton(icon("list-add"), "Add Folder…")
            b.setObjectName("add-empty")
            b.clicked.connect(self.add)
            b.setSizePolicy(QSizePolicy.Policy.Fixed, QSizePolicy.Policy.Fixed)
            lay.addWidget(b, 0, Qt.AlignmentFlag.AlignHCenter)
        self._rows = []
        for f in fs:
            row = FolderRow(self, f)
            row.setEnabled(f.name not in self.busy)
            lay.addWidget(row)
            self._rows.append(row)
        lay.addStretch(1)
        self.scroll.setWidget(box)

    def menu_closed(self) -> None:
        """A row's menu is closing: do the render it held back. Later, so
        that the action picked from it runs first, on the rows it was
        picked from."""
        if self._render_due:
            QTimer.singleShot(0, self.render)

    # -- actions -----------------------------------------------------------

    def act(self, f: Folder, prov: providers.Provider | None, what: str) -> None:
        if what in ("start", "stop"):
            self._unit(f, [what, f.name], "Starting" if what == "start" else "Stopping")
        elif what in ("login-on", "login-off"):
            self._unit(f, ["enable" if what == "login-on" else "disable", f.name], "Changing start at login")
        elif what == "log":
            self.open_dialog(LogDialog(f.name, self))
        elif what == "reset-icon":
            # Quick, and nothing in the row changes: no busy state.
            def done(ok: bool, out: str, err: str) -> None:
                if not ok:
                    self.error(f"Resetting the folder icon of {f.name} failed", cli.error_text(err))

            cli.run(["folder-icon", "reset", f.name], done, self)
        elif what == "resolve":
            self.conflicts.present(f.live.bus_name if f.live is not None else None)
        elif what == "sync" and f.live is not None:
            self.daemons.sync_now(f.live)
        elif what == "activity" and f.live is not None:
            self.open_dialog(ActivityDialog(f.live, self))
        elif what == "space" and f.live is not None and f.live.local:
            self.space(f.live)
        elif what == "view-online" and f.live is not None:
            self.daemons.view_online(
                f.live, lambda msg: self.error(f"Opening the online view of {f.name} failed", msg))
        elif what == "signin":
            from .edit import sign_in_again
            sign_in_again(self, f, prov)
        elif what == "edit" and prov is not None:
            from .edit import EditDialog
            self.open_dialog(EditDialog(self, f, prov))
        elif what == "remove":
            from .edit import RemoveDialog
            self.open_dialog(RemoveDialog(self, f))

    def space(self, live: state.Profile) -> SpaceWindow:
        """The profile's space view: one window per profile, shown again
        (and read again) when it is open already."""
        w = self.spaces.get(live.bus_name)
        if w is None:
            w = self.spaces[live.bus_name] = SpaceWindow(self.daemons, live.bus_name, live.local, live.name)
        else:
            w.reload()
        w.present()
        return w

    def open_dialog(self, d: QDialog) -> QDialog:
        """Show a dialog over the window without blocking (window-modal)."""
        d.setAttribute(Qt.WidgetAttribute.WA_DeleteOnClose)
        d.finished.connect(lambda *_: setattr(self, "dialog", None) if self.dialog is d else None)
        self.dialog = d
        d.open()
        return d

    def _unit(self, f: Folder, args: list[str], doing: str) -> None:
        self.busy.add(f.name)
        self.render()

        def done(ok: bool, out: str, err: str) -> None:
            self.busy.discard(f.name)
            if not ok:
                self.error(f"{doing} {f.name} failed", cli.error_text(err))
            self.reload()

        cli.run(args, done, self)

    def sign_in(self, profile: str) -> None:
        """Sign in again for profile (the tray's menu item): once the
        profiles are read, as the row's button does."""
        self._pending_signin = profile
        self.present()  # reloads; the sign-in starts once that's done

    def _start_pending(self) -> None:
        profile, self._pending_signin = self._pending_signin, ""
        for f in self.folders():
            if f.name == profile:
                prov = providers.for_remote(str(f.row.get("remote_type", "")), str(f.row.get("vendor", "")))
                self.act(f, prov, "signin")
                return

    def error(self, title: str, text: str) -> None:
        box = QMessageBox(QMessageBox.Icon.Warning, title, text, QMessageBox.StandardButton.Ok, self)
        box.setTextInteractionFlags(Qt.TextInteractionFlag.TextSelectableByMouse)
        box.open()

    def add(self) -> None:
        from .wizard import AddDialog
        self.open_dialog(AddDialog(self))

    def about(self) -> None:
        from .about import AboutDialog
        self.open_dialog(AboutDialog(self))
