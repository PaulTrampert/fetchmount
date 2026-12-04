"""The conflict view (PLAN.md §9, §10.3): every unresolved conflict of every
profile, with Open, Compare and the conflict's choices."""

from __future__ import annotations

import os
import shutil
import subprocess

from PySide6.QtCore import Qt, QUrl
from PySide6.QtGui import QDesktopServices, QIcon
from PySide6.QtWidgets import (QFrame, QHBoxLayout, QLabel, QPushButton, QScrollArea, QVBoxLayout, QWidget)

from . import state
from .daemons import Daemons
from .state import Conflict, Profile

# Diff tools tried for Compare, in order, unless FETCHMOUNT_DIFF names one.
DIFF_TOOLS = ["meld", "kompare", "kdiff3", "diffuse"]


def diff_tool() -> str | None:
    want = os.environ.get("FETCHMOUNT_DIFF")
    for t in ([want] if want else []) + DIFF_TOOLS:
        if t and shutil.which(t):
            return t
    return None


class ConflictRow(QFrame):
    def __init__(self, daemons: Daemons, p: Profile, c: Conflict, parent: QWidget | None = None):
        super().__init__(parent)
        self.setObjectName(f"conflict:{c.path}")
        self.setFrameShape(QFrame.Shape.StyledPanel)
        lay = QVBoxLayout(self)
        rel = os.path.relpath(c.path, p.local) if p.local else c.path
        title = QLabel(f"<b>{rel}</b> <span style='color:gray'>· {p.name} · {state.ago(c.created)}</span>")
        title.setTextFormat(Qt.TextFormat.RichText)
        text = QLabel(state.conflict_text(c, p.name))
        text.setWordWrap(True)
        lay.addWidget(title)
        lay.addWidget(text)

        buttons = QHBoxLayout()
        lay.addLayout(buttons)
        if os.path.exists(c.path):
            label = "Open Theirs" if c.kind == "both-changed" else "Open"
            b = QPushButton(QIcon.fromTheme("document-open"), label)
            b.clicked.connect(lambda: QDesktopServices.openUrl(QUrl.fromLocalFile(c.path)))
            buttons.addWidget(b)
        if c.kind == "both-changed" and c.copy_path and os.path.exists(c.copy_path):
            b = QPushButton(QIcon.fromTheme("document-open"), "Open Mine")
            b.clicked.connect(lambda: QDesktopServices.openUrl(QUrl.fromLocalFile(c.copy_path)))
            buttons.addWidget(b)
            tool = diff_tool()
            if tool and os.path.exists(c.path):
                b = QPushButton(QIcon.fromTheme("document-compare"), "Compare")
                b.setToolTip(f"Compare both versions with {tool}")
                b.clicked.connect(lambda: subprocess.Popen([tool, c.copy_path, c.path], start_new_session=True))
                buttons.addWidget(b)
        buttons.addStretch(1)
        for ch in state.choices(c.kind):
            b = QPushButton(ch.label)
            b.setObjectName(f"keep-{ch.keep}")
            b.clicked.connect(lambda _=False, keep=ch.keep: self._resolve(daemons, p, c, keep))
            buttons.addWidget(b)

    def _resolve(self, daemons: Daemons, p: Profile, c: Conflict, keep: str) -> None:
        self.setEnabled(False)  # until the daemon's answer removes the row
        daemons.resolve(p, c.path, keep)


class ConflictWindow(QWidget):
    def __init__(self, daemons: Daemons):
        super().__init__()
        self.daemons = daemons
        self.setWindowTitle("Sync Conflicts — fetchmount")
        self.setWindowIcon(QIcon.fromTheme("fetchmount"))
        self.resize(640, 420)
        self.only: str | None = None  # a profile's bus name: its conflicts only
        outer = QVBoxLayout(self)
        self.summary = QLabel()
        outer.addWidget(self.summary)
        scroll = QScrollArea()
        scroll.setWidgetResizable(True)
        # Rows scroll vertically only: the window grows to fit their
        # buttons, which are wider with some styles and fonts (GNOME).
        scroll.setHorizontalScrollBarPolicy(Qt.ScrollBarPolicy.ScrollBarAlwaysOff)
        self.scroll = scroll
        self.body = QWidget()
        self.rows = QVBoxLayout(self.body)
        self.rows.addStretch(1)
        scroll.setWidget(self.body)
        outer.addWidget(scroll)
        self._shape: object = None
        daemons.changed.connect(self.update_rows)
        daemons.failed.connect(lambda *_: self._reset())
        self.update_rows()

    def present(self, only: str | None = None) -> None:
        """Show the window: every folder's conflicts, or only those of one
        profile (its bus name), when opened from that folder."""
        if only != self.only:
            self.only = only
            self._shape = None
        self.update_rows()
        self.show()
        self.raise_()
        self.activateWindow()

    def _reset(self) -> None:
        self._shape = None  # a resolve failed: enable the rows again
        self.update_rows()

    def update_rows(self) -> None:
        profiles = [p for p in self.daemons.sorted() if self.only is None or p.bus_name == self.only]
        items = [(p, c) for p in profiles for c in p.conflict_list]
        where = f" in {profiles[0].name}" if self.only is not None and profiles else ""
        self.setWindowTitle(f"Sync Conflicts{where} — fetchmount")
        # The local root is in it: rows show paths relative to it once known.
        shape = [(p.bus_name, p.local, c.id, c.path, c.copy_path) for p, c in items]
        if shape == self._shape:
            return
        self._shape = shape
        while self.rows.count() > 1:
            w = self.rows.takeAt(0).widget()
            if w:
                w.deleteLater()
        for p, c in items:
            self.rows.insertWidget(self.rows.count() - 1, ConflictRow(self.daemons, p, c))
        self.body.adjustSize()
        need = self.body.minimumSizeHint().width() + self.scroll.verticalScrollBar().sizeHint().width() + \
            2 * self.scroll.frameWidth() + self.layout().contentsMargins().left() + self.layout().contentsMargins().right()
        self.setMinimumWidth(need)
        self.summary.setText(state.plural(len(items), "unresolved conflict") + where if items else
                             f"No conflicts{where}. Everything that changed in two places has been sorted out.")
