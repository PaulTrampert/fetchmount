"""The About window (#93): what fetchmount is, its components and their
versions, its license and the third-party ones, where to report bugs,
this install's directories and profiles, and the `fetchmount diagnostics`
report (#94, a tab since #123).

Everything but the Qt and PySide6 versions comes from `fetchmount about
--json` (internal/about), the same information the command prints, so
Copy puts the command's text form on the clipboard: what a bug report
needs.
"""

from __future__ import annotations

import html
import json
from pathlib import Path

import PySide6
from PySide6.QtCore import QSize, Qt, qVersion
from PySide6.QtGui import QBrush, QColor, QFontDatabase, QGuiApplication, QIcon, QKeySequence, QShortcut
from PySide6.QtWidgets import (QDialog, QDialogButtonBox, QFormLayout, QHBoxLayout, QHeaderView, QLabel,
                               QMessageBox, QPlainTextEdit, QPushButton, QTabWidget, QTreeWidget, QTreeWidgetItem,
                               QVBoxLayout, QWidget)

from . import cli

# The hero: the app icon with fetchmount's name below it. make installs it
# next to these modules; in the source tree it is in desktop/icons.
HERO_NAME = "fetchmount-hero-stacked.svg"
HERE = Path(__file__).resolve().parent
# Its size in the window: the SVG is 72×85.
HERO_SIZE = QSize(96, 113)
# Breeze's neutral text colour, as the app window's warnings use.
WARNING_COLOUR = "#f67400"


def hero_path() -> Path | None:
    for p in (HERE / HERO_NAME, HERE.parent.parent / "icons" / HERO_NAME):
        if p.is_file():
            return p
    return None


def _label(text: str, name: str = "") -> QLabel:
    lab = QLabel(text)
    lab.setTextFormat(Qt.TextFormat.RichText)
    lab.setWordWrap(True)
    lab.setTextInteractionFlags(Qt.TextInteractionFlag.TextBrowserInteraction)
    lab.setOpenExternalLinks(True)
    if name:
        lab.setObjectName(name)
    return lab


def _path_label(path: str, name: str) -> QLabel:
    lab = QLabel(path or "unknown")
    lab.setObjectName(name)
    lab.setTextInteractionFlags(Qt.TextInteractionFlag.TextSelectableByMouse)
    return lab


def build_text(info: dict) -> str:
    """The version line under the window's title."""
    v = info.get("version") or "unknown"
    return f"Version {v} ({info['commit']})" if info.get("commit") else f"Version {v}"


def mismatched(info: dict) -> list[str]:
    """The installed components and running daemons built from another
    version than the CLI."""
    rep = info.get("components") or {}
    out = [c.get("title") or c["name"] for c in rep.get("components") or [] if c.get("mismatch")]
    out += [f"Daemon of {d['profile']}" for d in rep.get("daemons") or [] if d.get("mismatch")]
    return out


def includes(info: dict) -> str:
    """Says which third-party Go modules the binaries include."""
    mods = info.get("third_party") or []
    named = [n for p, n in (("github.com/rclone/rclone", "rclone"), ("github.com/hanwen/go-fuse/v2", "go-fuse"))
             if any(m.get("path") == p for m in mods)]
    other = len(mods) - len(named)
    if not named:
        return f"{other} third-party Go modules"
    if other == 0:
        return " and ".join(named)
    return ", ".join(named) + f" and {other} other Go module" + ("" if other == 1 else "s")


class AboutDialog(QDialog):
    """Shown over the app window (MainWindow.about)."""

    def __init__(self, parent: QWidget | None = None):
        super().__init__(parent)
        self.setObjectName("about")
        self.setWindowTitle("About fetchmount")
        self.setWindowIcon(QIcon.fromTheme("fetchmount"))
        self.resize(680, 500)
        self.info: dict | None = None
        self._licenses: cli.Run | None = None
        self._diagnostics: cli.Run | None = None
        self.report_loaded = False

        outer = QVBoxLayout(self)
        top = QHBoxLayout()
        outer.addLayout(top, 1)
        hero = QLabel()
        hero.setObjectName("hero")
        hero.setAccessibleName("fetchmount")
        path = hero_path()
        if path is not None:
            hero.setPixmap(QIcon(str(path)).pixmap(HERO_SIZE))
        else:
            hero.setPixmap(QIcon.fromTheme("fetchmount").pixmap(QSize(96, 96)))
        hero.setAlignment(Qt.AlignmentFlag.AlignHCenter | Qt.AlignmentFlag.AlignTop)
        hero.setContentsMargins(8, 8, 16, 8)
        top.addWidget(hero, 0, Qt.AlignmentFlag.AlignTop)

        self.tabs = QTabWidget()
        self.tabs.setObjectName("tabs")
        top.addWidget(self.tabs, 1)
        self.loading = QLabel("Reading the install's details…")
        self.loading.setObjectName("loading")
        self.loading.setWordWrap(True)
        self.loading.setAlignment(Qt.AlignmentFlag.AlignCenter)
        self.tabs.addTab(self.loading, "About")
        # Diagnostics is there even when `about --json` fails: that is
        # when its report is needed most.
        self.diagnostics = self._diagnostics_tab()
        self.tabs.addTab(self.diagnostics, "Diagnostics")
        self.licenses: QPlainTextEdit | None = None
        self.tabs.currentChanged.connect(self._tab_changed)

        buttons = QDialogButtonBox(QDialogButtonBox.StandardButton.Close)
        self.copy_button = QPushButton(QIcon.fromTheme("edit-copy"), "Copy")
        self.copy_button.setObjectName("copy")
        self.copy_button.setEnabled(False)
        self.copy_button.clicked.connect(self.copy)
        buttons.addButton(self.copy_button, QDialogButtonBox.ButtonRole.ActionRole)
        buttons.rejected.connect(self.reject)
        outer.addWidget(buttons)
        QShortcut(QKeySequence.StandardKey.Copy, self, activated=self.copy)

        cli.run(["about", "--json"], self._loaded, self)

    # -- loading -------------------------------------------------------------

    def _loaded(self, ok: bool, out: str, err: str) -> None:
        if not ok:
            self.loading.setText(f"Can't read fetchmount's details: {cli.error_text(err)}")
            return
        try:
            info = json.loads(out)
        except ValueError:
            self.loading.setText("fetchmount printed something unexpected; see the log.")
            return
        self.show_info(info)

    def show_info(self, info: dict) -> None:
        self.info = info
        current = self.tabs.currentWidget()
        self.tabs.blockSignals(True)
        self.tabs.clear()
        self.tabs.addTab(self._about_tab(info), "About")
        self.tabs.addTab(self._components_tab(info), "Components")
        self.tabs.addTab(self._computer_tab(info), "This Computer")
        self.tabs.addTab(self.diagnostics, "Diagnostics")
        self.tabs.addTab(self._licenses_tab(info), "Licenses")
        if current is self.diagnostics:
            self.tabs.setCurrentWidget(self.diagnostics)
        self.tabs.blockSignals(False)
        self._update_copy()

    # -- tabs --------------------------------------------------------------

    def _about_tab(self, info: dict) -> QWidget:
        w = QWidget()
        lay = QVBoxLayout(w)
        e = html.escape
        lay.addWidget(_label(f"<h2>fetchmount</h2><p>{e(build_text(info))}</p>", "version"))
        lay.addWidget(_label(f"<p>{e(info.get('description', ''))}</p>", "description"))
        odd = mismatched(info)
        if odd:
            warn = _label(f"<p style='color: {WARNING_COLOUR}'>Some components are from another version than "
                          f"fetchmount {e(info.get('version') or 'unknown')}: {e(', '.join(odd))}. "
                          "See Components.</p>", "mismatch")
            lay.addWidget(warn)
        url, bugs = info.get("url", ""), info.get("bugs_url", "")
        lay.addWidget(_label(f"<p><a href='{e(url)}'>Website</a> · <a href='{e(bugs)}'>Report a bug</a></p>",
                             "links"))
        lay.addWidget(_label(f"<p>{e(info.get('copyright', ''))}<br>Distributed under the "
                             f"{e(info.get('license', ''))} License.</p>", "copyright"))
        lay.addStretch(1)
        return w

    def _components_tab(self, info: dict) -> QWidget:
        rep = info.get("components") or {}
        tree = QTreeWidget()
        tree.setObjectName("components")
        tree.setRootIsDecorated(False)
        tree.setHeaderLabels(["Component", "Version", "Commit"])
        tree.header().setSectionResizeMode(0, QHeaderView.ResizeMode.Stretch)
        cli_version = rep.get("version") or "unknown"
        for c in rep.get("components") or []:
            item = QTreeWidgetItem([c.get("title") or c["name"]])
            item.setData(0, Qt.ItemDataRole.UserRole, c["name"])
            if not c.get("installed"):
                item.setText(1, "Not installed")
                item.setDisabled(True)
            else:
                item.setText(1, c.get("version") or "unknown")
                item.setText(2, c.get("commit") or "")
                item.setToolTip(0, c.get("path", ""))
            self._mark(item, c, cli_version)
            tree.addTopLevelItem(item)
        for d in rep.get("daemons") or []:
            item = QTreeWidgetItem([f"Daemon of {d['profile']} (running)", d.get("version") or "unknown",
                                    d.get("commit") or ""])
            item.setData(0, Qt.ItemDataRole.UserRole, f"daemon:{d['profile']}")
            self._mark(item, d, cli_version)
            tree.addTopLevelItem(item)
        for i in (1, 2):
            tree.resizeColumnToContents(i)
        return tree

    @staticmethod
    def _mark(item: QTreeWidgetItem, c: dict, cli_version: str) -> None:
        """A component built from another version stands out: a warning
        icon and colour, and a tooltip that says why."""
        notes = []
        if c.get("mismatch"):
            notes.append(f"Built from another version than fetchmount {cli_version}.")
            item.setIcon(0, QIcon.fromTheme("dialog-warning"))
            for col in (0, 1, 2):
                item.setForeground(col, QBrush(QColor(WARNING_COLOUR)))
        if c.get("error"):
            notes.append(c["error"])
        if notes:
            for col in (0, 1, 2):
                item.setToolTip(col, "\n".join(notes))

    def _computer_tab(self, info: dict) -> QWidget:
        w = QWidget()
        form = QFormLayout(w)
        form.addRow("Config folder:", _path_label(info.get("config_dir", ""), "config-dir"))
        form.addRow("Remotes file:", _path_label(info.get("remotes_file", ""), "remotes-file"))
        form.addRow("Data folder:", _path_label(info.get("data_dir", ""), "data-dir"))
        profiles = QTreeWidget()
        profiles.setObjectName("profiles")
        profiles.setRootIsDecorated(False)
        profiles.setHeaderLabels(["Profile", "Daemon"])
        profiles.header().setSectionResizeMode(0, QHeaderView.ResizeMode.Stretch)
        for p in info.get("profiles") or []:
            # As `fetchmount profile list` says it: running, stopped,
            # failed (…).
            state = p.get("state") or "unknown"
            state = state[:1].upper() + state[1:]
            if not p.get("configured"):
                state += ", not in the config"
            item = QTreeWidgetItem([p["name"], state])
            item.setIcon(0, QIcon.fromTheme("folder-cloud", QIcon.fromTheme("folder")))
            profiles.addTopLevelItem(item)
        profiles.resizeColumnToContents(1)
        if info.get("profiles_error"):
            form.addRow("Profiles:", _label(html.escape(f"Can't read {info.get('config_file', '')}: "
                                                        f"{info['profiles_error']}"), "profiles-error"))
        elif not info.get("profiles"):
            form.addRow("Profiles:", QLabel("None yet"))
        else:
            form.addRow("Profiles:", profiles)
        return w

    def _licenses_tab(self, info: dict) -> QWidget:
        w = QWidget()
        lay = QVBoxLayout(w)
        e = html.escape
        lay.addWidget(_label(
            f"<p>fetchmount is distributed under the {e(info.get('license', ''))} License. It includes "
            f"{e(includes(info))}, each under its own license. The tray and app use Qt {e(qVersion())} and "
            f"PySide6 {e(PySide6.__version__)}, under the GNU LGPL v3.</p>", "licenses-summary"))
        self.licenses = QPlainTextEdit()
        self.licenses.setObjectName("license-texts")
        self.licenses.setReadOnly(True)
        self.licenses.setLineWrapMode(QPlainTextEdit.LineWrapMode.NoWrap)
        # fetchmount's own license at once; the third-party texts (700 KB)
        # once the tab is opened.
        self.licenses.setPlainText(info.get("license_text", ""))
        lay.addWidget(self.licenses, 1)
        row = QHBoxLayout()
        row.addStretch(1)
        qt = QPushButton("About Qt")
        qt.setObjectName("about-qt")
        qt.clicked.connect(lambda: QMessageBox.aboutQt(self))
        row.addWidget(qt)
        lay.addLayout(row)
        return w

    def _diagnostics_tab(self) -> QWidget:
        """`fetchmount diagnostics` as it prints it: the CLI's text is the
        report, so the tab has no layout of its own. Read when the tab is
        first opened: it reads the journal and asks many programs their
        versions, which the rest of the window needn't wait for."""
        w = QWidget()
        lay = QVBoxLayout(w)
        self.report = QPlainTextEdit()
        self.report.setObjectName("report")
        # Named once it is read, so accessibility tools (and the desktop
        # scenarios) can tell.
        self.report.setAccessibleName("Diagnostics report, not read yet")
        self.report.setReadOnly(True)
        self.report.setLineWrapMode(QPlainTextEdit.LineWrapMode.NoWrap)
        # The report's tables line up in a fixed-width font.
        self.report.setFont(QFontDatabase.systemFont(QFontDatabase.SystemFont.FixedFont))
        lay.addWidget(self.report)
        return w

    def _tab_changed(self, i: int) -> None:
        w = self.tabs.widget(i)
        if w is self.diagnostics and self._diagnostics is None:
            self.report.setPlainText("Collecting diagnostics…")
            self._diagnostics = cli.run(["diagnostics"], self._report_done, self)
        elif self.licenses is not None and w is self.licenses.parentWidget() and self._licenses is None:
            def done(ok: bool, out: str, err: str) -> None:
                if ok:
                    self.licenses.setPlainText(out)
                else:
                    self.licenses.appendPlainText(f"\nCan't read the third-party licenses: {cli.error_text(err)}")

            self._licenses = cli.run(["about", "--licenses"], done, self)
        self._update_copy()

    def _report_done(self, ok: bool, out: str, err: str) -> None:
        if ok:
            self.report.setPlainText(out.rstrip("\n"))
            self.report.setAccessibleName("Diagnostics report")
            self.report_loaded = True
        else:
            self.report.setPlainText(f"fetchmount diagnostics failed:\n\n{cli.error_text(err)}")
            self.report.setAccessibleName("Diagnostics report, failed")
        self._update_copy()

    # -- actions -----------------------------------------------------------

    def copy_text(self) -> str:
        """What Copy copies: the current tab's text. The Diagnostics report
        on its tab, the license texts on Licenses, and on the others the
        text form of what they show (`fetchmount about`)."""
        w = self.tabs.currentWidget()
        if w is self.diagnostics:
            return self.report.toPlainText() + "\n" if self.report_loaded else ""
        if self.licenses is not None and w is self.licenses.parentWidget():
            return self.licenses.toPlainText()
        return (self.info or {}).get("text", "")

    def _update_copy(self) -> None:
        w = self.tabs.currentWidget()
        if w is self.diagnostics:
            tip = "Copy the report, for a bug report"
        elif self.licenses is not None and w is self.licenses.parentWidget():
            tip = "Copy the license texts"
        else:
            tip = "Copy these details, for a bug report"
        self.copy_button.setToolTip(tip)
        self.copy_button.setEnabled(bool(self.copy_text()))

    def copy(self) -> None:
        text = self.copy_text()
        if text:
            QGuiApplication.clipboard().setText(text)
